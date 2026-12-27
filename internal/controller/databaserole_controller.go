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
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	pgtenantv1alpha1 "github.com/franciscothierree/pgtenant-operator/api/v1alpha1"
	"github.com/franciscothierree/pgtenant-operator/internal/metrics"
	"github.com/franciscothierree/pgtenant-operator/internal/postgres"
)

const (
	databaseRoleController = "databaserole"
	databaseRoleKind       = "DatabaseRole"

	driftRole               = "role"
	driftDatabasePrivileges = "database_privileges"
	driftSchemaPrivileges   = "schema_privileges"
	driftLoginRole          = "login_role"
	driftPassword           = "password"
	driftSecret             = "secret"
	driftRetiredLoginRole   = "retired_login_role"

	triggerForced    = "forced"
	triggerScheduled = "scheduled"

	privilegeConnect = "CONNECT"
)

// DatabaseRoleReconciler keeps a tenant role, its grants and its credential
// Secret in line with a DatabaseRole object, and rotates the credential.
type DatabaseRoleReconciler struct {
	base
}

// NewDatabaseRoleReconciler builds the reconciler from the manager.
func NewDatabaseRoleReconciler(mgr ctrl.Manager, opts Options) *DatabaseRoleReconciler {
	return &DatabaseRoleReconciler{base: newBase(mgr, databaseRoleController, opts)}
}

// +kubebuilder:rbac:groups=pgtenant.dev,resources=databaseroles,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=pgtenant.dev,resources=databaseroles/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=pgtenant.dev,resources=databaseroles/finalizers,verbs=update

// Reconcile moves PostgreSQL and the Secret towards the DatabaseRole spec, or
// applies the deletion policy when the object is being deleted.
func (r *DatabaseRoleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	role := &pgtenantv1alpha1.DatabaseRole{}
	conditions := func() []metav1.Condition { return role.Status.Conditions }
	if err := r.getFresh(ctx, req.NamespacedName, role, conditions); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !role.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(role, pgtenantv1alpha1.Finalizer) {
			return ctrl.Result{}, nil
		}
		if err := r.finalize(ctx, role); err != nil {
			return r.updateStatus(ctx, role, role.DeepCopy(), ctrl.Result{}, err)
		}
		return ctrl.Result{}, r.removeFinalizer(ctx, role)
	}

	if !controllerutil.ContainsFinalizer(role, pgtenantv1alpha1.Finalizer) {
		patch := client.MergeFrom(role.DeepCopy())
		controllerutil.AddFinalizer(role, pgtenantv1alpha1.Finalizer)
		if err := r.Patch(ctx, role, patch); err != nil {
			return ctrl.Result{}, err
		}
	}

	original := role.DeepCopy()
	requeueAfter, err := r.sync(ctx, role)
	return r.updateStatus(ctx, role, original, ctrl.Result{RequeueAfter: requeueAfter}, err)
}

// sync runs one pass: roles, grants, then the credential. Every step reads
// the real state first, so the pass can be interrupted anywhere and run again.
func (r *DatabaseRoleReconciler) sync(ctx context.Context, role *pgtenantv1alpha1.DatabaseRole) (time.Duration, error) {
	server, cfg, err := r.resolveServer(ctx, role.Namespace, role.Spec.ServerRef.Name)
	if err != nil {
		return 0, err
	}
	// Connecting comes before looking at the Database: if the server is
	// down, that is the cause to report, not "database not ready".
	admin, err := connect(ctx, databaseRoleController, cfg, server.Spec.MaintenanceDatabase)
	if err != nil {
		return 0, err
	}
	defer admin.Close(ctx)

	db, err := r.readyDatabase(ctx, role)
	if err != nil {
		return 0, err
	}

	changes, err := r.syncGrants(ctx, role, admin, cfg, db.Spec.Name)
	if err != nil {
		return 0, err
	}

	target := credentialTarget{server: server, cfg: cfg, database: db.Spec.Name}
	cred, credentialChanges, err := r.syncCredential(ctx, role, admin, target)
	if err != nil {
		return 0, err
	}
	changes = append(changes, credentialChanges...)

	if wasSynced(role.Status.Conditions, role.Generation) {
		r.recordDrift(ctx, role, databaseRoleKind, changes)
	}

	role.Status.SecretName = role.CredentialsSecretName()
	role.Status.ActiveUsername = cred.username
	role.Status.LastRotationTime = &metav1.Time{Time: cred.rotatedAt}
	role.Status.NextRotationTime = nil
	if role.Spec.Rotation != nil {
		next := cred.rotatedAt.Add(role.Spec.Rotation.Interval.Duration)
		role.Status.NextRotationTime = &metav1.Time{Time: next}
	}
	return r.nextWake(role, cred), nil
}

