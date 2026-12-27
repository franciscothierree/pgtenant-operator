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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	pgtenantv1alpha1 "github.com/franciscothierree/pgtenant-operator/api/v1alpha1"
	"github.com/franciscothierree/pgtenant-operator/internal/metrics"
	"github.com/franciscothierree/pgtenant-operator/test/pgtest"
)

// The suite runs the real controllers against two real backends: a Kubernetes
// API server started by envtest, and a PostgreSQL server in a container.

var (
	ctx       context.Context
	cancel    context.CancelFunc
	testEnv   *envtest.Environment
	cfg       *rest.Config
	k8sClient client.Client
	pg        *pgtest.Server

	// clock is the time source of every reconciler in the suite. Tests move
	// it forward to reach a rotation date or the end of a grace period.
	clock = &offsetClock{}
	// logs receives everything the operator logs during the suite.
	logs = &syncBuffer{}
	// defaultManager runs the three controllers for the ordinary tests.
	defaultManager *testManager
)

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	SetDefaultEventuallyTimeout(30 * time.Second)
	SetDefaultEventuallyPollingInterval(200 * time.Millisecond)
	logf.SetLogger(zap.New(zap.WriteTo(io.MultiWriter(GinkgoWriter, logs)), zap.UseDevMode(true)))

	ctx, cancel = context.WithCancel(context.Background())
	Expect(pgtenantv1alpha1.AddToScheme(scheme.Scheme)).To(Succeed())

	By("starting PostgreSQL in a container")
	var err error
	pg, err = pgtest.Start(ctx)
	Expect(err).NotTo(HaveOccurred())

	By("starting the envtest API server")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	if dir := firstEnvTestBinaryDir(); dir != "" {
		testEnv.BinaryAssetsDirectory = dir
	}
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())

	defaultManager = startManager(managerConfig{})
})

var _ = AfterSuite(func() {
	cancel()
	if defaultManager != nil {
		defaultManager.wait()
	}
	if testEnv != nil {
		Expect(testEnv.Stop()).To(Succeed())
	}
	if pg != nil {
		pg.Stop()
	}
})

// firstEnvTestBinaryDir lets the suite run from an IDE, without the
// KUBEBUILDER_ASSETS variable that `make test` sets.
func firstEnvTestBinaryDir() string {
	basePath := filepath.Join("..", "..", "bin", "k8s")
	entries, err := os.ReadDir(basePath)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return filepath.Join(basePath, entry.Name())
		}
	}
	return ""
}

// --- managers ---------------------------------------------------------------

func testOptions() Options {
	return Options{
		ResyncInterval: time.Second,
		RetryInterval:  500 * time.Millisecond,
		BackoffBase:    200 * time.Millisecond,
		BackoffMax:     2 * time.Second,
		// Shorter than the 5s connect timeout of the driver, so that the
		// test of a hanging server always ends on this deadline.
		PassTimeout: 3 * time.Second,
		Now:         clock.Now,
	}
}

type managerConfig struct {
	// leaderElectionID enables leader election on that lease when set.
	leaderElectionID string
	// wrapRoleClient, when set, replaces the Kubernetes client of the
	// DatabaseRole reconciler. kill stops the manager abruptly.
	wrapRoleClient func(inner client.Client, kill context.CancelFunc) client.Client
}

type testManager struct {
	mgr  ctrl.Manager
	kill context.CancelFunc
	done chan struct{}
}

func startManager(c managerConfig) *testManager {
	GinkgoHelper()
	opts := ctrl.Options{
		Scheme:                 scheme.Scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		// Several managers live in this process, one after the other.
		Controller: config.Controller{SkipNameValidation: new(true)},
	}
	if c.leaderElectionID != "" {
		opts.LeaderElection = true
		opts.LeaderElectionID = c.leaderElectionID
		opts.LeaderElectionNamespace = metav1.NamespaceDefault
		opts.LeaseDuration = new(4 * time.Second)
		opts.RenewDeadline = new(3 * time.Second)
		opts.RetryPeriod = new(time.Second)
	}
	mgr, err := ctrl.NewManager(cfg, opts)
	Expect(err).NotTo(HaveOccurred())

	mgrCtx, kill := context.WithCancel(ctx)
	Expect(NewPostgresServerReconciler(mgr, testOptions()).SetupWithManager(mgr)).To(Succeed())
	Expect(NewDatabaseReconciler(mgr, testOptions()).SetupWithManager(mgr)).To(Succeed())
	roles := NewDatabaseRoleReconciler(mgr, testOptions())
	if c.wrapRoleClient != nil {
		roles.Client = c.wrapRoleClient(roles.Client, kill)
	}
	Expect(roles.SetupWithManager(mgr)).To(Succeed())

	m := &testManager{mgr: mgr, kill: kill, done: make(chan struct{})}
	go func() {
		defer close(m.done)
		if err := mgr.Start(mgrCtx); err != nil {
			logf.Log.Error(err, "Test manager stopped with an error")
		}
	}()
	return m
}

