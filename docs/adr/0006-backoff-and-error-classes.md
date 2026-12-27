# 0006. Error classes, conditions and backoff

Status: Accepted

## Context

A reconciliation can stop for very different reasons: it is waiting for
something legitimate, PostgreSQL is down, or something unexpected failed.
Treating them alike either floods the logs and error metrics with expected
situations, or retries a dead server in a tight loop.

## Decision

`outcome` in `internal/controller/common.go` maps the result of a pass to the
conditions and to the retry policy. There are three failure classes:

| Class | Examples | `Synced` | `Ready` | Retry |
| --- | --- | --- | --- | --- |
| `blockedError` | `ServerNotFound`, `AdminSecretError` (missing Secret, or credentials refused), `DatabaseNotReady`, `SchemaNotFound`, `SecretConflict`, `RoleNameConflict`, `NameConflict`, `TLSError`, `LoginRejected`, `ActiveConnections`, `RoleOwnsObjects` | `False`, specific reason | `False` | fixed `RetryInterval` (10s); no error returned |
| `unreachableError` | refused connection, timeout, DNS failure, SQLSTATE class 08, 57P03, 53300, a pass cut short by its deadline | `False`, `ServerUnreachable` | `Unknown` | error returned, exponential backoff |
| anything else | SQL error, API error | `False`, `ReconcileError` | `Unknown` | error returned, exponential backoff |

The backoff is per resource: each controller is built with
`NewTypedItemExponentialFailureRateLimiter` from 1s doubling up to 5m
(`controllerOptions`), and it resets on the first success. A transport failure
is recognised where a connection is opened (`connect`, and the login check
in `repairPassword`), and counted in
`pgtenant_postgres_connect_failures_total`.

`Ready` is `Unknown`, not `False`, when the server cannot be reached: the
operator cannot tell whether the database or the credential still works, and
it does not touch the Secret. `PostgresServer` reports the same failure as
`Ready=False` with reason `ServerUnreachable`.

An event is emitted only when the `Synced` reason changes, not at every
retry.

The PostgreSQL work of a pass runs under a 30s deadline (`withDeadline`).
Each controller has one worker, so a statement that never returns (a lock
held by another session, a server that accepts the connection and then
stalls) would otherwise stop every resource of that kind. A pass cut short is
reported as `ServerUnreachable` with the message "PostgreSQL did not answer
within 30s"; the status update that follows is not under that deadline.

Connections are opened per pass and closed at the end, with a 5s connect
timeout. There is no pool: a `Database` pass uses one connection, a
`DatabaseRole` pass up to three (maintenance database, tenant database, login
check).

## Consequences

- Expected waits do not show up in `controller_runtime_reconcile_errors_total`
  nor as error logs.
- A server that is down is contacted less and less often, at most every 5m
  per resource; recovery is noticed at the next retry, so up to 5m late.
  Proven by "backs off while PostgreSQL is unreachable and recovers when it
  returns" in `internal/controller/failure_test.go`.
- One broken resource does not delay the others by more than the 30s
  deadline of its own pass. Proven by "gives up on a statement that hangs,
  without holding up the other resources" in
  `internal/controller/databaserole_controller_test.go`.
- Connection setup is paid at every pass, which is acceptable at one pass per
  resource per minute and would not be for thousands of resources.