// syncGrants ensures the group role exists and holds exactly the privileges
// of the spec. It returns what it had to change.
func (r *DatabaseRoleReconciler) syncGrants(
	ctx context.Context, role *pgtenantv1alpha1.DatabaseRole,
	admin *postgres.Conn, cfg postgres.Config, database string,
) ([]string, error) {
	var changes []string
	group := role.Spec.RoleName

	changed, err := admin.EnsureRole(ctx, postgres.RoleSpec{Name: group})
	if err != nil {
		return nil, err
	}
	if changed {
		changes = append(changes, driftRole)
	}

	databasePrivileges := []string{privilegeConnect}
	for _, privilege := range role.Spec.Grants.Database {
		databasePrivileges = append(databasePrivileges, string(privilege))
	}
	changed, err = admin.SyncDatabasePrivileges(ctx, database, group, databasePrivileges)
	if err != nil {
		return nil, err
	}
	if changed {
		changes = append(changes, driftDatabasePrivileges)
	}

	// Schema ACLs live in the tenant database, not in the maintenance one.
	tenant, err := connect(ctx, databaseRoleController, cfg, database)
	if err != nil {
		return nil, err
	}
	defer tenant.Close(ctx)

	schemaPrivileges := map[string][]string{}
	for _, grant := range role.Spec.Grants.Schemas {
		exists, err := tenant.SchemaExists(ctx, grant.Name)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, blocked(pgtenantv1alpha1.ReasonSchemaNotFound,
				"schema %q does not exist in database %q", grant.Name, database)
		}
		for _, privilege := range grant.Privileges {
			schemaPrivileges[grant.Name] = append(schemaPrivileges[grant.Name], string(privilege))
		}
	}
	changed, err = tenant.SyncSchemaPrivileges(ctx, group, schemaPrivileges)
	if err != nil {
		return nil, err
	}
	if changed {
		changes = append(changes, driftSchemaPrivileges)
	}
	return changes, nil
}

// credentialTarget is where a credential must work.
type credentialTarget struct {
	server   *pgtenantv1alpha1.PostgresServer
	cfg      postgres.Config
	database string
}

