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
	"slices"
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

	// indexDatabaseRef indexes DatabaseRoles by the Database they refer to.
	indexDatabaseRef = "spec.databaseRef.name"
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
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update

// Reconcile moves PostgreSQL and the Secret towards the DatabaseRole spec, or
// applies the deletion policy when the object is being deleted.
func (r *DatabaseRoleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	role := &pgtenantv1alpha1.DatabaseRole{}
	applied := func() bool { return role.Status.SyncedGeneration == role.Generation }
	if err := r.getFresh(ctx, req.NamespacedName, role, applied); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !role.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(role, pgtenantv1alpha1.Finalizer) {
			return ctrl.Result{}, nil
		}
		finalize := func(ctx context.Context) error { return r.finalize(ctx, role) }
		if err := r.withDeadline(ctx, finalize); err != nil {
			return r.updateStatus(ctx, role, role.DeepCopy(), ctrl.Result{}, err)
		}
		return ctrl.Result{}, r.removeFinalizer(ctx, role)
	}

	if !controllerutil.ContainsFinalizer(role, pgtenantv1alpha1.Finalizer) {
		patch := client.MergeFromWithOptions(role.DeepCopy(), client.MergeFromWithOptimisticLock{})
		controllerutil.AddFinalizer(role, pgtenantv1alpha1.Finalizer)
		if err := r.Patch(ctx, role, patch); err != nil {
			return ctrl.Result{}, err
		}
	}

	original := role.DeepCopy()
	var requeueAfter time.Duration
	err := r.withDeadline(ctx, func(ctx context.Context) (err error) {
		requeueAfter, err = r.sync(ctx, role)
		return err
	})
	return r.updateStatus(ctx, role, original, ctrl.Result{RequeueAfter: requeueAfter}, err)
}

