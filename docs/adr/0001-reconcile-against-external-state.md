# 0001. Reconcile against external state by introspection

Status: Accepted

## Context

The objects this operator manages (databases, roles, grants) live in
PostgreSQL, outside the cluster. Kubernetes does not watch them: anyone with a
`psql` session can change them, and the operator can be killed between two SQL
statements or between a statement and a write to the API server. A reconciler
that remembers what it did (in memory or in `status`) is wrong as soon as one
of those things happens.

## Decision

No step relies on what a previous pass did. Each one reads the real state from
the catalogs and issues only the statements that are missing
(`internal/postgres`):

- databases: `pg_database`, the database ACL through `aclexplode`, and
  `pg_stat_activity` (`DatabaseState`);
- roles: `pg_roles` and `pg_auth_members` (`RoleState`, `EnsureRole`);
- grants: `aclexplode` over `pg_database.datacl` and `pg_namespace.nspacl`
  (`SyncDatabasePrivileges`, `SyncSchemaPrivileges`), which grant what is
  missing and revoke what is extra.

Nothing is kept in memory between two passes. The rotation state is read from
the credentials Secret (ADR 0002). `status` is output, with two exceptions:

- `status.syncedGeneration` classifies a change, it never decides whether to
  make it. A difference found in PostgreSQL is counted as drift
  (`pgtenant_drift_repairs_total`, event `DriftRepaired`) when the current
  `metadata.generation` had already been applied once. Otherwise it is
  initial provisioning or the effect of a spec change.
- `status.activeUsername` chooses the login role of a credential that
  replaces a lost Secret, when both login roles are open and PostgreSQL
  cannot tell which one was published last (ADR 0002).

For the first one, the `Synced` condition is not used: it turns `False` on any
failed pass, and drift that appears during an outage would then go uncounted.

Because the informer cache can lag behind the operator's own status write,
`getFresh` re-reads the object from the API server when the cached copy does
not show a completed sync. Without it, a repair made right after the first
sync looks like provisioning and goes uncounted.

A healthy resource is reconciled again every `--resync-interval` (default 1m).

## Consequences

- A crash between "role created" and "Secret written" converges: the next
  pass finds no usable Secret and the first login role (`_a`) open, with a
  password that was never published. It cannot tell that role from one in
  use, so it issues the credential on the second login role (`_b`) and writes
  the Secret; `_a` stays open for the grace period and is then closed.
  Proven by "converges after a crash
  between role creation and Secret write" in
  `internal/controller/failure_test.go`.
- Manual changes are repaired within one resync interval, not instantly:
  PostgreSQL sends no events.
- Every resync costs a few catalog queries and, for a `DatabaseRole`, one
  login attempt (ADR 0004).
- A database or role that already exists with the requested name is adopted
  and brought in line with the spec (an adopted database loses the default
  privileges of PUBLIC); there is no ownership marker in PostgreSQL, so two
  objects could claim the same database or role. Collisions are refused from
  the Kubernetes side, within a namespace and for the same `PostgresServer`
  object: a second `Database` with the same `spec.name` (`NameConflict`), a
  `DatabaseRole` whose three role names overlap another's, or the operator's
  own admin role (`RoleNameConflict`). The older object keeps the name, and
  the refused one drops nothing when deleted. Two namespaces, or two
  `PostgresServer` objects, pointing at the same server are not detected.
- One decision reads status instead of PostgreSQL: which login role to use
  when a Secret is lost while both login roles are open (ADR 0002). A stale
  status then costs the holder of the lost credential its grace period.