// syncCredential makes sure the Secret holds a credential that authenticates,
// rotates it when due, and retires the previous one after the grace period.
//
// The order of operations is what makes rotation safe (docs/adr/0002):
// the new password is set on the login role that is NOT in the Secret, then
// the Secret is switched to it. The credential the application holds keeps
// working throughout, and an interruption between the two steps leaves the
// Secret pointing at a credential that is still valid.
func (r *DatabaseRoleReconciler) syncCredential(
	ctx context.Context, role *pgtenantv1alpha1.DatabaseRole, admin *postgres.Conn, target credentialTarget,
) (credential, []string, error) {
	secret, err := r.credentialsSecret(ctx, role)
	if err != nil {
		return credential{}, nil, err
	}
	group := role.Spec.RoleName
	now := r.Now()
	var changes []string

	cred, found := credentialFromSecret(secret, group)
	trigger := ""
	if found {
		trigger = rotationTrigger(role, cred, now)
	}

	if !found || trigger != "" {
		previous := cred.username
		// With no usable Secret, otherLoginRole yields the first login role.
		cred = credential{
			username:      otherLoginRole(group, previous),
			rotatedAt:     now,
			rotateRequest: role.Annotations[pgtenantv1alpha1.AnnotationRotate],
		}
		if cred.password, err = postgres.GeneratePassword(); err != nil {
			return credential{}, nil, err
		}
		login := postgres.RoleSpec{Name: cred.username, Login: true, MemberOf: group}
		if _, err := admin.EnsureRole(ctx, login); err != nil {
			return credential{}, nil, err
		}
		if err := admin.SetPassword(ctx, cred.username, cred.password); err != nil {
			return credential{}, nil, err
		}
		if secret, err = r.writeSecret(ctx, role, secret, cred, target); err != nil {
			return credential{}, nil, err
		}
		if trigger != "" {
			metrics.Rotations.WithLabelValues(trigger).Inc()
			logf.FromContext(ctx).Info("Rotated credential", "trigger", trigger, "from", previous, "to", cred.username)
			r.Recorder.Eventf(role, nil, corev1.EventTypeNormal, "CredentialRotated", "Rotate",
				"%s rotation: Secret %q now holds login role %q; %q stays valid for %s",
				trigger, secret.Name, cred.username, previous, gracePeriod(role))
		} else {
			changes = append(changes, driftSecret)
		}
	} else {
		login := postgres.RoleSpec{Name: cred.username, Login: true, MemberOf: group}
		changed, err := admin.EnsureRole(ctx, login)
		if err != nil {
			return credential{}, nil, err
		}
		if changed {
			changes = append(changes, driftLoginRole)
		}
		// The only way to know the password in the Secret is still the one
		// PostgreSQL accepts is to log in with it.
		loginCfg := target.cfg
		loginCfg.User, loginCfg.Password = cred.username, cred.password
		accepted, err := postgres.CheckLogin(ctx, loginCfg, target.database)
		if err != nil {
			return credential{}, nil, err
		}
		if !accepted {
			if err := admin.SetPassword(ctx, cred.username, cred.password); err != nil {
				return credential{}, nil, err
			}
			changes = append(changes, driftPassword)
		}
	}

	// Past the grace period the previous login role is closed to new sessions.
	if !now.Before(cred.rotatedAt.Add(gracePeriod(role))) {
		previous := otherLoginRole(group, cred.username)
		state, err := admin.RoleState(ctx, previous)
		if err != nil {
			return credential{}, nil, err
		}
		if state.Exists && state.Login {
			if err := admin.DisableLogin(ctx, previous); err != nil {
				return credential{}, nil, err
			}
			if cred.previousRetired {
				changes = append(changes, driftRetiredLoginRole)
			}
		}
		cred.previousRetired = true
	}

	// Keeps the retirement marker and the connection details (host, port,
	// database) current; a no-op when nothing changed.
	if _, err := r.writeSecret(ctx, role, secret, cred, target); err != nil {
		return credential{}, nil, err
	}
	return cred, changes, nil
}

// credentialsSecret returns the Secret of the role, or nil when it does not
// exist. A Secret of that name owned by something else is never touched.
func (r *DatabaseRoleReconciler) credentialsSecret(
	ctx context.Context, role *pgtenantv1alpha1.DatabaseRole,
) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: role.Namespace, Name: role.CredentialsSecretName()}
	if err := r.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if !metav1.IsControlledBy(secret, role) {
		return nil, blocked(pgtenantv1alpha1.ReasonSecretConflict,
			"Secret %q already exists and is not owned by this DatabaseRole", secret.Name)
	}
	return secret, nil
}

