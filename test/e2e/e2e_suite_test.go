//go:build e2e

/*
Copyright 2026.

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

// Package e2e runs the operator the way a user would: built into an image,
// installed with its Helm chart on a kind cluster, and driven with kubectl
// against a PostgreSQL that lives in the cluster.
//
// `make test-e2e` creates the cluster and loads the images before running it.
package e2e

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	namespace         = "pgtenant-e2e"
	operatorNamespace = "pgtenant-system"
	operatorRelease   = "pgtenant-operator"
	postgresRelease   = "postgres"
	leaseName         = "pgtenant-operator.pgtenant.dev"
)

var (
	kubeContext string
	projectDir  string
	// suiteFailed is set as soon as one spec fails.
	suiteFailed bool
)

func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "pgtenant-operator e2e suite")
}

var _ = BeforeSuite(func() {
	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(2 * time.Second)

	kubeContext = "kind-" + envOr("KIND_CLUSTER", "pgtenant")
	wd, err := os.Getwd()
	Expect(err).NotTo(HaveOccurred())
	projectDir = filepath.Join(wd, "..", "..")

	image := envOr("IMG", "pgtenant-operator:dev")
	separator := strings.LastIndex(image, ":")
	Expect(separator).To(BeNumerically(">", 0), "IMG must be repository:tag")

	password := make([]byte, 16)
	_, err = rand.Read(password)
	Expect(err).NotTo(HaveOccurred())

	By("installing PostgreSQL with Helm")
	helm("upgrade", "--install", postgresRelease, "hack/charts/postgres",
		"--namespace", namespace, "--create-namespace",
		"--set", "adminPassword="+hex.EncodeToString(password),
		"--wait", "--timeout", "180s")

	By("installing the operator with Helm: two replicas, leader election, 5s resync")
	helm("upgrade", "--install", operatorRelease, "charts/pgtenant-operator",
		"--namespace", operatorNamespace, "--create-namespace",
		"--set", "image.repository="+image[:separator], "--set", "image.tag="+image[separator+1:],
		"--set", "replicaCount=2", "--set", "resyncInterval=5s",
		"--wait", "--timeout", "180s")
})

var _ = ReportAfterEach(func(report SpecReport) {
	suiteFailed = suiteFailed || report.Failed()
})

var _ = AfterSuite(func() {
	if suiteFailed {
		return // leave everything in place for inspection
	}
	_, _ = kubectlE("delete", "databaseroles,databases,postgresservers", "--all", "-n", namespace, "--timeout=60s")
	_, _ = run("helm", "--kube-context", kubeContext, "uninstall", postgresRelease, "-n", namespace, "--wait")
	_, _ = run("helm", "--kube-context", kubeContext, "uninstall", operatorRelease, "-n", operatorNamespace, "--wait")
	_, _ = kubectlE("delete", "namespace", namespace, operatorNamespace, "--timeout=120s")
})

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// run executes a command from the project root and returns its output.
// Arguments are not logged: some carry connection strings.
func run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = projectDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s %s: %w: %s", name, args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func helm(args ...string) {
	GinkgoHelper()
	_, err := run("helm", append([]string{"--kube-context", kubeContext}, args...)...)
	Expect(err).NotTo(HaveOccurred())
}

func kubectlE(args ...string) (string, error) {
	return run("kubectl", append([]string{"--context", kubeContext}, args...)...)
}

func kubectl(args ...string) string {
	GinkgoHelper()
	out, err := kubectlE(args...)
	Expect(err).NotTo(HaveOccurred())
	return out
}

// apply sends a manifest to kubectl apply on stdin.
func apply(manifest string) error {
	cmd := exec.Command("kubectl", "--context", kubeContext, "apply", "-n", namespace, "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("kubectl apply: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// patch applies a JSON merge patch to a resource of the test namespace.
func patch(resource, mergePatch string) error {
	_, err := kubectlE("patch", resource, "-n", namespace, "--type=merge", "-p", mergePatch)
	return err
}

// psql runs SQL as the PostgreSQL superuser inside the server pod.
func psql(sql string) (string, error) {
	return kubectlE("exec", "-n", namespace, "postgres-0", "--", "psql", "-U", "postgres", "-At", "-c", sql)
}

func mustPsql(sql string) string {
	GinkgoHelper()
	out, err := psql(sql)
	Expect(err).NotTo(HaveOccurred())
	return out
}

func secretValue(secret, key string) (string, error) {
	encoded, err := kubectlE("get", "secret", secret, "-n", namespace, "-o", "jsonpath={.data."+key+"}")
	if err != nil {
		return "", err
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	return string(decoded), err
}

// login connects with the URI of a credentials Secret, the way an application
// would, and returns the login role of the session.
func login(secret string) (string, error) {
	uri, err := secretValue(secret, "uri")
	if err != nil {
		return "", err
	}
	return kubectlE("exec", "-n", namespace, "postgres-0", "--", "psql", uri, "-At", "-c", "SELECT session_user")
}

// condition returns "status/reason" of a condition, for example "True/InSync".
func condition(resource, conditionType string) string {
	path := fmt.Sprintf(`jsonpath={range .status.conditions[?(@.type=="%s")]}{.status}/{.reason}{end}`, conditionType)
	out, err := kubectlE("get", resource, "-n", namespace, "-o", path)
	if err != nil {
		return "error: " + err.Error()
	}
	return out
}

func expectSynced(resources ...string) {
	GinkgoHelper()
	for _, resource := range resources {
		Eventually(condition).WithArguments(resource, "Synced").Should(Equal("True/InSync"), resource)
		Eventually(condition).WithArguments(resource, "Ready").Should(Equal("True/Available"), resource)
	}
}

func operatorPods() []string {
	GinkgoHelper()
	out := kubectl("get", "pods", "-n", operatorNamespace,
		"-l", "app.kubernetes.io/name=pgtenant-operator", "-o", "jsonpath={.items[*].metadata.name}")
	return strings.Fields(out)
}

// metric sums a counter over every operator pod. Only the leader increments
// the operator's counters, and the leader changes during the suite.
func metric(series string) float64 {
	GinkgoHelper()
	total := 0.0
	for _, pod := range operatorPods() {
		out, err := kubectlE("get", "--raw",
			fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:8080/proxy/metrics", operatorNamespace, pod))
		if err != nil {
			continue // a pod that is starting has no metrics yet
		}
		for line := range strings.SplitSeq(out, "\n") {
			if value, found := strings.CutPrefix(line, series+" "); found {
				parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				Expect(err).NotTo(HaveOccurred())
				total += parsed
			}
		}
	}
	return total
}

func leader() (string, error) {
	holder, err := kubectlE("get", "lease", leaseName, "-n", operatorNamespace, "-o", "jsonpath={.spec.holderIdentity}")
	if err != nil {
		return "", err
	}
	// The holder identity is <pod name>_<uuid>.
	return strings.SplitN(holder, "_", 2)[0], nil
}
