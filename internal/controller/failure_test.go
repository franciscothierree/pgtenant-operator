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
// reconciliation: the roles exist in PostgreSQL, the password has been set,
// and the Secret that should carry it is about to be written. The write
// never reaches the API server.
type dyingClient struct {
	client.Client
	kill context.CancelFunc
	died atomic.Bool
}

func (c *dyingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, isSecret := obj.(*corev1.Secret); isSecret {
		c.died.Store(true)
		c.kill()
		return errors.New("process killed before the Secret was written")
	}
	return c.Client.Create(ctx, obj, opts...)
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
		expectLogin(Default, f.credentials())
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
		const window = 5 * time.Second
		before := failures()
		time.Sleep(window)
		attempts := failures() - before
		// With a 200ms base doubling up to a 2s cap, at most 6 retries fit in
		// any 5s window (0, 0.2, 0.6, 1.4, 3.0, 5.0) and at least 2 once the
		// cap is reached. Without backoff there would be thousands.
		Expect(attempts).To(BeNumerically(">=", 2))
		Expect(attempts).To(BeNumerically("<=", 6))

		By("leaving the Secret alone while it cannot check anything")
		Expect(f.credentials().ResourceVersion).To(Equal(secret.ResourceVersion))

		By("restoring the connection")
		proxy.Restore()
		expectSynced(f.db)
		expectSynced(f.role)
		expectLogin(Default, f.credentials())
	})
})