// writeSecret creates the Secret or updates it if its content differs.
func (r *DatabaseRoleReconciler) writeSecret(
	ctx context.Context, role *pgtenantv1alpha1.DatabaseRole, existing *corev1.Secret,
	cred credential, target credentialTarget,
) (*corev1.Secret, error) {
	if existing == nil {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Namespace: role.Namespace,
			Name:      role.CredentialsSecretName(),
		}}
		applyCredential(secret, cred, target.server, target.database)
		if err := controllerutil.SetControllerReference(role, secret, r.Scheme()); err != nil {
			return nil, err
		}
		return secret, r.Create(ctx, secret)
	}

	secret := existing.DeepCopy()
	applyCredential(secret, cred, target.server, target.database)
	if apiequality.Semantic.DeepEqual(existing, secret) {
		return existing, nil
	}
	return secret, r.Update(ctx, secret)
}

// readyDatabase returns the Database the role refers to, once it is usable.
func (r *DatabaseRoleReconciler) readyDatabase(
	ctx context.Context, role *pgtenantv1alpha1.DatabaseRole,
) (*pgtenantv1alpha1.Database, error) {
	db := &pgtenantv1alpha1.Database{}
	key := types.NamespacedName{Namespace: role.Namespace, Name: role.Spec.DatabaseRef.Name}
	if err := r.Get(ctx, key, db); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, blocked(pgtenantv1alpha1.ReasonDatabaseNotReady, "Database %q not found", key.Name)
		}
		return nil, err
	}
	if db.Spec.ServerRef.Name != role.Spec.ServerRef.Name {
		return nil, blocked(pgtenantv1alpha1.ReasonDatabaseNotReady,
			"Database %q is on PostgresServer %q, not %q", db.Name, db.Spec.ServerRef.Name, role.Spec.ServerRef.Name)
	}
	if !db.DeletionTimestamp.IsZero() || !meta.IsStatusConditionTrue(db.Status.Conditions, pgtenantv1alpha1.ConditionReady) {
		return nil, blocked(pgtenantv1alpha1.ReasonDatabaseNotReady, "Database %q is not ready", db.Name)
	}
	return db, nil
}

// nextWake returns when the role must be looked at again: at the next resync,
// or earlier if a rotation or the end of a grace period comes first.
func (r *DatabaseRoleReconciler) nextWake(role *pgtenantv1alpha1.DatabaseRole, cred credential) time.Duration {
	now := r.Now()
	wake := r.ResyncInterval
	sooner := func(at time.Time) {
		if until := at.Sub(now); until < wake {
			wake = max(until, time.Second)
		}
	}
	if !cred.previousRetired {
		sooner(cred.rotatedAt.Add(gracePeriod(role)))
	}
	if role.Spec.Rotation != nil {
		sooner(cred.rotatedAt.Add(role.Spec.Rotation.Interval.Duration))
	}
	return wake
}

// finalize applies the deletion policy. It returns nil once the finalizer can
// be removed.
func (r *DatabaseRoleReconciler) finalize(ctx context.Context, role *pgtenantv1alpha1.DatabaseRole) error {
	if role.Spec.DeletionPolicy != pgtenantv1alpha1.DeletionPolicyDrop {
		logf.FromContext(ctx).Info("Retaining roles", "role", role.Spec.RoleName)
		return nil
	}

	server, cfg, err := r.resolveServer(ctx, role.Namespace, role.Spec.ServerRef.Name)
	if err != nil {
		return err
	}
	admin, err := connect(ctx, databaseRoleController, cfg, server.Spec.MaintenanceDatabase)
	if err != nil {
		return err
	}
	defer admin.Close(ctx)

	group := role.Spec.RoleName
	slotA, slotB := loginRoles(group)
	sessions, err := admin.ActiveSessions(ctx, slotA, slotB)
	if err != nil {
		return err
	}
	if sessions > 0 {
		return blocked(pgtenantv1alpha1.ReasonActiveConnections,
			"role %q is not dropped: it has %d active session(s); it is dropped once they are closed", group, sessions)
	}

	if err := r.revokeAll(ctx, role, admin, cfg); err != nil {
		return err
	}
	for _, name := range []string{slotA, slotB, group} {
		err := admin.DropRole(ctx, name)
		if errors.Is(err, postgres.ErrRoleOwnsObjects) {
			return blocked(pgtenantv1alpha1.ReasonRoleOwnsObjects,
				"role %q is not dropped: it still owns objects or holds privileges; "+
					"drop or reassign them, or delete the Database with deletionPolicy Drop", name)
		}
		if err != nil {
			return err
		}
	}
	r.Recorder.Eventf(role, nil, corev1.EventTypeNormal, "Dropped", "Delete", "dropped role %q and its login roles", group)
	return nil
}

