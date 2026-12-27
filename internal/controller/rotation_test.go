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
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pgtenantv1alpha1 "github.com/franciscothierree/pgtenant-operator/api/v1alpha1"
	"github.com/franciscothierree/pgtenant-operator/internal/metrics"
)

var _ = Describe("Credential rotation", func() {
	var f *fixture

	BeforeEach(func() {
		f = newFixture()
		DeferCleanup(f.cleanup)
	})

	// forceRotation sets the rotate annotation and waits for the Secret to
	// switch to the other login role.
	forceRotation := func(request string) *corev1.Secret {
		GinkgoHelper()
		previous := f.credentials()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.role), f.role)).To(Succeed())
		patch := client.MergeFrom(f.role.DeepCopy())
		f.role.Annotations = map[string]string{pgtenantv1alpha1.AnnotationRotate: request}
		Expect(k8sClient.Patch(ctx, f.role, patch)).To(Succeed())

		var current *corev1.Secret
		Eventually(func(g Gomega) {
			current = f.credentials()
			g.Expect(current.Data[SecretKeyUsername]).NotTo(Equal(previous.Data[SecretKeyUsername]))
		}).Should(Succeed())
		return current
	}

	It("keeps a connected client working through a forced rotation", func() {
		before := f.credentials()
		forced := testutil.ToFloat64(metrics.Rotations.WithLabelValues(triggerForced))

		By("connecting a client with the first credential and writing data")
		session, err := tenantConn(before)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = session.Close(ctx) }()
		_, err = session.Exec(ctx, "CREATE TABLE orders (id int); INSERT INTO orders VALUES (1)")
		Expect(err).NotTo(HaveOccurred())

		By("forcing a rotation")
		after := forceRotation("first")
		Expect(string(after.Data[SecretKeyUsername])).To(Equal(f.loginB()))
		Expect(after.Data[SecretKeyPassword]).NotTo(Equal(before.Data[SecretKeyPassword]))
		Expect(testutil.ToFloat64(metrics.Rotations.WithLabelValues(triggerForced))).To(Equal(forced + 1))

		By("the open session is untouched")
		_, err = session.Exec(ctx, "INSERT INTO orders VALUES (2)")
		Expect(err).NotTo(HaveOccurred())

		By("the previous credential still opens new sessions during the grace period")
		expectLogin(Default, before)

		By("the new credential works and sees the data written with the old one")
		fresh, err := tenantConn(after)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = fresh.Close(ctx) }()
		var rows int
		Expect(fresh.QueryRow(ctx, "SELECT count(*) FROM orders").Scan(&rows)).To(Succeed())
		Expect(rows).To(Equal(2))

		By("the same request does not rotate twice")
		Consistently(func() []byte { return f.credentials().Data[SecretKeyUsername] }, "3s", "500ms").
			Should(Equal(after.Data[SecretKeyUsername]))

		By("after the grace period the previous credential is refused for new sessions")
		clock.Advance(defaultGracePeriod + time.Second)
		Eventually(func() string {
			conn, err := tenantConn(before)
			if err == nil {
				_ = conn.Close(ctx)
				return "login accepted"
			}
			if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
				return pgErr.Code
			}
			return err.Error()
		}).Should(Equal("28P01"), "the retired role has no password any more")

		By("while the session opened before the rotation is still alive")
		_, err = session.Exec(ctx, "INSERT INTO orders VALUES (3)")
		Expect(err).NotTo(HaveOccurred())
		expectLogin(Default, f.credentials())
	})

	It("postpones a second forced rotation until the grace period of the first is over", func() {
		first := f.credentials()
		second := forceRotation("one")

		By("asking again while the first credential is within its grace period")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.role), f.role)).To(Succeed())
		patch := client.MergeFrom(f.role.DeepCopy())
		f.role.Annotations[pgtenantv1alpha1.AnnotationRotate] = "two"
		Expect(k8sClient.Patch(ctx, f.role, patch)).To(Succeed())

		Consistently(func(g Gomega) {
			g.Expect(f.credentials().Data).To(Equal(second.Data))
			expectLogin(g, first)
			expectLogin(g, second)
		}, "4s", "500ms").Should(Succeed())
		events := &eventsv1.EventList{}
		Eventually(func(g Gomega) []string {
			g.Expect(k8sClient.List(ctx, events, client.InNamespace(f.namespace))).To(Succeed())
			reasons := make([]string, 0, len(events.Items))
			for _, event := range events.Items {
				reasons = append(reasons, event.Reason)
			}
			return reasons
		}).Should(ContainElement("RotationDeferred"))

		By("the postponement was announced once, not at every pass of the wait")
		Expect(f.credentials().Annotations).To(HaveKeyWithValue(annotationRotateDeferred, "forced:two"))
		for _, event := range events.Items {
			if event.Reason == "RotationDeferred" {
				Expect(event.Series).To(BeNil(), "a repeated event is recorded as a series")
			}
		}

		By("once the grace period is over the postponed rotation happens")
		clock.Advance(defaultGracePeriod + time.Second)
		Eventually(func(g Gomega) {
			third := f.credentials()
			g.Expect(string(third.Data[SecretKeyUsername])).To(Equal(f.loginA()))
			g.Expect(third.Data[SecretKeyPassword]).NotTo(Equal(first.Data[SecretKeyPassword]))
			g.Expect(third.Annotations).NotTo(HaveKey(annotationRotateDeferred))
			expectLogin(g, third)
		}).Should(Succeed())
		expectLogin(Default, second)
	})

	It("rebuilds a Secret deleted during the grace period on the older login role, keeping the lost credential valid", func() {
		first := f.credentials()
		second := forceRotation("one")
		Eventually(func(g Gomega) string {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.role), f.role)).To(Succeed())
			return f.role.Status.ActiveUsername
		}).Should(Equal(f.loginB()))

		By("deleting the Secret while both login roles are open")
		Expect(k8sClient.Delete(ctx, second)).To(Succeed())
		var third *corev1.Secret
		Eventually(func(g Gomega) {
			third = &corev1.Secret{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(second), third)).To(Succeed())
			g.Expect(third.UID).NotTo(Equal(second.UID))
			expectLogin(g, third)
		}).Should(Succeed())

		By("the new credential took the login role published before the lost one")
		Expect(string(third.Data[SecretKeyUsername])).To(Equal(f.loginA()))
		Expect(third.Data[SecretKeyPassword]).NotTo(Equal(first.Data[SecretKeyPassword]))
		By("whoever read the lost Secret keeps the grace period")
		expectLogin(Default, second)
		Expect(third.Annotations[annotationPreviousRetired]).To(Equal("false"))

		By("and loses it at the end")
		clock.Advance(defaultGracePeriod + time.Second)
		Eventually(func(g Gomega) bool {
			return queryBool(g, "postgres", "SELECT rolcanlogin FROM pg_roles WHERE rolname = $1", f.loginB())
		}).Should(BeFalse())
		expectLogin(Default, f.credentials())
	})

	It("re-disables a retired login role that was re-enabled by hand", func() {
		forceRotation("retire")
		clock.Advance(defaultGracePeriod + time.Second)
		canLogin := func(g Gomega) bool {
			return queryBool(g, "postgres", "SELECT rolcanlogin FROM pg_roles WHERE rolname = $1", f.loginA())
		}
		Eventually(canLogin).Should(BeFalse())
		Eventually(func() string { return f.credentials().Annotations[annotationPreviousRetired] }).Should(Equal("true"))
		before := driftRepairs(databaseRoleKind, driftRetiredLoginRole)

		execSQL("postgres", `ALTER ROLE "`+f.loginA()+`" LOGIN PASSWORD 'back-door'`)

		Eventually(func(g Gomega) {
			g.Expect(canLogin(g)).To(BeFalse())
			g.Expect(driftRepairs(databaseRoleKind, driftRetiredLoginRole)).To(Equal(before + 1))
		}).Should(Succeed())
	})

	It("rotates on schedule and alternates between the two login roles", func() {
		scheduled := testutil.ToFloat64(metrics.Rotations.WithLabelValues(triggerScheduled))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.role), f.role)).To(Succeed())
		f.role.Spec.Rotation = &pgtenantv1alpha1.Rotation{Interval: metav1.Duration{Duration: time.Hour}}
		Expect(k8sClient.Update(ctx, f.role)).To(Succeed())
		expectSynced(f.role)
		Expect(f.role.Spec.Rotation.GracePeriod.Duration).To(Equal(defaultGracePeriod), "defaulted by the CRD")
		Expect(f.role.Status.NextRotationTime).NotTo(BeNil())
		Expect(f.role.Status.NextRotationTime.Sub(f.role.Status.LastRotationTime.Time)).To(Equal(time.Hour))

		By("nothing happens before the interval has elapsed")
		Consistently(func() string { return string(f.credentials().Data[SecretKeyUsername]) }, "2s", "500ms").
			Should(Equal(f.loginA()))

		for _, expected := range []string{f.loginB(), f.loginA()} {
			clock.Advance(time.Hour + time.Second)
			Eventually(func(g Gomega) {
				secret := f.credentials()
				g.Expect(string(secret.Data[SecretKeyUsername])).To(Equal(expected))
				expectLogin(g, secret)
			}).Should(Succeed())
		}
		Expect(testutil.ToFloat64(metrics.Rotations.WithLabelValues(triggerScheduled))).To(Equal(scheduled + 2))
	})

	It("never writes a password to status, events or logs", func() {
		first := f.credentials()
		execSQL("postgres", `ALTER ROLE "`+f.loginA()+`" PASSWORD 'changed-by-hand'`)
		Eventually(func(g Gomega) { expectLogin(g, first) }).Should(Succeed())
		second := forceRotation("leak-check")

		By("waiting for the events of the drift repair and of the rotation")
		events := &eventsv1.EventList{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.List(ctx, events, client.InNamespace(f.namespace))).To(Succeed())
			reasons := map[string]bool{}
			for _, event := range events.Items {
				reasons[event.Reason] = true
			}
			g.Expect(reasons).To(And(HaveKey("DriftRepaired"), HaveKey("CredentialRotated")))
		}).Should(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.role), f.role)).To(Succeed())
		role, err := json.Marshal(f.role)
		Expect(err).NotTo(HaveOccurred())
		recorded, err := json.Marshal(events)
		Expect(err).NotTo(HaveOccurred())

		for _, secret := range []string{
			string(first.Data[SecretKeyPassword]), string(second.Data[SecretKeyPassword]), pg.Password,
		} {
			Expect(secret).NotTo(BeEmpty())
			Expect(string(role)).NotTo(ContainSubstring(secret), "DatabaseRole object")
			Expect(string(recorded)).NotTo(ContainSubstring(secret), "events")
			Expect(logs.String()).NotTo(ContainSubstring(secret), "operator logs")
		}
	})
})
