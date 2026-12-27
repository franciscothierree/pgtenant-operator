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

package e2e

import (
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const serverManifest = `
apiVersion: pgtenant.dev/v1alpha1
kind: PostgresServer
metadata:
  name: main
spec:
  host: postgres.pgtenant-e2e.svc
  sslMode: disable
  adminSecretRef:
    name: postgres-admin
`

func databaseManifest(name string) string {
	return fmt.Sprintf(`
apiVersion: pgtenant.dev/v1alpha1
kind: Database
metadata:
  name: %[1]s
spec:
  serverRef:
    name: main
  name: %[1]s
`, name)
}

func roleManifest(name, database string) string {
	return fmt.Sprintf(`
apiVersion: pgtenant.dev/v1alpha1
kind: DatabaseRole
metadata:
  name: %[1]s
spec:
  serverRef:
    name: main
  databaseRef:
    name: %[2]s
  roleName: %[1]s
  grants:
    schemas:
      - name: public
        privileges: [USAGE, CREATE]
`, name, database)
}

// clientManifest is the sample client of config/samples, pointed at the
// Secret of the "shop" role.
func clientManifest() string {
	sample := kubectl("create", "--dry-run=client", "-o", "yaml", "-f", "config/samples/client.yaml")
	sample = strings.ReplaceAll(sample, "namespace: demo", "namespace: "+namespace)
	return strings.ReplaceAll(sample, "secretName: orders-db-credentials", "secretName: shop")
}

func clientLogs(container string) string {
	GinkgoHelper()
	return kubectl("logs", "-n", namespace, "deploy/orders-client", "-c", container)
}

var _ = Describe("pgtenant-operator on kind", Ordered, func() {
	It("provisions a database, a role and a Secret that logs in", func() {
		Expect(apply(serverManifest + "---" + databaseManifest("shop") + "---" + roleManifest("shop", "shop"))).To(Succeed())
		expectSynced("database/shop", "databaserole/shop")
		Eventually(condition).WithArguments("postgresserver/main", "Ready").Should(Equal("True/Available"))

		Expect(mustPsql("SELECT count(*) FROM pg_database WHERE datname = 'shop'")).To(Equal("1"))
		Expect(login("shop")).To(Equal("shop_a"))

		By("showing the conditions as printer columns")
		table := kubectl("get", "databases,databaseroles", "-n", namespace)
		Expect(table).To(MatchRegexp(`(?m)^NAME\s+DATABASE\s+SERVER\s+POLICY\s+READY\s+SYNCED\s+AGE$`))
		Expect(table).To(MatchRegexp(`(?m)^database\.pgtenant\.dev/shop\s+shop\s+main\s+Retain\s+True\s+True\s`))
		Expect(table).To(MatchRegexp(`(?m)^databaserole\.pgtenant\.dev/shop\s+shop\s+shop\s+shop_a\s+True\s+True\s`))
	})

	It("rejects invalid and immutable changes at admission", func() {
		By("CEL rule in the CRD")
		reserved := strings.Replace(databaseManifest("reserved"),
			"main\n  name: reserved\n", "main\n  name: pg_reserved\n", 1)
		err := apply(reserved)
		Expect(err).To(MatchError(ContainSubstring("reserved by PostgreSQL")))

		By("validating webhook, served by the operator pods")
		err = patch("database/shop", `{"spec":{"name":"other"}}`)
		Expect(err).To(MatchError(ContainSubstring("field is immutable")))
		err = patch("databaserole/shop", `{"spec":{"roleName":"other"}}`)
		Expect(err).To(MatchError(ContainSubstring("field is immutable")))
	})

	It("repairs manual drift and counts it", func() {
		const series = `pgtenant_drift_repairs_total{kind="DatabaseRole",type="password"}`
		before := metric(series)

		// One statement list, hence one transaction: the operator sees both
		// changes in the same pass and reports them in one event.
		mustPsql("ALTER ROLE shop_a PASSWORD 'changed-by-hand'; ALTER ROLE shop SUPERUSER")

		Eventually(login).WithArguments("shop").Should(Equal("shop_a"))
		Eventually(func() (string, error) {
			return psql("SELECT rolsuper FROM pg_roles WHERE rolname = 'shop'")
		}).Should(Equal("f"))
		Eventually(metric).WithArguments(series).Should(BeNumerically(">", before))

		events := kubectl("get", "events", "-n", namespace,
			"--field-selector", "reason=DriftRepaired", "-o", "jsonpath={.items[*].message}")
		Expect(events).To(ContainSubstring("password"))
	})

	It("rotates the credential while a client stays connected", func() {
		Expect(apply(clientManifest())).To(Succeed())
		kubectl("rollout", "status", "-n", namespace, "deploy/orders-client", "--timeout=120s")
		Eventually(clientLogs).WithArguments("reconnect").Should(ContainSubstring("login=shop_a"))
		Eventually(clientLogs).WithArguments("session").Should(ContainSubstring("login=shop_a"))
		sessionBefore := lastLine(clientLogs("session"))

		kubectl("annotate", "databaserole", "shop", "-n", namespace, "pgtenant.dev/rotate=e2e", "--overwrite")
		Eventually(secretValue).WithArguments("shop", "username").Should(Equal("shop_b"))
		Eventually(login).WithArguments("shop").Should(Equal("shop_b"))

		By("waiting for the kubelet to refresh the mounted Secret")
		Eventually(clientLogs, "5m").WithArguments("reconnect").Should(ContainSubstring("login=shop_b"))

		By("no connection attempt failed, before, during or after the switch")
		Expect(clientLogs("reconnect")).NotTo(ContainSubstring("FAIL"))

		By("the long-lived session is the same connection as before the rotation")
		session := clientLogs("session")
		Expect(session).NotTo(ContainSubstring("FAIL"))
		Expect(backendPID(lastLine(session))).To(Equal(backendPID(sessionBefore)))
		Expect(lastLine(session)).To(ContainSubstring("login=shop_a"))
	})

	It("converges when the leader is killed while it reconciles", func() {
		Expect(operatorPods()).To(HaveLen(2))
		first, err := leader()
		Expect(err).NotTo(HaveOccurred())
		Expect(operatorPods()).To(ContainElement(first))

		By("creating six roles and killing the leader at once")
		manifests, resources := make([]string, 0, 6), make([]string, 0, 6)
		for i := range 6 {
			name := fmt.Sprintf("tenant%d", i)
			manifests = append(manifests, roleManifest(name, "shop"))
			resources = append(resources, "databaserole/"+name)
		}
		Expect(apply(strings.Join(manifests, "---"))).To(Succeed())
		kubectl("delete", "pod", first, "-n", operatorNamespace, "--grace-period=0", "--force")

		By("the other replica takes the lease")
		Eventually(leader).ShouldNot(Or(Equal(first), BeEmpty()))

		By("every role ends up synced with a Secret that logs in")
		expectSynced(resources...)
		for i := range 6 {
			name := fmt.Sprintf("tenant%d", i)
			// Which login role holds the credential depends on where the kill
			// landed: a leader killed after opening "_a" and before writing
			// the Secret leaves "_a" open with a password nobody has, and the
			// next leader issues the credential on "_b" (see ADR 0001).
			Expect(login(name)).To(BeElementOf(name+"_a", name+"_b"))
		}
		kubectl("rollout", "status", "-n", operatorNamespace, "deploy/"+operatorRelease, "--timeout=120s")
	})

	It("backs off while PostgreSQL is down and recovers when it is back", func() {
		const series = `pgtenant_postgres_connect_failures_total{controller="database"}`

		kubectl("scale", "statefulset", "postgres", "-n", namespace, "--replicas=0")
		Eventually(condition).WithArguments("database/shop", "Synced").Should(Equal("False/ServerUnreachable"))
		Eventually(condition).WithArguments("postgresserver/main", "Ready").Should(Equal("False/ServerUnreachable"))
		Expect(condition("database/shop", "Ready")).To(Equal("Unknown/ServerUnreachable"))

		By("counting the connection attempts of the Database controller over 30s")
		before := metric(series)
		time.Sleep(30 * time.Second)
		attempts := metric(series) - before
		// One Database, delays doubling from 1s (1, 2, 4, 8, 16...): by the
		// time the condition is visible the delays are long, and 30s hold
		// one to three attempts. A fixed retry at the 5s resync interval
		// would make 6, a hot loop thousands.
		Expect(attempts).To(BeNumerically(">=", 1))
		Expect(attempts).To(BeNumerically("<=", 4))

		kubectl("scale", "statefulset", "postgres", "-n", namespace, "--replicas=1")
		expectSynced("database/shop", "databaserole/shop")
		Eventually(login).WithArguments("shop").Should(Equal("shop_b"))
	})

	It("refuses to drop a database in use, then drops it once free", func() {
		By("restarting the client: its long-lived session did not survive the PostgreSQL restart")
		kubectl("rollout", "restart", "-n", namespace, "deploy/orders-client")
		kubectl("rollout", "status", "-n", namespace, "deploy/orders-client", "--timeout=120s")
		Eventually(clientLogs).WithArguments("session").Should(ContainSubstring("login=shop_b"))
		Expect(mustPsql("SELECT count(*) > 0 FROM pg_stat_activity WHERE datname = 'shop'")).To(Equal("t"))

		Expect(patch("database/shop", `{"spec":{"deletionPolicy":"Drop"}}`)).To(Succeed())
		kubectl("delete", "database", "shop", "-n", namespace, "--wait=false")

		Eventually(condition).WithArguments("database/shop", "Synced").Should(Equal("False/ActiveConnections"))
		message := kubectl("get", "database", "shop", "-n", namespace,
			"-o", `jsonpath={.status.conditions[?(@.type=="Synced")].message}`)
		Expect(message).To(ContainSubstring("active connection"))
		Expect(mustPsql("SELECT count(*) FROM pg_database WHERE datname = 'shop'")).To(Equal("1"))

		By("stopping the client")
		kubectl("delete", "deployment", "orders-client", "-n", namespace, "--wait=true")

		Eventually(func() error {
			_, err := kubectlE("get", "database", "shop", "-n", namespace)
			return err
		}).Should(MatchError(ContainSubstring("NotFound")))
		Expect(mustPsql("SELECT count(*) FROM pg_database WHERE datname = 'shop'")).To(Equal("0"))
	})

	It("applies both deletion policies to roles", func() {
		By("Retain (the default): the object goes, the PostgreSQL roles stay")
		kubectl("delete", "databaserole", "tenant0", "-n", namespace, "--timeout=60s")
		Expect(mustPsql("SELECT count(*) FROM pg_roles WHERE rolname IN ('tenant0', 'tenant0_a')")).To(Equal("2"))

		By("Drop: the PostgreSQL roles go too")
		Expect(patch("databaserole/tenant1", `{"spec":{"deletionPolicy":"Drop"}}`)).To(Succeed())
		kubectl("delete", "databaserole", "tenant1", "-n", namespace, "--timeout=60s")
		Expect(mustPsql("SELECT count(*) FROM pg_roles WHERE rolname LIKE 'tenant1%'")).To(Equal("0"))
	})
})

func lastLine(logs string) string {
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	return lines[len(lines)-1]
}

func backendPID(line string) string {
	_, pid, _ := strings.Cut(line, "backend_pid=")
	return pid
}
