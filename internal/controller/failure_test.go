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
	"context"
	"errors"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pgtenantv1alpha1 "github.com/franciscothierree/pgtenant-operator/api/v1alpha1"
	"github.com/franciscothierree/pgtenant-operator/internal/metrics"
	"github.com/franciscothierree/pgtenant-operator/test/pgtest"
)

// dyingClient makes the manager die at the worst moment of a DatabaseRole
// reconciliation: the password has been set in PostgreSQL and the Secret that
// should carry it is about to be written. The write never reaches the API
// server. Create covers first provisioning, Update covers a rotation.
type dyingClient struct {
	client.Client
	kill context.CancelFunc
	died atomic.Bool
}

func (c *dyingClient) die() error {
	c.died.Store(true)
	c.kill()
	return errors.New("process killed before the Secret was written")
}

func (c *dyingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, isSecret := obj.(*corev1.Secret); isSecret {
		return c.die()
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c *dyingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, isSecret := obj.(*corev1.Secret); isSecret {
		return c.die()
	}
	return c.Client.Update(ctx, obj, opts...)
}

var _ = Describe("Failure modes", Ordered, func() {
	// These tests run their own managers: the default one is stopped for the
	// duration so that it cannot finish the work behind their back.
	BeforeAll(func() { defaultManager.stop() })
	AfterAll(func() { defaultManager = startManager(managerConfig{}) })

	// provisionWithoutRole creates a server and a synced Database, using a
	// short-lived manager, and returns a DatabaseRole that is not created yet.
	provisionWithoutRole := func() *fixture {
		GinkgoHelper()
		setup := startManager(managerConfig{})
		defer setup.stop()
		f := newServerFixture(pg.Port)
		f.db = f.newDatabase()
		Expect(k8sClient.Create(ctx, f.db)).To(Succeed())
		expectSynced(f.db)
		f.role = f.newRole()
		DeferCleanup(f.cleanup)
		return f
	}

	expectHalfProvisioned := func(f *fixture) {
		GinkgoHelper()
		Expect(roleExists(Default, f.role.Spec.RoleName)).To(BeTrue(), "group role created before the crash")
		Expect(roleExists(Default, f.loginA())).To(BeTrue(), "login role created before the crash")
		err := k8sClient.Get(ctx, client.ObjectKey{Namespace: f.namespace, Name: f.role.Name}, &corev1.Secret{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the Secret must not exist yet")
	}

	It("converges after a crash between role creation and Secret write", func() {
		f := provisionWithoutRole()

		By("running a manager that dies just before writing the Secret")
		var dying *dyingClient
		crashing := startManager(managerConfig{
			wrapRoleClient: func(inner client.Client, kill context.CancelFunc) client.Client {
				dying = &dyingClient{Client: inner, kill: kill}
				return dying
			},
		})
		Expect(k8sClient.Create(ctx, f.role)).To(Succeed())
		crashing.wait()
		Expect(dying.died.Load()).To(BeTrue())
		expectHalfProvisioned(f)

		By("starting a new manager, as a restarted pod would")
		restarted := startManager(managerConfig{})
		defer restarted.stop()
		expectSynced(f.role)
		secret := f.credentials()
		expectLogin(Default, secret)

		By("the credential is on the second login role: the first one is open and could be in use")
		Expect(string(secret.Data[SecretKeyUsername])).To(Equal(f.loginB()))
		Expect(secret.Annotations[annotationPreviousRetired]).To(Equal("false"))
		Expect(queryBool(Default, "postgres", "SELECT rolcanlogin FROM pg_roles WHERE rolname = $1", f.loginA())).
			To(BeTrue(), "the first login role keeps its grace period, with a password nobody received")
	})

	It("converges after a crash in the middle of a rotation, without ever invalidating the Secret", func() {
		f := provisionWithoutRole()
		setup := startManager(managerConfig{})
		Expect(k8sClient.Create(ctx, f.role)).To(Succeed())
		expectSynced(f.role)
		setup.stop()
		before := f.credentials()

		By("running a manager that dies after setting the new password, before switching the Secret")
		var dying *dyingClient
		crashing := startManager(managerConfig{
			wrapRoleClient: func(inner client.Client, kill context.CancelFunc) client.Client {
				dying = &dyingClient{Client: inner, kill: kill}
				return dying
			},
		})
		patch := client.MergeFrom(f.role.DeepCopy())
		f.role.Annotations = map[string]string{pgtenantv1alpha1.AnnotationRotate: "crash"}
		Expect(k8sClient.Patch(ctx, f.role, patch)).To(Succeed())
		crashing.wait()
		Expect(dying.died.Load()).To(BeTrue())

		By("the Secret was not switched and what it holds still logs in")
		Expect(roleExists(Default, f.loginB())).To(BeTrue(), "the idle login role was prepared before the crash")
		Expect(f.credentials().ResourceVersion).To(Equal(before.ResourceVersion))
		expectLogin(Default, before)

		By("a new manager completes the rotation")
		restarted := startManager(managerConfig{})
		defer restarted.stop()
		Eventually(func(g Gomega) {
			secret := f.credentials()
			g.Expect(string(secret.Data[SecretKeyUsername])).To(Equal(f.loginB()))
			expectLogin(g, secret)
		}).Should(Succeed())
		expectLogin(Default, before)
	})

	It("hands over to another replica when the leader is killed mid-reconcile", func() {
		f := provisionWithoutRole()
		const leaseName = "pgtenant-failover-test"
		holder := func(g Gomega) string {
			lease := &coordinationv1.Lease{}
			key := client.ObjectKey{Namespace: metav1.NamespaceDefault, Name: leaseName}
			g.Expect(k8sClient.Get(ctx, key, lease)).To(Succeed())
			g.Expect(lease.Spec.HolderIdentity).NotTo(BeNil())
			return *lease.Spec.HolderIdentity
		}

		By("electing a first replica that will die before writing the Secret")
		var dying *dyingClient
		leader := startManager(managerConfig{
			leaderElectionID: leaseName,
			wrapRoleClient: func(inner client.Client, kill context.CancelFunc) client.Client {
				dying = &dyingClient{Client: inner, kill: kill}
				return dying
			},
		})
		Eventually(leader.mgr.Elected()).Should(BeClosed())
		firstHolder := holder(Default)

		By("starting a second replica, which waits for the lease")
		standby := startManager(managerConfig{leaderElectionID: leaseName})
		defer standby.stop()
		Consistently(standby.mgr.Elected(), "2s").ShouldNot(BeClosed())

		By("creating the DatabaseRole: the leader dies in the middle of reconciling it")
		Expect(k8sClient.Create(ctx, f.role)).To(Succeed())
		leader.wait()
		Expect(dying.died.Load()).To(BeTrue())
		expectHalfProvisioned(f)

		By("the standby takes the lease once it expires and finishes the work")
		Eventually(standby.mgr.Elected()).Should(BeClosed())
		Eventually(holder).ShouldNot(Equal(firstHolder))
		expectSynced(f.role)
		expectLogin(Default, f.credentials())
	})

	It("backs off while PostgreSQL is unreachable and recovers when it returns", func() {
		proxy, err := pgtest.NewProxy(pg.Host + ":" + itoa(pg.Port))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(proxy.Close)

		mgr := startManager(managerConfig{})
		defer mgr.stop()

		f := newServerFixture(proxy.Port())
		DeferCleanup(f.cleanup)
		f.db = f.newDatabase()
		Expect(k8sClient.Create(ctx, f.db)).To(Succeed())
		f.role = f.newRole()
		Expect(k8sClient.Create(ctx, f.role)).To(Succeed())
		expectSynced(f.db)
		expectSynced(f.role)
		secret := f.credentials()

		By("cutting the connection to PostgreSQL")
		proxy.Cut()
		for _, obj := range []client.Object{f.db, f.role} {
			expectNotSynced(obj, pgtenantv1alpha1.ReasonServerUnreachable)
			Expect(refreshedCondition(Default, obj, pgtenantv1alpha1.ConditionReady).Status).
				To(Equal(metav1.ConditionUnknown), "the operator cannot tell any more")
		}
		Eventually(func(g Gomega) {
			ready := refreshedCondition(g, f.server, pgtenantv1alpha1.ConditionReady)
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Reason).To(Equal(pgtenantv1alpha1.ReasonServerUnreachable))
		}).Should(Succeed())

		By("retrying with exponential backoff instead of hammering the server")
		failures := func() float64 {
			return testutil.ToFloat64(metrics.ConnectFailures.WithLabelValues(databaseController))
		}
		// The delays double from 200ms: 0.2, 0.4, 0.8, 1.6, then 2s for ever.
		// After 4s the cap is reached, and a 6s window holds 3 retries, 4 at
		// most with jitter at its edges. A fixed retry at the 1s resync
		// interval would give 6, and no backoff at all thousands.
		time.Sleep(4 * time.Second)
		before := failures()
		time.Sleep(6 * time.Second)
		attempts := failures() - before
		Expect(attempts).To(BeNumerically(">=", 2))
		Expect(attempts).To(BeNumerically("<=", 4))

		By("leaving the Secret alone while it cannot check anything")
		Expect(f.credentials().ResourceVersion).To(Equal(secret.ResourceVersion))

		By("restoring the connection")
		proxy.Restore()
		expectSynced(f.db)
		expectSynced(f.role)
		expectLogin(Default, f.credentials())
	})

	It("releases a DatabaseRole refused for a name conflict while PostgreSQL is unreachable", func() {
		proxy, err := pgtest.NewProxy(pg.Host + ":" + itoa(pg.Port))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(proxy.Close)

		mgr := startManager(managerConfig{})
		defer mgr.stop()

		f := newServerFixture(proxy.Port())
		DeferCleanup(f.cleanup)
		f.db = f.newDatabase()
		Expect(k8sClient.Create(ctx, f.db)).To(Succeed())
		f.role = f.newRole()
		Expect(k8sClient.Create(ctx, f.role)).To(Succeed())
		expectSynced(f.role)

		proxy.Cut()
		expectNotSynced(f.role, pgtenantv1alpha1.ReasonServerUnreachable)

		time.Sleep(1100 * time.Millisecond) // creation timestamps have a one-second resolution
		clash := f.newRole()
		clash.Name, clash.Spec.RoleName = "clash", f.loginA()
		clash.Spec.DeletionPolicy = pgtenantv1alpha1.DeletionPolicyDrop
		Expect(k8sClient.Create(ctx, clash)).To(Succeed())
		expectNotSynced(clash, pgtenantv1alpha1.ReasonRoleNameConflict)

		By("deleting it with Drop: it never owned the roles, so it does not wait for the server")
		Expect(k8sClient.Delete(ctx, clash)).To(Succeed())
		expectGone(clash)

		proxy.Restore()
		expectSynced(f.role)
		Expect(roleExists(Default, f.loginA())).To(BeTrue())
		expectLogin(Default, f.credentials())
	})
})
