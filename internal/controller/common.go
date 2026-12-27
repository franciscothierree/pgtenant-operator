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
// Package controller holds the three reconcilers. They share one shape: read
// the custom resource, read the real state from PostgreSQL, apply only what
// differs, then report the outcome in status conditions.
package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	pgtenantv1alpha1 "github.com/franciscothierree/pgtenant-operator/api/v1alpha1"
	"github.com/franciscothierree/pgtenant-operator/internal/metrics"
	"github.com/franciscothierree/pgtenant-operator/internal/postgres"
)

// Options tunes the timing of the reconcilers.
type Options struct {
	// ResyncInterval is how often a healthy resource is checked again against
	// PostgreSQL. This is what bounds the time a manual change goes unnoticed.
	ResyncInterval time.Duration
	// RetryInterval is how soon a resource waiting on something else (a
	// dependency, an open connection) is looked at again.
	RetryInterval time.Duration
	// BackoffBase and BackoffMax bound the exponential backoff applied to a
	// resource whose reconciliation fails, typically because PostgreSQL is
	// unreachable.
	BackoffBase time.Duration
	BackoffMax  time.Duration
	// PassTimeout bounds the work of one pass: the PostgreSQL statements and
	// the Kubernetes API calls made between them, not the status update that
	// follows. Each controller has one worker: without it, a statement that
	// never returns (a lock held by someone else, a server that accepts
	// connections and then stalls) would stop every other resource of the
	// same kind.
	PassTimeout time.Duration
	// Now returns the current time. Tests replace it to move the clock.
	Now func() time.Time
}

// DefaultOptions returns the timing used in production.
func DefaultOptions() Options {
	return Options{
		ResyncInterval: time.Minute,
		RetryInterval:  10 * time.Second,
		BackoffBase:    time.Second,
		BackoffMax:     5 * time.Minute,
		PassTimeout:    30 * time.Second,
		Now:            time.Now,
	}
}

// base carries what every reconciler needs.
type base struct {
	client.Client
	// APIReader reads from the API server, bypassing the informer cache.
	APIReader client.Reader
	Recorder  events.EventRecorder
	Options
}

func newBase(mgr ctrl.Manager, name string, opts Options) base {
	return base{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorder("pgtenant-" + name),
		Options:   opts,
	}
}

// controllerOptions gives each resource its own exponential backoff, so a
// server that is down is retried less and less often instead of being
// hammered, and one broken resource does not slow down the others.
func (b *base) controllerOptions() controller.Options {
	return controller.Options{
		RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](
			b.BackoffBase, b.BackoffMax),
	}
}

// blockedError is an expected situation that prevents progress and resolves
// by itself or by a user action: a missing dependency, an open connection.
// It becomes a condition and a delayed retry, not a reconcile error.
type blockedError struct {
	reason  string
	message string
}

func (e *blockedError) Error() string { return e.message }

func blocked(reason, format string, args ...any) error {
	return &blockedError{reason: reason, message: fmt.Sprintf(format, args...)}
}

// unreachableError marks a failure to reach the PostgreSQL server.
type unreachableError struct{ err error }

func (e *unreachableError) Error() string { return e.err.Error() }
func (e *unreachableError) Unwrap() error { return e.err }

// resolveServer loads the PostgresServer and the admin credentials it points
// at.
func (b *base) resolveServer(
	ctx context.Context, namespace, name string,
) (*pgtenantv1alpha1.PostgresServer, postgres.Config, error) {
	server := &pgtenantv1alpha1.PostgresServer{}
	if err := b.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, server); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, postgres.Config{}, blocked(pgtenantv1alpha1.ReasonServerNotFound,
				"PostgresServer %q not found", name)
		}
		return nil, postgres.Config{}, err
	}
	cfg, err := b.serverConfig(ctx, server)
	return server, cfg, err
}

func (b *base) serverConfig(ctx context.Context, server *pgtenantv1alpha1.PostgresServer) (postgres.Config, error) {
	ref := server.Spec.AdminSecretRef
	secret := &corev1.Secret{}
	if err := b.Get(ctx, types.NamespacedName{Namespace: server.Namespace, Name: ref.Name}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return postgres.Config{}, blocked(pgtenantv1alpha1.ReasonAdminSecretError,
				"admin Secret %q not found", ref.Name)
		}
		return postgres.Config{}, err
	}
	username, password := secret.Data[ref.UsernameKey], secret.Data[ref.PasswordKey]
	if len(username) == 0 || len(password) == 0 {
		return postgres.Config{}, blocked(pgtenantv1alpha1.ReasonAdminSecretError,
			"admin Secret %q must have non-empty keys %q and %q", ref.Name, ref.UsernameKey, ref.PasswordKey)
	}
	return postgres.Config{
		Host:     server.Spec.Host,
		Port:     server.Spec.Port,
		User:     string(username),
		Password: string(password),
		SSLMode:  server.Spec.SSLMode,
	}, nil
}

// connect opens a connection and classifies a transport failure so that it
// surfaces as the ServerUnreachable condition.
func connect(ctx context.Context, controllerName string, cfg postgres.Config, database string) (*postgres.Conn, error) {
	conn, err := postgres.Connect(ctx, cfg, database)
	if err == nil {
		return conn, nil
	}
	if postgres.IsWrongPassword(err) || postgres.IsLoginRejected(err) {
		// A fixed Secret is picked up at the next retry, without waiting for
		// the end of a backoff.
		return nil, blocked(pgtenantv1alpha1.ReasonAdminSecretError,
			"the server refused the admin credentials of user %q", cfg.User)
	}
	if postgres.IsTLSFailure(err) {
		// The server answers; the sslMode or the certificate is wrong.
		return nil, blocked(pgtenantv1alpha1.ReasonTLSError,
			"TLS negotiation with %s:%d failed (sslMode %q): %v", cfg.Host, cfg.Port, cfg.SSLMode, err)
	}
	if postgres.IsUnreachable(err) {
		return nil, unreachable(controllerName, err)
	}
	return nil, fmt.Errorf("connecting to database %q: %w", database, err)
}