// stop kills the manager and waits until it is gone.
func (m *testManager) stop() {
	m.kill()
	m.wait()
}

func (m *testManager) wait() {
	GinkgoHelper()
	Eventually(m.done).Should(BeClosed())
}

// --- fixtures ---------------------------------------------------------------

// fixture is a namespace with a PostgresServer, a Database and a DatabaseRole.
type fixture struct {
	namespace string
	server    *pgtenantv1alpha1.PostgresServer
	db        *pgtenantv1alpha1.Database
	role      *pgtenantv1alpha1.DatabaseRole
}

func uniqueName(prefix string) string {
	suffix := make([]byte, 4)
	_, err := rand.Read(suffix)
	Expect(err).NotTo(HaveOccurred())
	return prefix + hex.EncodeToString(suffix)
}

// newServerFixture creates a namespace, the admin Secret and a PostgresServer
// reaching PostgreSQL on the given port.
func newServerFixture(port int32) *fixture {
	GinkgoHelper()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-"}}
	Expect(k8sClient.Create(ctx, namespace)).To(Succeed())

	admin := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: "pg-admin"},
		StringData: map[string]string{"username": pg.User, "password": pg.Password},
	}
	Expect(k8sClient.Create(ctx, admin)).To(Succeed())

	server := &pgtenantv1alpha1.PostgresServer{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: "pg"},
		Spec: pgtenantv1alpha1.PostgresServerSpec{
			Host:           pg.Host,
			Port:           port,
			SSLMode:        "disable",
			AdminSecretRef: pgtenantv1alpha1.SecretCredentialsReference{Name: admin.Name},
		},
	}
	Expect(k8sClient.Create(ctx, server)).To(Succeed())
	return &fixture{namespace: namespace.Name, server: server}
}

// newDatabase builds (without creating) a Database with a unique name.
func (f *fixture) newDatabase() *pgtenantv1alpha1.Database {
	return &pgtenantv1alpha1.Database{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: "db"},
		Spec: pgtenantv1alpha1.DatabaseSpec{
			ServerRef: pgtenantv1alpha1.LocalReference{Name: f.server.Name},
			Name:      uniqueName("db_"),
		},
	}
}

// newRole builds (without creating) a DatabaseRole with a unique role name
// that may use and create objects in the public schema.
func (f *fixture) newRole() *pgtenantv1alpha1.DatabaseRole {
	return &pgtenantv1alpha1.DatabaseRole{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: "app"},
		Spec: pgtenantv1alpha1.DatabaseRoleSpec{
			ServerRef:   pgtenantv1alpha1.LocalReference{Name: f.server.Name},
			DatabaseRef: pgtenantv1alpha1.LocalReference{Name: "db"},
			RoleName:    uniqueName("app_"),
			Grants: pgtenantv1alpha1.Grants{
				Schemas: []pgtenantv1alpha1.SchemaGrant{{
					Name:       "public",
					Privileges: []pgtenantv1alpha1.SchemaPrivilege{"USAGE", "CREATE"},
				}},
			},
		},
	}
}

// newFixture creates a server, a Database and a DatabaseRole and waits until
// both are synced.
func newFixture() *fixture {
	GinkgoHelper()
	f := newServerFixture(pg.Port)
	f.db = f.newDatabase()
	Expect(k8sClient.Create(ctx, f.db)).To(Succeed())
	f.role = f.newRole()
	Expect(k8sClient.Create(ctx, f.role)).To(Succeed())
	expectSynced(f.db)
	expectSynced(f.role)
	return f
}

// cleanup deletes the fixture's objects so later tests are not slowed down by
// their periodic resync. PostgreSQL objects are left to the container.
func (f *fixture) cleanup() {
	if f.role != nil {
		_ = k8sClient.Delete(ctx, f.role)
	}
	if f.db != nil {
		_ = k8sClient.Delete(ctx, f.db)
	}
	_ = k8sClient.Delete(ctx, f.server)
}

