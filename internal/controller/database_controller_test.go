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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	pgtenantv1alpha1 "github.com/franciscothierree/pgtenant-operator/api/v1alpha1"
)

// publicHasAccess is true when PUBLIC may connect to, or create temporary
// tables in, the database.
const publicHasAccess = "SELECT has_database_privilege('public', $1, 'CONNECT') " +
	"OR has_database_privilege('public', $1, 'TEMPORARY')"

var _ = Describe("Database controller", func() {
	var (
		f  *fixture
		db *pgtenantv1alpha1.Database
	)

	BeforeEach(func() {
		f = newServerFixture(pg.Port)
		db = f.newDatabase()
		f.db = db
		DeferCleanup(f.cleanup)
	})

	It("creates the database, closes it to PUBLIC and reports it", func() {
		Expect(k8sClient.Create(ctx, db)).To(Succeed())
		expectSynced(db)

		Expect(databaseExists(Default, db.Spec.Name)).To(BeTrue())
		Expect(queryBool(Default, "postgres", publicHasAccess, db.Spec.Name)).To(BeFalse())
		Expect(controllerutil.ContainsFinalizer(db, pgtenantv1alpha1.Finalizer)).To(BeTrue())
		Expect(db.Status.ObservedGeneration).To(Equal(db.Generation))

		By("reporting the server as ready, with its version")
		Eventually(func(g Gomega) {
			ready := refreshedCondition(g, f.server, pgtenantv1alpha1.ConditionReady)
			g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(f.server.Status.Version).NotTo(BeEmpty())
		}).Should(Succeed())
	})

	It("recreates a database dropped by hand and counts the repair", func() {
		Expect(k8sClient.Create(ctx, db)).To(Succeed())
		expectSynced(db)
		before := driftRepairs(databaseKind, driftDatabaseMissing)

		execSQL("postgres", `DROP DATABASE "`+db.Spec.Name+`"`)

		Eventually(func(g Gomega) {
			g.Expect(databaseExists(g, db.Spec.Name)).To(BeTrue())
			g.Expect(driftRepairs(databaseKind, driftDatabaseMissing)).To(Equal(before + 1))
		}).Should(Succeed())
	})

	It("revokes a privilege handed back to PUBLIC", func() {
		Expect(k8sClient.Create(ctx, db)).To(Succeed())
		expectSynced(db)
		before := driftRepairs(databaseKind, driftPublicAccess)

		execSQL("postgres", `GRANT TEMPORARY ON DATABASE "`+db.Spec.Name+`" TO PUBLIC`)

		Eventually(func(g Gomega) {
			g.Expect(queryBool(g, "postgres", publicHasAccess, db.Spec.Name)).To(BeFalse())
			g.Expect(driftRepairs(databaseKind, driftPublicAccess)).To(Equal(before + 1))
		}).Should(Succeed())
	})

	It("does not count the initial provisioning as drift", func() {
		missing := driftRepairs(databaseKind, driftDatabaseMissing)
		public := driftRepairs(databaseKind, driftPublicAccess)
		Expect(k8sClient.Create(ctx, db)).To(Succeed())
		expectSynced(db)
		Expect(driftRepairs(databaseKind, driftDatabaseMissing)).To(Equal(missing))
		Expect(driftRepairs(databaseKind, driftPublicAccess)).To(Equal(public))
	})

	It("keeps the database when deleted with deletionPolicy Retain", func() {
		Expect(k8sClient.Create(ctx, db)).To(Succeed())
		expectSynced(db)

		Expect(k8sClient.Delete(ctx, db)).To(Succeed())
		expectGone(db)
		Expect(databaseExists(Default, db.Spec.Name)).To(BeTrue())
	})

	It("drops the database when deleted with deletionPolicy Drop", func() {
		db.Spec.DeletionPolicy = pgtenantv1alpha1.DeletionPolicyDrop
		Expect(k8sClient.Create(ctx, db)).To(Succeed())
		expectSynced(db)

		Expect(k8sClient.Delete(ctx, db)).To(Succeed())
		expectGone(db)
		Expect(databaseExists(Default, db.Spec.Name)).To(BeFalse())
	})

	It("refuses to drop a database with active connections and says why", func() {
		db.Spec.DeletionPolicy = pgtenantv1alpha1.DeletionPolicyDrop
		Expect(k8sClient.Create(ctx, db)).To(Succeed())
		expectSynced(db)

		By("holding a connection open")
		session, err := pg.Connect(ctx, db.Spec.Name)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Delete(ctx, db)).To(Succeed())
		synced := expectNotSynced(db, pgtenantv1alpha1.ReasonActiveConnections)
		Expect(synced.Message).To(ContainSubstring("active connection"))
		Consistently(func(g Gomega) {
			g.Expect(databaseExists(g, db.Spec.Name)).To(BeTrue())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(db), db)).To(Succeed())
		}, "3s", "500ms").Should(Succeed())

		By("closing the connection")
		Expect(session.Close(ctx)).To(Succeed())
		expectGone(db)
		Expect(databaseExists(Default, db.Spec.Name)).To(BeFalse())
	})

	It("refuses a second Database for the same database, and does not let it drop the first one's", func() {
		Expect(k8sClient.Create(ctx, db)).To(Succeed())
		expectSynced(db)

		// Creation timestamps have a resolution of one second; within the
		// same second the UID decides which object is the older one.
		time.Sleep(1100 * time.Millisecond)
		twin := f.newDatabase()
		twin.Name, twin.Spec.Name = "twin", db.Spec.Name
		twin.Spec.DeletionPolicy = pgtenantv1alpha1.DeletionPolicyDrop
		Expect(k8sClient.Create(ctx, twin)).To(Succeed())
		synced := expectNotSynced(twin, pgtenantv1alpha1.ReasonNameConflict)
		Expect(synced.Message).To(ContainSubstring(`already managed by Database "db"`))

		Expect(k8sClient.Delete(ctx, twin)).To(Succeed())
		expectGone(twin)
		Expect(databaseExists(Default, db.Spec.Name)).To(BeTrue())
		expectSynced(db)
	})

	It("reports a TLS failure as a configuration error, not as an outage", func() {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.server), f.server)).To(Succeed())
		f.server.Spec.SSLMode = "require" // the test server has no TLS
		Expect(k8sClient.Update(ctx, f.server)).To(Succeed())
		Eventually(func(g Gomega) {
			ready := refreshedCondition(g, f.server, pgtenantv1alpha1.ConditionReady)
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Reason).To(Equal(pgtenantv1alpha1.ReasonTLSError))
		}).Should(Succeed())

		Expect(k8sClient.Create(ctx, db)).To(Succeed())
		expectNotSynced(db, pgtenantv1alpha1.ReasonTLSError)
	})

	It("waits for a PostgresServer that does not exist yet", func() {
		db.Spec.ServerRef.Name = "later"
		Expect(k8sClient.Create(ctx, db)).To(Succeed())
		synced := expectNotSynced(db, pgtenantv1alpha1.ReasonServerNotFound)
		Expect(synced.Message).To(ContainSubstring(`"later"`))

		later := f.server.DeepCopy()
		later.ObjectMeta = metav1.ObjectMeta{Namespace: f.namespace, Name: "later"}
		Expect(k8sClient.Create(ctx, later)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, later) })
		expectSynced(db)
	})

	It("waits for an admin Secret that does not exist yet", func() {
		admin := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: f.namespace, Name: f.server.Spec.AdminSecretRef.Name}, admin)).
			To(Succeed())
		Expect(k8sClient.Delete(ctx, admin)).To(Succeed())

		Expect(k8sClient.Create(ctx, db)).To(Succeed())
		synced := expectNotSynced(db, pgtenantv1alpha1.ReasonAdminSecretError)
		Expect(synced.Message).To(ContainSubstring(`admin Secret "pg-admin" not found`))
		Eventually(func(g Gomega) {
			ready := refreshedCondition(g, f.server, pgtenantv1alpha1.ConditionReady)
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Reason).To(Equal(pgtenantv1alpha1.ReasonAdminSecretError))
		}).Should(Succeed())

		By("creating the Secret again")
		restored := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: admin.Namespace, Name: admin.Name},
			Data:       admin.Data,
		}
		Expect(k8sClient.Create(ctx, restored)).To(Succeed())
		expectSynced(db)
	})

	DescribeTable("rejects invalid specs with CEL and schema rules",
		func(mutate func(*pgtenantv1alpha1.Database), message string) {
			mutate(db)
			err := k8sClient.Create(ctx, db)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(message))
		},
		Entry("reserved prefix", func(d *pgtenantv1alpha1.Database) { d.Spec.Name = "pg_tenant" },
			"reserved by PostgreSQL"),
		Entry("system database", func(d *pgtenantv1alpha1.Database) { d.Spec.Name = "template1" },
			"system databases cannot be managed"),
		Entry("unsafe identifier", func(d *pgtenantv1alpha1.Database) { d.Spec.Name = `x"; DROP DATABASE y; --` },
			"spec.name"),
		Entry("unknown deletion policy", func(d *pgtenantv1alpha1.Database) { d.Spec.DeletionPolicy = "Wipe" },
			"spec.deletionPolicy"),
	)
})
