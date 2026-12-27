# 0004. Passwords are sent as SCRAM verifiers

Status: Accepted

## Context

`ALTER ROLE ... PASSWORD '<clear text>'` cannot be parameterised. The
statement text, password included, can end up in the server log
(`log_statement`, `log_min_duration_statement`, errors) and in
`pg_stat_activity`. The operator also needs to know whether the password in
the Secret is still the one PostgreSQL accepts, since anyone can change it by
hand.

## Decision

The operator generates a 32-character alphanumeric password with
`crypto/rand` and computes the SCRAM-SHA-256 verifier itself
(`internal/postgres/scram.go`): PBKDF2 with 4096 iterations and a fresh
16-byte salt, in the format PostgreSQL stores,
`SCRAM-SHA-256$<iterations>:<salt>$<StoredKey>:<ServerKey>`. `SetPassword`
sends that verifier. The clear text exists only in the operator's memory and
in the Secret.

Password drift is detected by logging in: at every pass `CheckLogin`
(`internal/postgres/conn.go`) opens a connection to the tenant database with
the credentials of the Secret. A wrong password (SQLSTATE 28P01) means the
role was changed; the verifier is set again from the password in the Secret,
so the application keeps working without a restart. Any other refusal
(SQLSTATE 28000, typically a `pg_hba.conf` rule) is not repaired by setting a
password: it is reported as reason `LoginRejected`.

Nothing secret is written anywhere else: `status` holds the active username
and timestamps, events and logs name roles and drift types, and connection
errors are built without the connection string.

## Consequences

- The clear-text password cannot appear in PostgreSQL logs, whatever the
  logging settings.
- The check works with any admin role: reading `pg_authid` to compare
  verifiers would require a superuser.
- One extra short connection per `DatabaseRole` and per resync, visible in
  `pg_stat_activity` and in connection logs.
- The login check goes through `pg_hba.conf`: if the operator's address is
  not allowed to log in as the tenant role, the role cannot become `Ready`
  (`LoginRejected`). That path is covered by a unit test of the error
  classification only, not by an integration test.
- The server must accept SCRAM-SHA-256 (PostgreSQL 10 or later).
- Proven by "never writes a password to status, events or logs" and "repairs
  manual drift / a password changed by hand" in
  `internal/controller/rotation_test.go` and
  `databaserole_controller_test.go`.