// sync runs one pass: roles, grants, then the credential. Every step reads
// the real state first, so the pass can be interrupted anywhere and run again.
func (r *DatabaseRoleReconciler) sync(ctx context.Context, role *pgtenantv1alpha1.DatabaseRole) (time.Duration, error) {
	server, cfg, err := r.resolveServer(ctx, role.Namespace, role.Spec.ServerRef.Name)
	if err != nil {
		return 0, err
	}
	if err := checkRoleName(role.Spec.RoleName, cfg.User); err != nil {
		return 0, err
	}
	if err := r.nameConflict(ctx, role); err != nil {
		return 0, err
	}
	// Once this generation has been applied, whatever differs in PostgreSQL
	// was changed there: it is drift.
	drifted := role.Status.SyncedGeneration == role.Generation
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

	// Repairs are reported once per pass, in one event, also when a later
	// step fails.
	var repairs []string
	defer func() {
		if drifted {
			r.recordDrift(ctx, role, databaseRoleKind, repairs)
		}
	}()
	changes, err := r.syncGrants(ctx, role, admin, cfg, db.Spec.Name)
	repairs = append(repairs, changes...)
	if err != nil {
		return 0, err
	}

	target := credentialTarget{server: server, cfg: cfg, database: db.Spec.Name}
	cred, changes, err := r.syncCredential(ctx, role, admin, target)
	repairs = append(repairs, changes...)
	if err != nil {
		return 0, err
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
		return changes, err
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
		return changes, err
	}
	if changed {
		changes = append(changes, driftDatabasePrivileges)
	}

	// Schema ACLs live in the tenant database, not in the maintenance one.
	tenant, err := connect(ctx, databaseRoleController, cfg, database)
	if err != nil {
		return changes, err
	}
	defer tenant.Close(ctx)

	schemaPrivileges := map[string][]string{}
	for _, grant := range role.Spec.Grants.Schemas {
		exists, err := tenant.SchemaExists(ctx, grant.Name)
		if err != nil {
			return changes, err
		}
		if !exists {
			return changes, blocked(pgtenantv1alpha1.ReasonSchemaNotFound,
				"schema %q does not exist in database %q", grant.Name, database)
		}
		for _, privilege := range grant.Privileges {
			schemaPrivileges[grant.Name] = append(schemaPrivileges[grant.Name], string(privilege))
		}
	}
	changed, err = tenant.SyncSchemaPrivileges(ctx, group, schemaPrivileges)
	if err != nil {
		return changes, err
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
		trigger = r.dueRotation(role, &cred, now)
	}

	if !found || trigger != "" {
		previous := cred.username
		next, previousInUse := otherLoginRole(group, previous), true
		if !found {
			// The Secret is gone or unusable.
			if next, previousInUse, err = r.rebuildLoginRole(ctx, role, admin); err != nil {
				return credential{}, nil, err
			}
		}
		cred = credential{
			username:  next,
			rotatedAt: now,
			// With no other login role open there is nothing to retire and
			// no grace period to wait for.
			previousRetired: !previousInUse,
			rotateRequest:   role.Annotations[pgtenantv1alpha1.AnnotationRotate],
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
			return credential{}, changes, err
		}
		if changed {
			changes = append(changes, driftLoginRole)
		}
		repaired, err := r.repairPassword(ctx, admin, cred, target)
		if err != nil {
			return credential{}, changes, err
		}
		if repaired {
			changes = append(changes, driftPassword)
		}
	}

	// Past the grace period the previous login role is closed to new sessions.
	if !now.Before(cred.rotatedAt.Add(gracePeriod(role))) {
		previous := otherLoginRole(group, cred.username)
		state, err := admin.RoleState(ctx, previous)
		if err != nil {
			return credential{}, changes, err
		}
		if state.Exists && state.Login {
			if err := admin.DisableLogin(ctx, previous); err != nil {
				return credential{}, changes, err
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
		return credential{}, changes, err
	}
	return cred, changes, nil
}

// dueRotation returns the reason to rotate now, or "" when there is none.
//
// A rotation reuses the login role that the previous rotation left behind.
// Until that role is retired, applications may be connecting with it, and
// giving it a new password would lock them out: a rotation asked for during
// the grace period is postponed to its end. The postponement is recorded in
// cred, for the caller to write to the Secret.
func (r *DatabaseRoleReconciler) dueRotation(
	role *pgtenantv1alpha1.DatabaseRole, cred *credential, now time.Time,
) string {
	trigger := rotationTrigger(role, *cred, now)
	graceEnd := cred.rotatedAt.Add(gracePeriod(role))
	if trigger == "" || cred.previousRetired || !now.Before(graceEnd) {
		cred.deferredRequest = ""
		return trigger
	}
	// Announced once per request: the Secret remembers which one was, as it
	// remembers the rest of the rotation state.
	deferred := trigger + ":" + role.Annotations[pgtenantv1alpha1.AnnotationRotate]
	if cred.deferredRequest == deferred {
		return ""
	}
	cred.deferredRequest = deferred
	r.Recorder.Eventf(role, nil, corev1.EventTypeNormal, "RotationDeferred", "Rotate",
		"%s rotation postponed to %s: login role %q is still within the grace period of the previous rotation",
		trigger, graceEnd.UTC().Format(time.RFC3339), otherLoginRole(role.Spec.RoleName, cred.username))
	return ""
}

// rebuildLoginRole chooses the login role for a credential that replaces a
// lost Secret, and tells whether the other login role may be in use. Whoever
// read the lost Secret may still be using its credential, so the choice
// avoids the login role that is open.
//
// PostgreSQL decides when it can: with one login role open, the other one is
// taken. With both open (a rotation is within its grace period) only the
// status knows which one was published last; this is the one decision that
// reads status, and a stale status then costs the grace period of the lost
// credential, nothing more.
func (r *DatabaseRoleReconciler) rebuildLoginRole(
	ctx context.Context, role *pgtenantv1alpha1.DatabaseRole, admin *postgres.Conn,
) (slot string, otherInUse bool, err error) {
	slotA, slotB := loginRoles(role.Spec.RoleName)
	stateA, err := admin.RoleState(ctx, slotA)
	if err != nil {
		return "", false, err
	}
	stateB, err := admin.RoleState(ctx, slotB)
	if err != nil {
		return "", false, err
	}
	openA, openB := stateA.Exists && stateA.Login, stateB.Exists && stateB.Login
	switch {
	case openA && openB:
		// The cached object may predate the status written by the rotation
		// that opened the second login role: ask the API server.
		fresh := &pgtenantv1alpha1.DatabaseRole{}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(role), fresh); err != nil {
			return "", false, err
		}
		return otherLoginRole(role.Spec.RoleName, fresh.Status.ActiveUsername), true, nil
	case openA:
		return slotB, true, nil
	default:
		return slotA, openB, nil
	}
}

// repairPassword logs in with the credential of the Secret, which is the only
// way to know that PostgreSQL still accepts it, and sets the password again
// if it was changed. It returns true when it had to.
func (r *DatabaseRoleReconciler) repairPassword(
	ctx context.Context, admin *postgres.Conn, cred credential, target credentialTarget,
) (bool, error) {
	loginCfg := target.cfg
	loginCfg.User, loginCfg.Password = cred.username, cred.password
	accepted, err := postgres.CheckLogin(ctx, loginCfg, target.database)
	switch {
	case postgres.IsLoginRejected(err):
		// The role itself is in order (EnsureRole just checked it), so the
		// refusal comes from the server's client authentication rules.
		return false, blocked(pgtenantv1alpha1.ReasonLoginRejected,
			"the server refuses logins of role %q from the operator (pg_hba.conf?); the credential cannot be verified",
			cred.username)
	case postgres.IsUnreachable(err):
		return false, unreachable(databaseRoleController, err)
	case err != nil:
		return false, err
	case accepted:
		return false, nil
	}
	return true, admin.SetPassword(ctx, cred.username, cred.password)
}

// credentialsSecret returns the Secret of the role, or nil when it does not
// exist. A Secret of that name owned by something else is never touched.
//
// It is read from the API server, not from the cache: the Secret is the
// rotation state, and deciding on a copy that predates the operator's own
// last write could rotate twice.
func (r *DatabaseRoleReconciler) credentialsSecret(
	ctx context.Context, role *pgtenantv1alpha1.DatabaseRole,
) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: role.Namespace, Name: role.CredentialsSecretName()}
	if err := r.APIReader.Get(ctx, key, secret); err != nil {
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

	// Checked before the server is needed, as for a Database: an object that
	// never owned its roles is released even while PostgreSQL is unreachable.
	if err := r.nameConflict(ctx, role); err != nil {
		if _, isConflict := errors.AsType[*blockedError](err); !isConflict {
			return err
		}
		// The roles belong to the older object and are not this one's to drop.
		logf.FromContext(ctx).Info("Not dropping roles claimed by an older object", "role", role.Spec.RoleName)
		return nil
	}

	server, cfg, err := r.resolveServer(ctx, role.Namespace, role.Spec.ServerRef.Name)
	if err != nil {
		return err
	}
	if err := checkRoleName(role.Spec.RoleName, cfg.User); err != nil {
		// Never synced, and the roles it names are the operator's own.
		logf.FromContext(ctx).Info("Not dropping the admin role", "role", role.Spec.RoleName)
		return nil
	}
	admin, err := connect(ctx, databaseRoleController, cfg, server.Spec.MaintenanceDatabase)
	if err != nil {
		return err
	}
	defer admin.Close(ctx)

	group := role.Spec.RoleName
	slotA, slotB := loginRoles(group)

	// First everything that can refuse the drop, without changing anything:
	// a refusal here leaves the tenant exactly as it was.
	sessions, err := admin.ActiveSessions(ctx, slotA, slotB)
	if err != nil {
		return err
	}
	if sessions > 0 {
		return blockedBySessions(group, sessions)
	}
	owned, _, err := admin.RoleDependencies(ctx, group, slotA, slotB)
	if err != nil {
		return err
	}
	if owned > 0 {
		return blocked(pgtenantv1alpha1.ReasonRoleOwnsObjects,
			"role %q is not dropped: it or its login roles still own objects (%d); "+
				"drop or reassign them, or delete its Database with deletionPolicy Drop", group, owned)
	}

	// PostgreSQL drops a role even while it has a session, so the door is
	// closed before the count that matters: once logins are off and no
	// session is left, none can appear during the statements that follow.
	if sessions, err = admin.CloseLogins(ctx, slotA, slotB); err != nil {
		return err
	}
	if sessions > 0 {
		return blockedBySessions(group, sessions)
	}
	if err := r.revokeAll(ctx, role, admin, cfg); err != nil {
		return err
	}
	_, privileges, err := admin.RoleDependencies(ctx, group, slotA, slotB)
	if err != nil {
		return err
	}
	if privileges > 0 {
		return blocked(pgtenantv1alpha1.ReasonRoleOwnsObjects,
			"role %q is not dropped: it still holds privileges (%d) the operator did not grant "+
				"or can no longer locate; revoke them", group, privileges)
	}

	for _, name := range []string{slotA, slotB, group} {
		err := admin.DropRole(ctx, name)
		if errors.Is(err, postgres.ErrRoleOwnsObjects) {
			// Something was created or granted after the checks above.
			return blocked(pgtenantv1alpha1.ReasonRoleOwnsObjects,
				"role %q is not dropped: %q still owns objects or holds privileges", group, name)
		}
		if err != nil {
			return err
		}
	}
	r.Recorder.Eventf(role, nil, corev1.EventTypeNormal, "Dropped", "Delete", "dropped role %q and its login roles", group)
	return nil
}

