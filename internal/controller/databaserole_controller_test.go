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
package controller

import (
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pgtenantv1alpha1 "github.com/franciscothierree/pgtenant-operator/api/v1alpha1"
	"github.com/franciscothierree/pgtenant-operator/internal/postgres"
)

const (
	hasDatabasePrivilege = "SELECT has_database_privilege($1, $2, $3)"
	hasSchemaPrivilege   = "SELECT has_schema_privilege($1, 'public', $2)"
)

var _ = Describe("DatabaseRole controller", func() {
	var f *fixture

	BeforeEach(func() {
		f = newFixture()
		DeferCleanup(f.cleanup)
	})

	It("creates the roles, the grants and a Secret that logs in", func() {
		group := f.role.Spec.RoleName
		secret := f.credentials()

		By("publishing the first login role with everything needed to connect")
		Expect(string(secret.Data[SecretKeyUsername])).To(Equal(f.loginA()))
		Expect(secret.Data[SecretKeyPassword]).To(HaveLen(32))
		Expect(string(secret.Data[SecretKeyDatabase])).To(Equal(f.db.Spec.Name))
		Expect(string(secret.Data[SecretKeyHost])).To(Equal(pg.Host))
		Expect(string(secret.Data[SecretKeyPort])).To(Equal(fmt.Sprint(pg.Port)))
		Expect(metav1.IsControlledBy(secret, f.role)).To(BeTrue())

		By("granting CONNECT and the schema privileges to the group role only")
		Expect(queryBool(Default, "postgres", hasDatabasePrivilege, group, f.db.Spec.Name, "CONNECT")).To(BeTrue())
		Expect(queryBool(Default, "postgres", hasDatabasePrivilege, group, f.db.Spec.Name, "CREATE")).To(BeFalse())
		Expect(queryBool(Default, f.db.Spec.Name, hasSchemaPrivilege, group, "CREATE")).To(BeTrue())
		Expect(queryBool(Default, "postgres", "SELECT NOT rolcanlogin FROM pg_roles WHERE rolname = $1", group)).
			To(BeTrue())

		By("logging in with the Secret and acting as the group role")
		conn, err := tenantConn(secret)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = conn.Close(ctx) }()
		var sessionUser, currentUser string
		Expect(conn.QueryRow(ctx, "SELECT session_user, current_user").Scan(&sessionUser, &currentUser)).To(Succeed())
		Expect(sessionUser).To(Equal(f.loginA()))
		Expect(currentUser).To(Equal(group))
		_, err = conn.Exec(ctx, "CREATE TABLE notes (id int)")
		Expect(err).NotTo(HaveOccurred())

		By("reporting status without waiting for the other login role")
		Expect(f.role.Status.ActiveUsername).To(Equal(f.loginA()))
		Expect(f.role.Status.SecretName).To(Equal(secret.Name))
		Expect(f.role.Status.LastRotationTime).NotTo(BeNil())
		Expect(f.role.Status.NextRotationTime).To(BeNil())
		Expect(roleExists(Default, f.loginB())).To(BeFalse())
	})

	It("keeps a tenant out of another tenant's database", func() {
		other := newFixture()
		DeferCleanup(other.cleanup)

		secret := f.credentials()
		uri := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable&connect_timeout=5",
			secret.Data[SecretKeyUsername], secret.Data[SecretKeyPassword], pg.Host, pg.Port, other.db.Spec.Name)
		foreign := &corev1.Secret{Data: map[string][]byte{SecretKeyURI: []byte(uri)}}
		_, err := tenantConn(foreign)
		Expect(err).To(MatchError(ContainSubstring("permission denied for database")))
	})

	It("applies a change of grants in both directions", func() {
		group := f.role.Spec.RoleName
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.role), f.role)).To(Succeed())
		f.role.Spec.Grants = pgtenantv1alpha1.Grants{Database: []pgtenantv1alpha1.DatabasePrivilege{"CREATE", "TEMPORARY"}}
		Expect(k8sClient.Update(ctx, f.role)).To(Succeed())
		expectSynced(f.role)

		Expect(queryBool(Default, "postgres", hasDatabasePrivilege, group, f.db.Spec.Name, "CREATE")).To(BeTrue())
		Expect(queryBool(Default, "postgres", hasDatabasePrivilege, group, f.db.Spec.Name, "TEMPORARY")).To(BeTrue())
		Expect(queryBool(Default, f.db.Spec.Name,
			"SELECT NOT EXISTS (SELECT 1 FROM pg_namespace n, aclexplode(n.nspacl) a JOIN pg_roles r ON r.oid = a.grantee "+
				"WHERE r.rolname = $1)", group)).To(BeTrue(), "schema grants removed from the spec must be revoked")
	})

	It("reports a schema that does not exist", func() {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.role), f.role)).To(Succeed())
		f.role.Spec.Grants.Schemas = append(f.role.Spec.Grants.Schemas, pgtenantv1alpha1.SchemaGrant{
			Name: "reporting", Privileges: []pgtenantv1alpha1.SchemaPrivilege{"USAGE"},
		})
		Expect(k8sClient.Update(ctx, f.role)).To(Succeed())
		synced := expectNotSynced(f.role, pgtenantv1alpha1.ReasonSchemaNotFound)
		Expect(synced.Message).To(ContainSubstring(`"reporting"`))

		execSQL(f.db.Spec.Name, "CREATE SCHEMA reporting")
		expectSynced(f.role)
	})

	// Each entry changes PostgreSQL behind the operator's back, then expects
	// the change to be undone and counted under the given drift type.
	DescribeTable("repairs manual drift",
		func(driftType string, statement func(f *fixture) (database, sql string), repaired func(g Gomega, f *fixture)) {
			before := driftRepairs(databaseRoleKind, driftType)
			database, sql := statement(f)
			execSQL(database, sql)

			Eventually(func(g Gomega) {
				g.Expect(driftRepairs(databaseRoleKind, driftType)).To(BeNumerically(">", before))
				repaired(g, f)
			}).Should(Succeed())
			expectSynced(f.role)
		},
		Entry("a password changed by hand", driftPassword,
			func(f *fixture) (string, string) {
				return "postgres", fmt.Sprintf(`ALTER ROLE %q PASSWORD 'changed-by-hand'`, f.loginA())
			},
			func(g Gomega, f *fixture) { expectLogin(g, f.credentials()) }),
		Entry("a login role locked by hand", driftLoginRole,
			func(f *fixture) (string, string) {
				return "postgres", fmt.Sprintf(`ALTER ROLE %q NOLOGIN CONNECTION LIMIT 0`, f.loginA())
			},
			func(g Gomega, f *fixture) { expectLogin(g, f.credentials()) }),
		Entry("a login role removed from its group", driftLoginRole,
			func(f *fixture) (string, string) {
				return "postgres", fmt.Sprintf(`REVOKE %q FROM %q`, f.role.Spec.RoleName, f.loginA())
			},
			func(g Gomega, f *fixture) {
				g.Expect(queryBool(g, "postgres", "SELECT pg_has_role($1, $2, 'MEMBER')", f.loginA(), f.role.Spec.RoleName)).
					To(BeTrue())
			}),
		Entry("a login role dropped by hand", driftLoginRole,
			func(f *fixture) (string, string) {
				return "postgres", fmt.Sprintf(`DROP ROLE %q`, f.loginA())
			},
			func(g Gomega, f *fixture) { expectLogin(g, f.credentials()) }),
		Entry("a login role added to a predefined role", driftLoginRole,
			func(f *fixture) (string, string) {
				return "postgres", fmt.Sprintf(`GRANT pg_read_all_data TO %q`, f.loginA())
			},
			func(g Gomega, f *fixture) {
				g.Expect(queryBool(g, "postgres", "SELECT pg_has_role($1, 'pg_read_all_data', 'MEMBER')", f.loginA())).
					To(BeFalse())
				expectLogin(g, f.credentials())
			}),
		Entry("the group role added to a predefined role", driftRole,
			func(f *fixture) (string, string) {
				return "postgres", fmt.Sprintf(`GRANT pg_write_all_data TO %q`, f.role.Spec.RoleName)
			},
			func(g Gomega, f *fixture) {
				g.Expect(queryBool(g, "postgres", "SELECT pg_has_role($1, 'pg_write_all_data', 'MEMBER')",
					f.role.Spec.RoleName)).To(BeFalse())
			}),
		Entry("a privilege escalation on the group role", driftRole,
			func(f *fixture) (string, string) {
				return "postgres", fmt.Sprintf(`ALTER ROLE %q SUPERUSER CREATEDB`, f.role.Spec.RoleName)
			},
			func(g Gomega, f *fixture) {
				g.Expect(queryBool(g, "postgres", "SELECT rolsuper OR rolcreatedb FROM pg_roles WHERE rolname = $1",
					f.role.Spec.RoleName)).To(BeFalse())
			}),
		Entry("a revoked CONNECT privilege", driftDatabasePrivileges,
			func(f *fixture) (string, string) {
				return "postgres", fmt.Sprintf(`REVOKE CONNECT ON DATABASE %q FROM %q`, f.db.Spec.Name, f.role.Spec.RoleName)
			},
			func(g Gomega, f *fixture) { expectLogin(g, f.credentials()) }),
		Entry("an extra database privilege", driftDatabasePrivileges,
			func(f *fixture) (string, string) {
				return "postgres", fmt.Sprintf(`GRANT CREATE ON DATABASE %q TO %q`, f.db.Spec.Name, f.role.Spec.RoleName)
			},
			func(g Gomega, f *fixture) {
				g.Expect(queryBool(g, "postgres", hasDatabasePrivilege, f.role.Spec.RoleName, f.db.Spec.Name, "CREATE")).
					To(BeFalse())
			}),
		Entry("a revoked schema privilege", driftSchemaPrivileges,
			func(f *fixture) (string, string) {
				return f.db.Spec.Name, fmt.Sprintf(`REVOKE CREATE ON SCHEMA public FROM %q`, f.role.Spec.RoleName)
			},
			func(g Gomega, f *fixture) {
				g.Expect(queryBool(g, f.db.Spec.Name, hasSchemaPrivilege, f.role.Spec.RoleName, "CREATE")).To(BeTrue())
			}),
	)

	It("recreates a deleted Secret on the other login role, keeping the lost credential valid", func() {
		before := driftRepairs(databaseRoleKind, driftSecret)
		old := f.credentials()
		Expect(k8sClient.Delete(ctx, old)).To(Succeed())

		Eventually(func(g Gomega) {
			secret := &corev1.Secret{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(old), secret)).To(Succeed())
			g.Expect(secret.UID).NotTo(Equal(old.UID))
			g.Expect(string(secret.Data[SecretKeyUsername])).To(Equal(f.loginB()))
			expectLogin(g, secret)
		}).Should(Succeed())
		expectLogin(Default, old)
		Expect(driftRepairs(databaseRoleKind, driftSecret)).To(Equal(before + 1))
	})

	It("does not overwrite a Secret it does not own", func() {
		foreign := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: "taken"},
			StringData: map[string]string{"keep": "me"},
		}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())

		role := f.newRole()
		role.Name, role.Spec.SecretName = "second", foreign.Name
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, role) })

		expectNotSynced(role, pgtenantv1alpha1.ReasonSecretConflict)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), foreign)).To(Succeed())
		Expect(foreign.Data).To(HaveKeyWithValue("keep", []byte("me")))
	})

	It("waits for its Database to be ready", func() {
		role := f.newRole()
		role.Name, role.Spec.DatabaseRef.Name = "early", "later"
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, role) })
		expectNotSynced(role, pgtenantv1alpha1.ReasonDatabaseNotReady)

		db := f.newDatabase()
		db.Name = "later"
		Expect(k8sClient.Create(ctx, db)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, db) })
		expectSynced(role)
	})

	It("keeps the roles when deleted with deletionPolicy Retain", func() {
		Expect(k8sClient.Delete(ctx, f.role)).To(Succeed())
		expectGone(f.role)
		Expect(roleExists(Default, f.role.Spec.RoleName)).To(BeTrue())
		Expect(roleExists(Default, f.loginA())).To(BeTrue())
	})

	It("drops the roles with deletionPolicy Drop, but not while a session is open", func() {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.role), f.role)).To(Succeed())
		f.role.Spec.DeletionPolicy = pgtenantv1alpha1.DeletionPolicyDrop
		Expect(k8sClient.Update(ctx, f.role)).To(Succeed())
		expectSynced(f.role)

		session, err := tenantConn(f.credentials())
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Delete(ctx, f.role)).To(Succeed())
		synced := expectNotSynced(f.role, pgtenantv1alpha1.ReasonActiveConnections)
		Expect(synced.Message).To(ContainSubstring("1 active session"))

		By("the refused drop changed nothing: the roles, the grants and the credential are as before")
		Expect(roleExists(Default, f.role.Spec.RoleName)).To(BeTrue())
		Expect(roleExists(Default, f.loginA())).To(BeTrue())
		Expect(queryBool(Default, f.db.Spec.Name, hasSchemaPrivilege, f.role.Spec.RoleName, "CREATE")).To(BeTrue())
		Expect(queryBool(Default, "postgres", hasDatabasePrivilege, f.role.Spec.RoleName, f.db.Spec.Name, "CONNECT")).
			To(BeTrue())
		_, err = session.Exec(ctx, "SELECT 1")
		Expect(err).NotTo(HaveOccurred())
		expectLogin(Default, f.credentials())

		Expect(session.Close(ctx)).To(Succeed())
		expectGone(f.role)
		Expect(roleExists(Default, f.role.Spec.RoleName)).To(BeFalse())
		Expect(roleExists(Default, f.loginA())).To(BeFalse())
	})

	It("leaves schemas created by the tenant alone", func() {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.role), f.role)).To(Succeed())
		f.role.Spec.Grants.Database = []pgtenantv1alpha1.DatabasePrivilege{"CREATE"}
		Expect(k8sClient.Update(ctx, f.role)).To(Succeed())
		expectSynced(f.role)

		By("the tenant creates a schema and shares it, which writes the owner into the schema ACL")
		session, err := tenantConn(f.credentials())
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = session.Close(ctx) }()
		_, err = session.Exec(ctx, "CREATE SCHEMA private; GRANT USAGE ON SCHEMA private TO PUBLIC")
		Expect(err).NotTo(HaveOccurred())

		before := driftRepairs(databaseRoleKind, driftSchemaPrivileges)
		Consistently(func(g Gomega) {
			g.Expect(driftRepairs(databaseRoleKind, driftSchemaPrivileges)).To(Equal(before))
			_, err := session.Exec(ctx, "CREATE TABLE IF NOT EXISTS private.t (id int)")
			g.Expect(err).NotTo(HaveOccurred())
		}, "4s", "500ms").Should(Succeed())
	})

	It("refuses a roleName that collides with the operator's own admin role", func() {
		role := f.newRole()
		role.Name, role.Spec.RoleName = "admin-clash", pg.User
		role.Spec.DeletionPolicy = pgtenantv1alpha1.DeletionPolicyDrop
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, role) })

		expectNotSynced(role, pgtenantv1alpha1.ReasonRoleNameConflict)
		adminIntact := func() bool {
			return queryBool(Default, "postgres", "SELECT rolsuper AND rolcanlogin FROM pg_roles WHERE rolname = $1", pg.User)
		}
		Expect(adminIntact()).To(BeTrue())

		By("deleting the refused object with Drop releases it and leaves the admin role alone")
		Expect(k8sClient.Delete(ctx, role)).To(Succeed())
		expectGone(role)
		Expect(adminIntact()).To(BeTrue())
	})

	It("does not drop a role that owns tenant data, and says why", func() {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.role), f.role)).To(Succeed())
		f.role.Spec.DeletionPolicy = pgtenantv1alpha1.DeletionPolicyDrop
		Expect(k8sClient.Update(ctx, f.role)).To(Succeed())
		expectSynced(f.role)

		session, err := tenantConn(f.credentials())
		Expect(err).NotTo(HaveOccurred())
		_, err = session.Exec(ctx, "CREATE TABLE invoices (id int)")
		Expect(err).NotTo(HaveOccurred())
		Expect(session.Close(ctx)).To(Succeed())

		Expect(k8sClient.Delete(ctx, f.role)).To(Succeed())
		synced := expectNotSynced(f.role, pgtenantv1alpha1.ReasonRoleOwnsObjects)
		Expect(synced.Message).To(ContainSubstring("still own objects"))

		By("the refused drop changed nothing: the roles and the credential still work")
		Expect(roleExists(Default, f.role.Spec.RoleName)).To(BeTrue())
		Expect(roleExists(Default, f.loginA())).To(BeTrue())
		expectLogin(Default, f.credentials())

		By("removing the data: the role can then go")
		execSQL(f.db.Spec.Name, "DROP TABLE invoices")
		expectGone(f.role)
		Expect(roleExists(Default, f.role.Spec.RoleName)).To(BeFalse())
	})

	It("does not drop while a login role owns objects, and revokes nothing", func() {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.role), f.role)).To(Succeed())
		f.role.Spec.DeletionPolicy = pgtenantv1alpha1.DeletionPolicyDrop
		Expect(k8sClient.Update(ctx, f.role)).To(Succeed())
		expectSynced(f.role)

		By("a session leaves the group role and creates a table as the login role itself")
		session, err := tenantConn(f.credentials())
		Expect(err).NotTo(HaveOccurred())
		_, err = session.Exec(ctx, "SET ROLE NONE; CREATE TABLE mine (id int)")
		Expect(err).NotTo(HaveOccurred())
		Expect(session.Close(ctx)).To(Succeed())
		Expect(queryBool(Default, f.db.Spec.Name,
			"SELECT tableowner = $1 FROM pg_tables WHERE tablename = 'mine'", f.loginA())).To(BeTrue())

		Expect(k8sClient.Delete(ctx, f.role)).To(Succeed())
		expectNotSynced(f.role, pgtenantv1alpha1.ReasonRoleOwnsObjects)
		Expect(queryBool(Default, f.db.Spec.Name, hasSchemaPrivilege, f.role.Spec.RoleName, "CREATE")).To(BeTrue())
		Expect(queryBool(Default, "postgres", hasDatabasePrivilege, f.role.Spec.RoleName, f.db.Spec.Name, "CONNECT")).
			To(BeTrue())
		expectLogin(Default, f.credentials())

		execSQL(f.db.Spec.Name, "DROP TABLE mine")
		expectGone(f.role)
		Expect(roleExists(Default, f.loginA())).To(BeFalse())
	})

	It("waits, with its logins closed, while the role holds privileges the operator did not grant", func() {
		group := f.role.Spec.RoleName
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.role), f.role)).To(Succeed())
		f.role.Spec.DeletionPolicy = pgtenantv1alpha1.DeletionPolicyDrop
		Expect(k8sClient.Update(ctx, f.role)).To(Succeed())
		expectSynced(f.role)
		execSQL(f.db.Spec.Name, fmt.Sprintf(`CREATE TABLE shared (id int); GRANT SELECT ON shared TO %q`, group))

		Expect(k8sClient.Delete(ctx, f.role)).To(Succeed())
		synced := expectNotSynced(f.role, pgtenantv1alpha1.ReasonRoleOwnsObjects)
		Expect(synced.Message).To(ContainSubstring("the operator did not grant"))

		By("this refusal comes after the first changes: the roles exist, but logins are closed")
		Expect(roleExists(Default, group)).To(BeTrue())
		Expect(queryBool(Default, "postgres", "SELECT rolcanlogin FROM pg_roles WHERE rolname = $1", f.loginA())).
			To(BeFalse())

		By("revoking the privilege: the roles can then go")
		execSQL(f.db.Spec.Name, fmt.Sprintf(`REVOKE SELECT ON shared FROM %q`, group))
		expectGone(f.role)
		Expect(roleExists(Default, group)).To(BeFalse())
	})

	It("closes logins before the session count that allows a drop", func() {
		admin, err := postgres.Connect(ctx, postgres.Config{
			Host: pg.Host, Port: pg.Port, User: pg.User, Password: pg.Password, SSLMode: "disable",
		}, "postgres")
		Expect(err).NotTo(HaveOccurred())
		defer admin.Close(ctx)

		// A role no DatabaseRole manages: nothing reopens it during the test.
		login := uniqueName("closing_")
		execSQL("postgres", fmt.Sprintf(`CREATE ROLE %q LOGIN PASSWORD 'closing'`, login))
		connect := func() (*pgx.Conn, error) {
			return pgx.Connect(ctx, pg.ConnString(login, "closing", "postgres"))
		}
		session, err := connect()
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = session.Close(ctx) }()

		By("the open session is counted, and from then on nobody else gets in")
		sessions, err := admin.CloseLogins(ctx, login, login+"_absent")
		Expect(err).NotTo(HaveOccurred())
		Expect(sessions).To(Equal(1))
		_, err = connect()
		Expect(err).To(MatchError(ContainSubstring("28000")))

		By("the session that was open is not terminated")
		_, err = session.Exec(ctx, "SELECT 1")
		Expect(err).NotTo(HaveOccurred())
	})

	It("gives up on a statement that hangs, without holding up the other resources", func() {
		other := newFixture()
		DeferCleanup(other.cleanup)

		By("locking a catalog of the tenant database: the operator's next query on it waits for ever")
		blocker, err := pg.Connect(ctx, f.db.Spec.Name)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = blocker.Close(ctx) }()
		_, err = blocker.Exec(ctx, "BEGIN; LOCK TABLE pg_catalog.pg_namespace IN ACCESS EXCLUSIVE MODE")
		Expect(err).NotTo(HaveOccurred())

		synced := expectNotSynced(f.role, pgtenantv1alpha1.ReasonServerUnreachable)
		Expect(synced.Message).To(ContainSubstring("the pass did not finish within"))

		By("the worker is not stuck: drift on another tenant is still repaired")
		execSQL("postgres", fmt.Sprintf(`ALTER ROLE %q CREATEDB`, other.role.Spec.RoleName))
		Eventually(func(g Gomega) bool {
			return queryBool(g, "postgres", "SELECT rolcreatedb FROM pg_roles WHERE rolname = $1", other.role.Spec.RoleName)
		}).Should(BeFalse())

		By("releasing the lock")
		_, err = blocker.Exec(ctx, "ROLLBACK")
		Expect(err).NotTo(HaveOccurred())
		expectSynced(f.role)
	})

	It("refuses a roleName that overlaps the login roles of another DatabaseRole", func() {
		time.Sleep(1100 * time.Millisecond) // see the Database test: timestamps have a one-second resolution
		clash := f.newRole()
		clash.Name, clash.Spec.RoleName = "clash", f.loginA()
		clash.Spec.DeletionPolicy = pgtenantv1alpha1.DeletionPolicyDrop
		Expect(k8sClient.Create(ctx, clash)).To(Succeed())
		synced := expectNotSynced(clash, pgtenantv1alpha1.ReasonRoleNameConflict)
		Expect(synced.Message).To(ContainSubstring(`already used by DatabaseRole "app"`))

		By("deleting the refused object with Drop leaves the first one's login role alone")
		Expect(k8sClient.Delete(ctx, clash)).To(Succeed())
		expectGone(clash)
		Expect(roleExists(Default, f.loginA())).To(BeTrue())
		expectLogin(Default, f.credentials())
	})

	DescribeTable("rejects invalid specs with CEL and schema rules",
		func(mutate func(*pgtenantv1alpha1.DatabaseRole), message string) {
			role := f.newRole()
			role.Name = "invalid"
			mutate(role)
			err := k8sClient.Create(ctx, role)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(message))
		},
		Entry("reserved prefix", func(r *pgtenantv1alpha1.DatabaseRole) { r.Spec.RoleName = "pg_monitor" },
			"reserved by PostgreSQL"),
		Entry("reserved role name", func(r *pgtenantv1alpha1.DatabaseRole) { r.Spec.RoleName = "public" },
			"public and none are reserved"),
		Entry("rotation faster than a minute", func(r *pgtenantv1alpha1.DatabaseRole) {
			r.Spec.Rotation = &pgtenantv1alpha1.Rotation{
				Interval:    metav1.Duration{Duration: 30 * time.Second},
				GracePeriod: &metav1.Duration{Duration: time.Second},
			}
		}, "interval must be at least 1m"),
		Entry("grace period not shorter than the interval", func(r *pgtenantv1alpha1.DatabaseRole) {
			r.Spec.Rotation = &pgtenantv1alpha1.Rotation{
				Interval:    metav1.Duration{Duration: time.Hour},
				GracePeriod: &metav1.Duration{Duration: time.Hour},
			}
		}, "gracePeriod must be shorter than interval"),
		Entry("unknown privilege", func(r *pgtenantv1alpha1.DatabaseRole) {
			r.Spec.Grants.Database = []pgtenantv1alpha1.DatabasePrivilege{"ALL"}
		}, "spec.grants.database"),
	)
})
