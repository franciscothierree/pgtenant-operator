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

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	pgtenantv1alpha1 "github.com/franciscothierree/pgtenant-operator/api/v1alpha1"
)

const postgresServerController = "postgresserver"

// PostgresServerReconciler checks that a PostgresServer can be reached with
// its admin credentials and reports it in the Ready condition. It changes
// nothing on the server.
type PostgresServerReconciler struct {
	base
}

// NewPostgresServerReconciler builds the reconciler from the manager.
func NewPostgresServerReconciler(mgr ctrl.Manager, opts Options) *PostgresServerReconciler {
	return &PostgresServerReconciler{base: newBase(mgr, postgresServerController, opts)}
}

// +kubebuilder:rbac:groups=pgtenant.dev,resources=postgresservers,verbs=get;list;watch
// +kubebuilder:rbac:groups=pgtenant.dev,resources=postgresservers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile probes the server and updates the status.
func (r *PostgresServerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	server := &pgtenantv1alpha1.PostgresServer{}
	if err := r.Get(ctx, req.NamespacedName, server); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	original := server.DeepCopy()

	var version string
	err := r.withDeadline(ctx, func(ctx context.Context) (err error) {
		version, err = r.probe(ctx, server)
		return err
	})

	ready := metav1.Condition{
		Type:               pgtenantv1alpha1.ConditionReady,
		ObservedGeneration: server.Generation,
		Status:             metav1.ConditionTrue,
		Reason:             pgtenantv1alpha1.ReasonAvailable,
		Message:            "connected with the admin credentials",
	}
	result := ctrl.Result{RequeueAfter: r.ResyncInterval}

	var (
		blockedErr     *blockedError
		unreachableErr *unreachableError
	)
	switch {
	case err == nil:
		server.Status.Version = version
	case errors.As(err, &blockedErr):
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, blockedErr.reason, blockedErr.message
		result, err = ctrl.Result{RequeueAfter: r.RetryInterval}, nil
	case errors.As(err, &unreachableErr):
		ready.Status, ready.Reason = metav1.ConditionFalse, pgtenantv1alpha1.ReasonServerUnreachable
		ready.Message = err.Error()
		result = ctrl.Result{} // the returned error drives the backoff
	default:
		ready.Status, ready.Reason = metav1.ConditionFalse, pgtenantv1alpha1.ReasonReconcileError
		ready.Message = err.Error()
		result = ctrl.Result{}
	}
	meta.SetStatusCondition(&server.Status.Conditions, ready)
	server.Status.ObservedGeneration = server.Generation

	if !apiequality.Semantic.DeepEqual(original.Status, server.Status) {
		if patchErr := r.Status().Patch(ctx, server, client.MergeFrom(original)); patchErr != nil {
			return ctrl.Result{}, client.IgnoreNotFound(patchErr)
		}
	}
	return result, err
}

func (r *PostgresServerReconciler) probe(ctx context.Context, server *pgtenantv1alpha1.PostgresServer) (string, error) {
	cfg, err := r.serverConfig(ctx, server)
	if err != nil {
		return "", err
	}
	conn, err := connect(ctx, postgresServerController, cfg, server.Spec.MaintenanceDatabase)
	if err != nil {
		return "", err
	}
	defer conn.Close(ctx)
	return conn.ServerVersion(ctx)
}

// SetupWithManager registers the controller.
func (r *PostgresServerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&pgtenantv1alpha1.PostgresServer{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named(postgresServerController).
		WithOptions(r.controllerOptions()).
		Complete(r)
}
