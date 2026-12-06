//go:build e2e
// +build e2e

/*
Copyright 2026 OtterStax.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/otterstax/otterstax-operator/test/utils"
)

// namespace where the project is deployed in
const namespace = "otterstax-operator-system"

// serviceAccountName created for the project
const serviceAccountName = "otterstax-operator-controller-manager"

// metricsServiceName is the name of the metrics service of the project
const metricsServiceName = "otterstax-operator-controller-manager-metrics-service"

// metricsRoleBindingName is the name of the RBAC that will be created to allow get the metrics data
const metricsRoleBindingName = "otterstax-operator-metrics-binding"

var _ = Describe("Manager", Ordered, func() {
	var controllerPodName string

	// Before running the tests, set up the environment by creating the namespace,
	// enforce the restricted security policy to the namespace, installing CRDs,
	// and deploying the controller.
	BeforeAll(func() {
		By("creating manager namespace")
		cmd := exec.Command("kubectl", "create", "ns", namespace)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to create namespace")

		By("labeling the namespace to enforce the restricted security policy")
		cmd = exec.Command("kubectl", "label", "--overwrite", "ns", namespace,
			"pod-security.kubernetes.io/enforce=restricted")
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to label namespace with restricted policy")

		By("installing CRDs")
		cmd = exec.Command("make", "install")
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to install CRDs")

		By("deploying the controller-manager")
		cmd = exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", managerImage))
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to deploy the controller-manager")
	})

	// After all tests have been executed, clean up by undeploying the controller, uninstalling CRDs,
	// and deleting the namespace.
	AfterAll(func() {
		By("cleaning up the curl pod for metrics")
		cmd := exec.Command("kubectl", "delete", "pod", "curl-metrics", "-n", namespace)
		_, _ = utils.Run(cmd)

		By("undeploying the controller-manager")
		cmd = exec.Command("make", "undeploy")
		_, _ = utils.Run(cmd)

		By("uninstalling CRDs")
		cmd = exec.Command("make", "uninstall")
		_, _ = utils.Run(cmd)

		By("removing manager namespace")
		cmd = exec.Command("kubectl", "delete", "ns", namespace)
		_, _ = utils.Run(cmd)
	})

	// After each test, check for failures and collect logs, events,
	// and pod descriptions for debugging.
	AfterEach(func() {
		specReport := CurrentSpecReport()
		if specReport.Failed() {
			By("Fetching controller manager pod logs")
			cmd := exec.Command("kubectl", "logs", controllerPodName, "-n", namespace)
			controllerLogs, err := utils.Run(cmd)
			if err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Controller logs:\n %s", controllerLogs)
			} else {
				_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get Controller logs: %s", err)
			}

			By("Fetching Kubernetes events")
			cmd = exec.Command("kubectl", "get", "events", "-n", namespace, "--sort-by=.lastTimestamp")
			eventsOutput, err := utils.Run(cmd)
			if err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Kubernetes events:\n%s", eventsOutput)
			} else {
				_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get Kubernetes events: %s", err)
			}

			By("Fetching curl-metrics logs")
			cmd = exec.Command("kubectl", "logs", "curl-metrics", "-n", namespace)
			metricsOutput, err := utils.Run(cmd)
			if err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Metrics logs:\n %s", metricsOutput)
			} else {
				_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get curl-metrics logs: %s", err)
			}

			By("Fetching controller manager pod description")
			cmd = exec.Command("kubectl", "describe", "pod", controllerPodName, "-n", namespace)
			podDescription, err := utils.Run(cmd)
			if err == nil {
				fmt.Println("Pod description:\n", podDescription)
			} else {
				fmt.Println("Failed to describe controller pod")
			}
		}
	})

	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(time.Second)

	Context("Manager", func() {
		It("should run successfully", func() {
			By("validating that the controller-manager pod is running as expected")
			verifyControllerUp := func(g Gomega) {
				By("getting the name of the controller-manager pod")
				cmd := exec.Command("kubectl", "get",
					"pods", "-l", "control-plane=controller-manager",
					"-o", "go-template={{ range .items }}"+
						"{{ if not .metadata.deletionTimestamp }}"+
						"{{ .metadata.name }}"+
						"{{ \"\\n\" }}{{ end }}{{ end }}",
					"-n", namespace,
				)

				podOutput, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to retrieve controller-manager pod information")
				podNames := utils.GetNonEmptyLines(podOutput)
				g.Expect(podNames).To(HaveLen(1), "expected 1 controller pod running")
				controllerPodName = podNames[0]
				g.Expect(controllerPodName).To(ContainSubstring("controller-manager"))

				By("validating the pod's status")
				cmd = exec.Command("kubectl", "get",
					"pods", controllerPodName, "-o", "jsonpath={.status.phase}",
					"-n", namespace,
				)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("Running"), "Incorrect controller-manager pod status")
			}
			Eventually(verifyControllerUp).Should(Succeed())
		})

		It("should ensure the metrics endpoint is serving metrics", func() {
			By("creating a ClusterRoleBinding for the service account to allow access to metrics")
			cmd := exec.Command("kubectl", "create", "clusterrolebinding", metricsRoleBindingName,
				"--clusterrole=otterstax-operator-metrics-reader",
				fmt.Sprintf("--serviceaccount=%s:%s", namespace, serviceAccountName),
			)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to create ClusterRoleBinding")

			By("validating that the metrics service is available")
			cmd = exec.Command("kubectl", "get", "service", metricsServiceName, "-n", namespace)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Metrics service should exist")

			By("getting the service account token")
			token, err := serviceAccountToken()
			Expect(err).NotTo(HaveOccurred())
			Expect(token).NotTo(BeEmpty())

			By("ensuring the controller pod is ready")
			verifyControllerPodReady := func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pod", controllerPodName, "-n", namespace,
					"-o", "jsonpath={.status.conditions[?(@.type=='Ready')].status}")
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("True"), "Controller pod not ready")
			}
			Eventually(verifyControllerPodReady, 3*time.Minute, time.Second).Should(Succeed())

			By("verifying that the controller manager is serving the metrics server")
			verifyMetricsServerStarted := func(g Gomega) {
				cmd := exec.Command("kubectl", "logs", controllerPodName, "-n", namespace)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(ContainSubstring("Serving metrics server"),
					"Metrics server not yet started")
			}
			Eventually(verifyMetricsServerStarted, 3*time.Minute, time.Second).Should(Succeed())

			// +kubebuilder:scaffold:e2e-metrics-webhooks-readiness

			By("creating the curl-metrics pod to access the metrics endpoint")
			cmd = exec.Command("kubectl", "run", "curl-metrics", "--restart=Never",
				"--namespace", namespace,
				"--image=curlimages/curl:latest",
				"--overrides",
				fmt.Sprintf(`{
					"spec": {
						"containers": [{
							"name": "curl",
							"image": "curlimages/curl:latest",
							"command": ["/bin/sh", "-c"],
							"args": [
								"for i in $(seq 1 30); do curl -v -k -H 'Authorization: Bearer %s' https://%s.%s.svc.cluster.local:8443/metrics && exit 0 || sleep 2; done; exit 1"
							],
							"securityContext": {
								"readOnlyRootFilesystem": true,
								"allowPrivilegeEscalation": false,
								"capabilities": {
									"drop": ["ALL"]
								},
								"runAsNonRoot": true,
								"runAsUser": 1000,
								"seccompProfile": {
									"type": "RuntimeDefault"
								}
							}
						}],
						"serviceAccountName": "%s"
					}
				}`, token, metricsServiceName, namespace, serviceAccountName))
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to create curl-metrics pod")

			By("waiting for the curl-metrics pod to complete.")
			verifyCurlUp := func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pods", "curl-metrics",
					"-o", "jsonpath={.status.phase}",
					"-n", namespace)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("Succeeded"), "curl pod in wrong status")
			}
			Eventually(verifyCurlUp, 5*time.Minute).Should(Succeed())

			By("getting the metrics by checking curl-metrics logs")
			verifyMetricsAvailable := func(g Gomega) {
				metricsOutput, err := getMetricsOutput()
				g.Expect(err).NotTo(HaveOccurred(), "Failed to retrieve logs from curl pod")
				g.Expect(metricsOutput).NotTo(BeEmpty())
				g.Expect(metricsOutput).To(ContainSubstring("< HTTP/1.1 200 OK"))
			}
			Eventually(verifyMetricsAvailable, 2*time.Minute).Should(Succeed())
		})

		// The sample's published server image, not a stand-in: the 0.3.0 image
		// runs as uid 999 and exits when it cannot read its config. A PostgreSQL
		// backend and its OtterStaxConnection come first, so the server discovers
		// the backend's table at startup. psql comes from the runner; port-forward
		// bypasses the server's default-deny NetworkPolicy, and the server reaches
		// the backend through the egress the connection opens.
		It("should serve federated SQL from the sample's real server image", func() {
			const sample = "config/samples/v1alpha1_otterstaxserver.yaml"
			const pod = "otterstaxserver-sample-0"
			const url = "postgresql://localhost:18817/local"

			By("starting a PostgreSQL backend and its OtterStaxConnection")
			cmd := exec.Command("kubectl", "apply", "-f", "-")
			cmd.Stdin = strings.NewReader(backendManifest)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to apply the backend")
			defer func() {
				cmd := exec.Command("kubectl", "delete", "-f", "-", "--wait=false")
				cmd.Stdin = strings.NewReader(backendManifest)
				_, _ = utils.Run(cmd)
			}()
			cmd = exec.Command("kubectl", "wait", "--for=condition=Ready", "pod/pg-backend", "--timeout=5m")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "PostgreSQL backend not ready")

			By("applying the sample OtterStaxServer")
			cmd = exec.Command("kubectl", "apply", "-f", sample)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to apply the sample")
			defer func() {
				_, _ = utils.Run(exec.Command("kubectl", "delete", "-f", sample, "--wait=false"))
			}()

			By("waiting for the server pod to be ready")
			verifyServerReady := func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pod", pod,
					"-o", "jsonpath={.status.conditions[?(@.type=='Ready')].status}")
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("True"), "server pod not ready")
			}
			Eventually(verifyServerReady, 5*time.Minute, 2*time.Second).Should(Succeed())

			By("running SELECT 1 through a port-forward")
			forward := exec.Command("kubectl", "port-forward", "pod/"+pod, "18817:8817")
			Expect(forward.Start()).To(Succeed())
			defer func() { _ = forward.Process.Kill() }()
			verifySelect := func(g Gomega) {
				g.Expect(psql(url, "SELECT 1")).To(Equal("1"))
			}
			Eventually(verifySelect, time.Minute, 2*time.Second).Should(Succeed())

			By("reading the backend's table")
			Expect(psql(url, "SELECT count(*) FROM pg.shop.customers")).To(Equal("3"))

			By("joining the backend's table with a local one")
			psql(url, "CREATE TABLE local.public.e2e_countries (code text, name text)")
			defer func() { _, _ = utils.Run(exec.Command("psql", url, "-Atc", "DROP TABLE local.public.e2e_countries")) }()
			psql(url, "INSERT INTO local.public.e2e_countries VALUES ('DE', 'Germany'), ('FR', 'France')")
			Expect(psql(url, `SELECT count(*) FROM pg.shop.customers c
				JOIN local.public.e2e_countries r ON r.code = c.country WHERE r.name = 'Germany'`)).To(Equal("2"))

			By("calling otterstax-mcp's tools against the server")
			mcpDir := os.Getenv("OTTERSTAX_MCP_DIR")
			if mcpDir == "" {
				Expect(os.Getenv("CI")).To(BeEmpty(), "CI must set OTTERSTAX_MCP_DIR to a built otterstax-mcp")
				_, _ = fmt.Fprintln(GinkgoWriter, "OTTERSTAX_MCP_DIR unset: the MCP check is skipped")
				return
			}
			answers, err := mcpToolCalls(mcpDir, url,
				mcpCall{"list_tables", map[string]any{"database": "pg"}},
				mcpCall{"execute_sql", map[string]any{"sql": "SELECT count(*) AS n FROM pg.shop.customers"}},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(answers[0]).To(MatchJSON(`{"tables":[{"name":"pg.shop.customers","type":"table"}]}`))
			var rows struct {
				Rows [][]any `json:"rows"`
			}
			Expect(json.Unmarshal([]byte(answers[1]), &rows)).To(Succeed())
			Expect(fmt.Sprint(rows.Rows)).To(Equal("[[3]]"))
		})

		// +kubebuilder:scaffold:e2e-webhooks-checks
	})
})

// backendManifest is the PostgreSQL backend of the real-server case, with the
// OtterStaxConnection the sample server selects. Its table is seeded at first
// start, before the pod is ready.
const backendManifest = `
apiVersion: v1
kind: ConfigMap
metadata:
  name: pg-backend-init
data:
  init.sql: |
    CREATE SCHEMA shop;
    CREATE TABLE shop.customers (customer_id int PRIMARY KEY, name text, country text);
    INSERT INTO shop.customers VALUES (1, 'Ann', 'DE'), (2, 'Bob', 'FR'), (3, 'Eve', 'DE');
---
apiVersion: v1
kind: Pod
metadata:
  name: pg-backend
  labels:
    app: pg-backend
spec:
  containers:
    - name: postgres
      image: postgres:15
      env:
        - { name: POSTGRES_USER, value: demo }
        - { name: POSTGRES_PASSWORD, value: demo }
        - { name: POSTGRES_DB, value: shop }
      ports:
        - containerPort: 5432
      readinessProbe:
        exec:
          command: ["pg_isready", "-h", "127.0.0.1", "-U", "demo", "-d", "shop"]
        periodSeconds: 2
      volumeMounts:
        - { name: init, mountPath: /docker-entrypoint-initdb.d }
  volumes:
    - name: init
      configMap:
        name: pg-backend-init
---
apiVersion: v1
kind: Service
metadata:
  name: pg-backend
spec:
  selector:
    app: pg-backend
  ports:
    - port: 5432
---
apiVersion: otterstax.com/v1alpha1
kind: OtterStaxConnection
metadata:
  name: e2e-pg
  labels:
    server: otterstaxserver-sample
spec:
  alias: pg
  postgresql:
    host: pg-backend
    port: 5432
    username: demo
    password: demo
    database: shop
    schema: shop
`

// psql runs one statement against url and returns its unaligned output.
func psql(url, sql string) string {
	GinkgoHelper()
	output, err := utils.Run(exec.Command("psql", url, "-Atc", sql))
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(output)
}

type mcpCall struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

// mcpToolCalls starts the otterstax-mcp server built in dir (dist/index.js)
// against url, speaks MCP to it over stdio (newline-delimited JSON-RPC) and
// returns the text of each tool's answer; a tool answering isError is an error.
func mcpToolCalls(dir, url string, calls ...mcpCall) ([]string, error) {
	server := exec.Command("node", filepath.Join(dir, "dist", "index.js"))
	server.Env = append(os.Environ(), "OTTERSTAX_URL="+url)
	server.Stderr = GinkgoWriter
	stdin, err := server.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := server.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := server.Start(); err != nil {
		return nil, err
	}
	defer func() { _ = stdin.Close(); _ = server.Wait() }()

	lines := bufio.NewScanner(stdout)
	lines.Buffer(make([]byte, 1<<20), 1<<24)
	send := func(msg map[string]any) error {
		b, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		_, err = stdin.Write(append(b, '\n'))
		return err
	}
	// the answer to request id; answers may come in any order, one at a time here
	await := func(id int) (json.RawMessage, error) {
		for lines.Scan() {
			var answer struct {
				ID     *int            `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if err := json.Unmarshal(lines.Bytes(), &answer); err != nil {
				return nil, fmt.Errorf("not JSON-RPC: %q", lines.Text())
			}
			if answer.ID == nil || *answer.ID != id {
				continue
			}
			if answer.Error != nil {
				return nil, fmt.Errorf("request %d: %s", id, answer.Error)
			}
			return answer.Result, nil
		}
		return nil, fmt.Errorf("server closed stdout before answering request %d: %v", id, lines.Err())
	}

	if err := send(map[string]any{"jsonrpc": "2.0", "id": 0, "method": "initialize", "params": map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "otterstax-operator-e2e", "version": "0"},
	}}); err != nil {
		return nil, err
	}
	if _, err := await(0); err != nil {
		return nil, err
	}
	if err := send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		return nil, err
	}

	var texts []string
	for i, call := range calls {
		id := i + 1
		if err := send(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": call}); err != nil {
			return nil, err
		}
		result, err := await(id)
		if err != nil {
			return nil, err
		}
		var answer struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		}
		if err := json.Unmarshal(result, &answer); err != nil || len(answer.Content) == 0 {
			return nil, fmt.Errorf("%s: unexpected answer %s", call.Name, result)
		}
		if answer.IsError {
			return nil, fmt.Errorf("%s: %s", call.Name, answer.Content[0].Text)
		}
		texts = append(texts, answer.Content[0].Text)
	}
	return texts, nil
}

// serviceAccountToken returns a token for the specified service account in the given namespace.
// It uses the Kubernetes TokenRequest API to generate a token by directly sending a request
// and parsing the resulting token from the API response.
func serviceAccountToken() (string, error) {
	const tokenRequestRawString = `{
		"apiVersion": "authentication.k8s.io/v1",
		"kind": "TokenRequest"
	}`

	By("creating temporary file to store the token request")
	secretName := fmt.Sprintf("%s-token-request", serviceAccountName)
	tokenRequestFile := filepath.Join("/tmp", secretName)
	err := os.WriteFile(tokenRequestFile, []byte(tokenRequestRawString), os.FileMode(0o644))
	if err != nil {
		return "", err
	}

	var out string
	verifyTokenCreation := func(g Gomega) {
		By("executing kubectl command to create the token")
		cmd := exec.Command("kubectl", "create", "--raw", fmt.Sprintf(
			"/api/v1/namespaces/%s/serviceaccounts/%s/token",
			namespace,
			serviceAccountName,
		), "-f", tokenRequestFile)

		output, err := cmd.CombinedOutput()
		g.Expect(err).NotTo(HaveOccurred())

		By("parsing the JSON output to extract the token")
		var token tokenRequest
		err = json.Unmarshal(output, &token)
		g.Expect(err).NotTo(HaveOccurred())

		out = token.Status.Token
	}
	Eventually(verifyTokenCreation).Should(Succeed())

	return out, err
}

// getMetricsOutput retrieves and returns the logs from the curl pod used to access the metrics endpoint.
func getMetricsOutput() (string, error) {
	By("getting the curl-metrics logs")
	cmd := exec.Command("kubectl", "logs", "curl-metrics", "-n", namespace)
	return utils.Run(cmd)
}

// tokenRequest is a simplified representation of the Kubernetes TokenRequest API response,
// containing only the token field that we need to extract.
type tokenRequest struct {
	Status struct {
		Token string `json:"token"`
	} `json:"status"`
}
