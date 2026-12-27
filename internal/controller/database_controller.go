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

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	pgtenantv1alpha1 "github.com/franciscothierree/pgtenant-operator/api/v1alpha1"
	"github.com/franciscothierree/pgtenant-operator/internal/postgres"
)

const (
	databaseController = "database"
	databaseKind       = "Database"

	driftDatabaseMissing = "database_missing"
	driftPublicConnect   = "public_connect"
)

// DatabaseReconciler keeps a PostgreSQL database in line with a Database
// object: it exists, and PUBLIC cannot connect to it.
type DatabaseReconciler struct {
	base
}

// NewDatabaseReconciler builds the reconciler from the manager.
func NewDatabaseReconciler(mgr ctrl.Manager, opts Options) *DatabaseReconciler {
	return &DatabaseReconciler{base: newBase(mgr, databaseController, opts)}
}

// +kubebuilder:rbac:groups=pgtenant.dev,resources=databases,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=pgtenant.dev,resources=databases/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=pgtenant.dev,resources=databases/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete

// Reconcile moves PostgreSQL towards the Database spec, or applies the
// deletion policy when the object is being deleted.
func (r *DatabaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	db := &pgtenantv1alpha1.Database{}
	conditions := func() []metav1.Condition { return db.Status.Conditions }
	if err := r.getFresh(ctx, req.NamespacedName, db, conditions); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !db.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(db, pgtenantv1alpha1.Finalizer) {
			return ctrl.Result{}, nil
		}
		if err := r.finalize(ctx, db); err != nil {
			return r.updateStatus(ctx, db, ctrl.Result{}, err)
		}
		return ctrl.Result{}, r.removeFinalizer(ctx, db)
	}

	if !controllerutil.ContainsFinalizer(db, pgtenantv1alpha1.Finalizer) {
		// The finalizer is persisted before anything is created in
		// PostgreSQL, so a database never exists without it.
		patch := client.MergeFrom(db.DeepCopy())
		controllerutil.AddFinalizer(db, pgtenantv1alpha1.Finalizer)
		if err := r.Patch(ctx, db, patch); err != nil {
			return ctrl.Result{}, err
		}
	}

	err := r.sync(ctx, db)
	return r.updateStatus(ctx, db, ctrl.Result{RequeueAfter: r.ResyncInterval}, err)
}

// sync reads the state of the database and applies what is missing.
func (r *DatabaseReconciler) sync(ctx context.Context, db *pgtenantv1alpha1.Database) error {
	conn, err := r.adminConn(ctx, db)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)

	state, err := conn.DatabaseState(ctx, db.Spec.Name)
	if err != nil {
		return err
	}

	var changes []string
	if !state.Exists {
		if err := conn.CreateDatabase(ctx, db.Spec.Name); err != nil {
			return err
		}
		changes = append(changes, driftDatabaseMissing)
	}
	if !state.Exists || state.PublicConnect {
		// A new database lets every role connect. Tenants are isolated by
		// removing that default; DatabaseRole grants CONNECT explicitly.
		if err := conn.RevokePublicConnect(ctx, db.Spec.Name); err != nil {
			return err
		}
		if state.Exists {
			changes = append(changes, driftPublicConnect)
		}
	}

	if wasSynced(db.Status.Conditions, db.Generation) {
		r.recordDrift(ctx, db, databaseKind, changes)
	}
	return nil
}

// finalize applies the deletion policy. It returns nil once the finalizer can
// be removed.
func (r *DatabaseReconciler) finalize(ctx context.Context, db *pgtenantv1alpha1.Database) error {
	if db.Spec.DeletionPolicy != pgtenantv1alpha1.DeletionPolicyDrop {
		logf.FromContext(ctx).Info("Retaining database", "database", db.Spec.Name)
		return nil
	}

	conn, err := r.adminConn(ctx, db)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)

	state, err := conn.DatabaseState(ctx, db.Spec.Name)
	if err != nil {
		return err
	}
	if !state.Exists {
		return nil
	}
	if state.ActiveConnections == 0 {
		// A session may still slip in between the check and the DROP:
		// PostgreSQL then refuses, and we report it the same way.
		err = conn.DropDatabase(ctx, db.Spec.Name)
		if err == nil {
			r.Recorder.Eventf(db, nil, corev1.EventTypeNormal, "Dropped", "Delete",
				"dropped database %q", db.Spec.Name)
			return nil
		}
		if !errors.Is(err, postgres.ErrDatabaseInUse) {
			return err
		}
		state.ActiveConnections = 1
	}
	return blocked(pgtenantv1alpha1.ReasonActiveConnections,
		"database %q is not dropped: it has at least %d active connection(s); it is dropped once they are closed",
		db.Spec.Name, state.ActiveConnections)
}

func (r *DatabaseReconciler) adminConn(ctx context.Context, db *pgtenantv1alpha1.Database) (*postgres.Conn, error) {
	server, cfg, err := r.resolveServer(ctx, db.Namespace, db.Spec.ServerRef.Name)
	if err != nil {
		return nil, err
	}
	return connect(ctx, databaseController, cfg, server.Spec.MaintenanceDatabase)
}

func (r *DatabaseReconciler) updateStatus(
	ctx context.Context, db *pgtenantv1alpha1.Database, result ctrl.Result, err error,
) (ctrl.Result, error) {
	original := db.DeepCopy()
	result, err = r.outcome(db, &db.Status.Conditions, result, err)
	db.Status.ObservedGeneration = db.Generation
	if !apiequality.Semantic.DeepEqual(original.Status, db.Status) {
		if patchErr := r.Status().Patch(ctx, db, client.MergeFrom(original)); patchErr != nil {
			return ctrl.Result{}, client.IgnoreNotFound(patchErr)
		}
	}
	return result, err
}

func (r *DatabaseReconciler) removeFinalizer(ctx context.Context, db *pgtenantv1alpha1.Database) error {
	patch := client.MergeFrom(db.DeepCopy())
	controllerutil.RemoveFinalizer(db, pgtenantv1alpha1.Finalizer)
	return client.IgnoreNotFound(r.Patch(ctx, db, patch))
}

// SetupWithManager registers the controller.
func (r *DatabaseReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&pgtenantv1alpha1.Database{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named(databaseController).
		WithOptions(r.controllerOptions()).
		Complete(r)
}