func (f *fixture) loginA() string { a, _ := loginRoles(f.role.Spec.RoleName); return a }
func (f *fixture) loginB() string { _, b := loginRoles(f.role.Spec.RoleName); return b }

// credentials returns the current content of the role's Secret.
func (f *fixture) credentials() *corev1.Secret {
	GinkgoHelper()
	secret := &corev1.Secret{}
	Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: f.namespace, Name: f.role.CredentialsSecretName()}, secret)).
		To(Succeed())
	return secret
}

// tenantConn logs in with the given credentials Secret.
func tenantConn(secret *corev1.Secret) (*pgx.Conn, error) {
	return pgx.Connect(ctx, string(secret.Data[SecretKeyURI])+"&connect_timeout=5")
}

// expectLogin asserts that the credentials in the Secret authenticate.
func expectLogin(g Gomega, secret *corev1.Secret) {
	conn, err := tenantConn(secret)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(conn.Close(ctx)).To(Succeed())
}

// --- assertions -------------------------------------------------------------

func conditionsOf(obj client.Object) []metav1.Condition {
	switch o := obj.(type) {
	case *pgtenantv1alpha1.PostgresServer:
		return o.Status.Conditions
	case *pgtenantv1alpha1.Database:
		return o.Status.Conditions
	case *pgtenantv1alpha1.DatabaseRole:
		return o.Status.Conditions
	}
	panic(fmt.Sprintf("unexpected type %T", obj))
}

// refreshedCondition re-reads obj and returns the condition, or an empty one.
func refreshedCondition(g Gomega, obj client.Object, conditionType string) metav1.Condition {
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
	if condition := meta.FindStatusCondition(conditionsOf(obj), conditionType); condition != nil {
		return *condition
	}
	return metav1.Condition{}
}

// expectSynced waits until obj reports Synced and Ready for its current
// generation.
func expectSynced(obj client.Object) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		synced := refreshedCondition(g, obj, pgtenantv1alpha1.ConditionSynced)
		g.Expect(synced.Status).To(Equal(metav1.ConditionTrue), synced.Message)
		g.Expect(synced.ObservedGeneration).To(Equal(obj.GetGeneration()))
		g.Expect(meta.IsStatusConditionTrue(conditionsOf(obj), pgtenantv1alpha1.ConditionReady)).To(BeTrue())
	}).Should(Succeed())
}

// expectNotSynced waits until the Synced condition is False with reason.
func expectNotSynced(obj client.Object, reason string) metav1.Condition {
	GinkgoHelper()
	var synced metav1.Condition
	Eventually(func(g Gomega) {
		synced = refreshedCondition(g, obj, pgtenantv1alpha1.ConditionSynced)
		g.Expect(synced.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(synced.Reason).To(Equal(reason))
	}).Should(Succeed())
	return synced
}

func expectGone(obj client.Object) {
	GinkgoHelper()
	Eventually(func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj))
	}).Should(BeTrue())
}

func driftRepairs(kind, driftType string) float64 {
	return testutil.ToFloat64(metrics.DriftRepairs.WithLabelValues(kind, driftType))
}

// --- SQL helpers ------------------------------------------------------------

// execSQL runs a statement as the PostgreSQL admin.
func execSQL(database, statement string) {
	GinkgoHelper()
	conn, err := pg.Connect(ctx, database)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = conn.Close(ctx) }()
	_, err = conn.Exec(ctx, statement)
	Expect(err).NotTo(HaveOccurred(), statement)
}

// queryBool runs a query returning one boolean as the PostgreSQL admin.
func queryBool(g Gomega, database, query string, args ...any) bool {
	conn, err := pg.Connect(ctx, database)
	g.Expect(err).NotTo(HaveOccurred())
	defer func() { _ = conn.Close(ctx) }()
	var result bool
	g.Expect(conn.QueryRow(ctx, query, args...).Scan(&result)).To(Succeed())
	return result
}

func databaseExists(g Gomega, name string) bool {
	return queryBool(g, "postgres", "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name)
}

func roleExists(g Gomega, name string) bool {
	return queryBool(g, "postgres", "SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)", name)
}

// --- test doubles -----------------------------------------------------------

// offsetClock is the wall clock plus an offset that tests can increase.
type offsetClock struct{ offset atomic.Int64 }

func (c *offsetClock) Now() time.Time          { return time.Now().Add(time.Duration(c.offset.Load())) }
func (c *offsetClock) Advance(d time.Duration) { c.offset.Add(int64(d)) }

// syncBuffer is a bytes.Buffer safe for concurrent use.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func itoa(port int32) string { return strconv.Itoa(int(port)) }