// revokeAll removes the privileges the operator granted, when the database
// they were granted on is still there.
func (r *DatabaseRoleReconciler) revokeAll(
	ctx context.Context, role *pgtenantv1alpha1.DatabaseRole, admin *postgres.Conn, cfg postgres.Config,
) error {
	db := &pgtenantv1alpha1.Database{}
	key := types.NamespacedName{Namespace: role.Namespace, Name: role.Spec.DatabaseRef.Name}
	if err := r.Get(ctx, key, db); err != nil {
		return client.IgnoreNotFound(err)
	}
	state, err := admin.DatabaseState(ctx, db.Spec.Name)
	if err != nil || !state.Exists {
		return err
	}
	if _, err := admin.SyncDatabasePrivileges(ctx, db.Spec.Name, role.Spec.RoleName, nil); err != nil {
		return err
	}
	tenant, err := connect(ctx, databaseRoleController, cfg, db.Spec.Name)
	if err != nil {
		return err
	}
	defer tenant.Close(ctx)
	_, err = tenant.SyncSchemaPrivileges(ctx, role.Spec.RoleName, nil)
	return err
}

func (r *DatabaseRoleReconciler) updateStatus(
	ctx context.Context, role, original *pgtenantv1alpha1.DatabaseRole, result ctrl.Result, err error,
) (ctrl.Result, error) {
	result, err = r.outcome(role, &role.Status.Conditions, result, err)
	role.Status.ObservedGeneration = role.Generation
	if !apiequality.Semantic.DeepEqual(original.Status, role.Status) {
		if patchErr := r.Status().Patch(ctx, role, client.MergeFrom(original)); patchErr != nil {
			return ctrl.Result{}, client.IgnoreNotFound(patchErr)
		}
	}
	return result, err
}

func (r *DatabaseRoleReconciler) removeFinalizer(ctx context.Context, role *pgtenantv1alpha1.DatabaseRole) error {
	patch := client.MergeFrom(role.DeepCopy())
	controllerutil.RemoveFinalizer(role, pgtenantv1alpha1.Finalizer)
	return client.IgnoreNotFound(r.Patch(ctx, role, patch))
}

// rolesForDatabase maps a Database event to the DatabaseRoles that refer to
// it, so they proceed as soon as the database becomes ready.
func (r *DatabaseRoleReconciler) rolesForDatabase(ctx context.Context, obj client.Object) []reconcile.Request {
	roles := &pgtenantv1alpha1.DatabaseRoleList{}
	if err := r.List(ctx, roles, client.InNamespace(obj.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list DatabaseRoles", "database", obj.GetName())
		return nil
	}
	var requests []reconcile.Request
	for i := range roles.Items {
		if roles.Items[i].Spec.DatabaseRef.Name == obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&roles.Items[i])})
		}
	}
	return requests
}

// SetupWithManager registers the controller. Besides its own kind it watches
// the Secrets it owns (a deleted Secret is recreated at once) and Databases.
func (r *DatabaseRoleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	specOrAnnotations := predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{})
	return ctrl.NewControllerManagedBy(mgr).
		For(&pgtenantv1alpha1.DatabaseRole{}, builder.WithPredicates(specOrAnnotations)).
		Owns(&corev1.Secret{}).
		Watches(&pgtenantv1alpha1.Database{}, handler.EnqueueRequestsFromMapFunc(r.rolesForDatabase)).
		Named(databaseRoleController).
		WithOptions(r.controllerOptions()).
		Complete(r)
}