func blockedBySessions(group string, sessions int) error {
	return blocked(pgtenantv1alpha1.ReasonActiveConnections,
		"role %q is not dropped: it has %d active session(s); it is dropped once they are closed", group, sessions)
}

// nameConflict returns a blocked error when an older DatabaseRole of the same
// namespace, on the same PostgresServer, already uses one of the three role
// names this one needs (the group role and its two login roles). "app" and
// "app_a" collide: the login role of the first is the group role of the
// second.
func (r *DatabaseRoleReconciler) nameConflict(ctx context.Context, role *pgtenantv1alpha1.DatabaseRole) error {
	siblings := &pgtenantv1alpha1.DatabaseRoleList{}
	if err := r.List(ctx, siblings, client.InNamespace(role.Namespace)); err != nil {
		return err
	}
	names := roleNames(role.Spec.RoleName)
	for i := range siblings.Items {
		other := &siblings.Items[i]
		if other.UID == role.UID || other.Spec.ServerRef.Name != role.Spec.ServerRef.Name || !older(other, role) {
			continue
		}
		for _, name := range roleNames(other.Spec.RoleName) {
			if slices.Contains(names, name) {
				return blocked(pgtenantv1alpha1.ReasonRoleNameConflict,
					"role %q is already used by DatabaseRole %q (roleName %q)", name, other.Name, other.Spec.RoleName)
			}
		}
	}
	return nil
}