// withDeadline runs the work of one pass under PassTimeout. Work cut short by
// the deadline is retried with backoff under the reason ServerUnreachable,
// the usual cause being a statement PostgreSQL does not answer. The deadline
// also covers the Kubernetes API calls of the pass, so the message names the
// pass and not the server. Such a pass is not counted in the connect failures
// metric unless it was cut while opening a connection. The caller keeps its
// own context for the status update that follows.
func (b *base) withDeadline(ctx context.Context, work func(context.Context) error) error {
	workCtx, cancel := context.WithTimeout(ctx, b.PassTimeout)
	defer cancel()
	err := work(workCtx)
	if err != nil && errors.Is(workCtx.Err(), context.DeadlineExceeded) {
		return &unreachableError{err: fmt.Errorf("the pass did not finish within %s: %w", b.PassTimeout, err)}
	}
	return err
}

// unreachable counts a failed connection attempt and wraps it.
func unreachable(controllerName string, err error) error {
	metrics.ConnectFailures.WithLabelValues(controllerName).Inc()
	return &unreachableError{err: err}
}

// outcome translates the result of a reconciliation into the Ready and Synced
// conditions, emits an event when the Synced reason changes, and decides how
// the request is retried.
func (b *base) outcome(
	obj client.Object, conditions *[]metav1.Condition, result ctrl.Result, err error,
) (ctrl.Result, error) {
	ready := metav1.Condition{Type: pgtenantv1alpha1.ConditionReady, ObservedGeneration: obj.GetGeneration()}
	synced := metav1.Condition{Type: pgtenantv1alpha1.ConditionSynced, ObservedGeneration: obj.GetGeneration()}

	var (
		blockedErr     *blockedError
		unreachableErr *unreachableError
	)
	switch {
	case err == nil:
		ready.Status, ready.Reason, ready.Message = metav1.ConditionTrue, pgtenantv1alpha1.ReasonAvailable, "ready for use"
		synced.Status, synced.Reason = metav1.ConditionTrue, pgtenantv1alpha1.ReasonInSync
		synced.Message = "PostgreSQL state matches the spec"
	case errors.As(err, &blockedErr):
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, blockedErr.reason, blockedErr.message
		synced.Status, synced.Reason, synced.Message = metav1.ConditionFalse, blockedErr.reason, blockedErr.message
		result, err = ctrl.Result{RequeueAfter: b.RetryInterval}, nil
	case errors.As(err, &unreachableErr):
		ready.Status, ready.Reason = metav1.ConditionUnknown, pgtenantv1alpha1.ReasonServerUnreachable
		synced.Status, synced.Reason = metav1.ConditionFalse, pgtenantv1alpha1.ReasonServerUnreachable
		ready.Message, synced.Message = err.Error(), err.Error()
		result = ctrl.Result{} // the returned error drives the backoff
	default:
		ready.Status, ready.Reason = metav1.ConditionUnknown, pgtenantv1alpha1.ReasonReconcileError
		synced.Status, synced.Reason = metav1.ConditionFalse, pgtenantv1alpha1.ReasonReconcileError
		ready.Message, synced.Message = err.Error(), err.Error()
		result = ctrl.Result{}
	}

	previous := meta.FindStatusCondition(*conditions, pgtenantv1alpha1.ConditionSynced)
	if previous == nil || previous.Reason != synced.Reason {
		eventType := corev1.EventTypeNormal
		if synced.Status != metav1.ConditionTrue {
			eventType = corev1.EventTypeWarning
		}
		b.Recorder.Eventf(obj, nil, eventType, synced.Reason, "Reconcile", "%s", synced.Message)
	}
	meta.SetStatusCondition(conditions, ready)
	meta.SetStatusCondition(conditions, synced)
	return result, err
}

// older reports whether a was created before b, with the UID as a stable
// tie-break. Of two objects that claim the same PostgreSQL name, the older
// one keeps it.
func older(a, b client.Object) bool {
	ta, tb := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	if !ta.Equal(&tb) {
		return ta.Before(&tb)
	}
	return a.GetUID() < b.GetUID()
}

// getFresh loads obj from the cache and, when applied() says that copy has
// not seen its current generation applied, reads it again from the API
// server. Right after the operator writes a status the cache may still hold
// the previous copy; trusting it would make a repair pass look like initial
// provisioning and the drift would go uncounted.
func (b *base) getFresh(ctx context.Context, key types.NamespacedName, obj client.Object, applied func() bool) error {
	if err := b.Get(ctx, key, obj); err != nil {
		return err
	}
	if applied() {
		return nil
	}
	return b.APIReader.Get(ctx, key, obj)
}

// recordDrift counts and announces repaired drift.
func (b *base) recordDrift(ctx context.Context, obj client.Object, kind string, driftTypes []string) {
	if len(driftTypes) == 0 {
		return
	}
	for _, driftType := range driftTypes {
		metrics.DriftRepairs.WithLabelValues(kind, driftType).Inc()
	}
	repaired := strings.Join(driftTypes, ", ")
	logf.FromContext(ctx).Info("Repaired drift", "types", repaired)
	b.Recorder.Eventf(obj, nil, corev1.EventTypeWarning, "DriftRepaired", "Repair",
		"PostgreSQL was changed outside the operator; repaired: %s", repaired)
}
