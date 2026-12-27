# 0003. Deletion policy and finalizers

Status: Accepted

## Context

Deleting a custom resource is one `kubectl delete` away, sometimes by
accident, sometimes as a side effect of deleting a namespace. What it means
for the data in PostgreSQL has to be an explicit choice, and the destructive
choice must not interrupt clients or destroy data nobody asked to destroy.

## Decision

`Database` and `DatabaseRole` carry `spec.deletionPolicy`: `Retain` (default)
or `Drop`. Both get the finalizer `pgtenant.dev/finalizer`, persisted before
anything is created in PostgreSQL, so an object never exists there without
it.

`Retain`: the finalizer is removed and PostgreSQL is not contacted.

`Drop` on a `Database` (`finalize` in
`internal/controller/database_controller.go`):

- `pg_stat_activity` is read first; with at least one session connected the
  database is not dropped;
- otherwise `DROP DATABASE` is issued, without `WITH (FORCE)`. If a session
  slipped in between the check and the statement, PostgreSQL answers SQLSTATE
  55006 and the outcome is the same as above;
- in both cases the `Synced` and `Ready` conditions are `False` with reason
  `ActiveConnections` and a message that says so; the object is retried every
  10s and goes away once the sessions are closed.

`Drop` on a `DatabaseRole` (`databaserole_controller.go`):

- an object that was refused because its names collide with an older
  `DatabaseRole` or with the operator's admin role never owned those roles:
  it is released without touching them. The collision with an older object
  is checked first and needs neither the `PostgresServer` nor PostgreSQL, as
  for a `Database`; the collision with the admin role needs the
  `PostgresServer` and its admin Secret, which name that role;
- with an open session on either login role, nothing is dropped
  (`ActiveConnections`);
- `pg_shdepend` is read before anything is changed (`RoleDependencies`). If
  the group role or one of its login roles owns an object in any database,
  nothing is revoked or dropped: the roles, their grants and the credential
  stay as they were, with reason `RoleOwnsObjects`;
- PostgreSQL does not refuse `DROP ROLE` for a role that has a session, and
  a session can appear after the first count. So the login roles are set to
  `NOLOGIN` and the sessions are counted again (`CloseLogins`); only a zero
  at that point allows the drop. If a session did slip in, the object waits
  with `ActiveConnections` and its login roles stay closed to new sessions;
- then the privileges the operator granted are revoked, if the `Database`
  object and the database still exist. If one of the roles still holds a
  privilege somewhere, the reason is again `RoleOwnsObjects`;
- only then are the two login roles and the group role dropped. A
  dependency that appears at the last moment makes `DROP ROLE` fail with
  SQLSTATE 2BP01, reported as `RoleOwnsObjects` too;
- `DROP OWNED` is never issued.

## Consequences

- An accidental delete with the default policy loses nothing in PostgreSQL.
- With `Drop`, the object can stay in `Terminating` for as long as a client is
  connected or the role owns data; the condition says why. The same holds
  while the server is unreachable or its `PostgresServer` is missing, except
  for an object refused for a name conflict with an older one.
- A tenant role that created tables can only be dropped after its data is
  gone, typically by deleting the `Database` with `Drop`.
- If the `Database` object is deleted with `Retain` before the
  `DatabaseRole`, the operator no longer knows the database name and cannot
  revoke its grants there; the role then stays with `RoleOwnsObjects` until
  they are revoked by hand.
- Deleting a whole namespace removes the `PostgresServer` and its admin
  Secret, which carry no finalizer, possibly before the objects that need
  them: a `Drop` object then waits on `ServerNotFound` and has to be released
  by hand. Not handled.
- The Secret is owned by the `DatabaseRole` and is garbage-collected with it
  under both policies.