// roleNames lists the PostgreSQL roles a DatabaseRole with this roleName owns.
func roleNames(roleName string) []string {
	slotA, slotB := loginRoles(roleName)
	return []string{roleName, slotA, slotB}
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
	if err == nil {
		role.Status.SyncedGeneration = role.Generation
	}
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

// checkRoleName refuses role names that would make the operator alter the
// role it connects with.
func checkRoleName(roleName, adminUser string) error {
	slotA, slotB := loginRoles(roleName)
	if adminUser == roleName || adminUser == slotA || adminUser == slotB {
		return blocked(pgtenantv1alpha1.ReasonRoleNameConflict,
			"roleName %q collides with the admin role %q the operator connects with", roleName, adminUser)
	}
	return nil
}

// rolesForDatabase maps a Database event to the DatabaseRoles that refer to
// it, so they proceed as soon as the database becomes ready.
func (r *DatabaseRoleReconciler) rolesForDatabase(ctx context.Context, obj client.Object) []reconcile.Request {
	roles := &pgtenantv1alpha1.DatabaseRoleList{}
	err := r.List(ctx, roles, client.InNamespace(obj.GetNamespace()), client.MatchingFields{indexDatabaseRef: obj.GetName()})
	if err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list DatabaseRoles", "database", obj.GetName())
		return nil
	}
	requests := make([]reconcile.Request, 0, len(roles.Items))
	for i := range roles.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&roles.Items[i])})
	}
	return requests
}

// SetupWithManager registers the controller. Besides its own kind it watches
// the Secrets it owns (a deleted Secret is recreated at once) and Databases.
func (r *DatabaseRoleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	byDatabase := func(obj client.Object) []string {
		return []string{obj.(*pgtenantv1alpha1.DatabaseRole).Spec.DatabaseRef.Name}
	}
	err := mgr.GetFieldIndexer().IndexField(context.Background(), &pgtenantv1alpha1.DatabaseRole{}, indexDatabaseRef, byDatabase)
	if err != nil {
		return err
	}
	specOrAnnotations := predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{})
	return ctrl.NewControllerManagedBy(mgr).
		For(&pgtenantv1alpha1.DatabaseRole{}, builder.WithPredicates(specOrAnnotations)).
		Owns(&corev1.Secret{}).
		Watches(&pgtenantv1alpha1.Database{}, handler.EnqueueRequestsFromMapFunc(r.rolesForDatabase)).
		Named(databaseRoleController).
		WithOptions(r.controllerOptions()).
		Complete(r)
}
