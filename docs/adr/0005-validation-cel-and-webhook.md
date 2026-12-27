# 0005. CEL for single-object rules, a webhook for immutable fields

Status: Accepted

## Context

Invalid input should be refused at `kubectl apply`, not discovered later in a
condition. Kubernetes offers two mechanisms: CEL rules embedded in the CRD,
evaluated by the API server itself, and admission webhooks, which need a
serving endpoint and a certificate.

## Decision

What an object can state about itself is validated in the CRD
(`api/v1alpha1/*_types.go`), with schema markers and CEL:

- database and role names match a lowercase identifier pattern, which also
  makes them safe to quote; names starting with `pg_`, the databases
  `postgres`, `template0`, `template1` and the role names `public` and `none`
  are refused;
- `spec.rotation.interval` is at least 1m and `gracePeriod` is shorter than
  `interval`;
- enumerations for `deletionPolicy`, `sslMode` and privileges.

Changes to the fields that identify the PostgreSQL objects are refused by a
validating webhook (`internal/webhook/v1alpha1`), registered for `UPDATE`
with `failurePolicy: Fail`:

- `Database`: `spec.name`, `spec.serverRef.name`;
- `DatabaseRole`: `spec.roleName`, `spec.serverRef.name`,
  `spec.databaseRef.name`, and the Secret name.

CEL transition rules (`self == oldSelf`) could express most of this. The
webhook was chosen for two reasons. The Secret name is a computed default (an
empty `spec.secretName` means `metadata.name`): going from empty to another
name must be refused and going from empty to `metadata.name` accepted, which
is one line of Go and an awkward root-level CEL rule. And all immutability
checks then sit in one place, with one error message, next to the helper that
computes the default.

`PostgresServer` has no webhook: all its fields may change.

## Consequences

- Creation rules work even when the operator is down; immutability does not:
  with `failurePolicy: Fail`, updates of `Database` and `DatabaseRole` are
  refused while the webhook is unreachable. Creations and deletions are not
  affected.
- The operator needs a serving certificate for the webhook.
- Changing an immutable field means deleting the object and creating a new
  one, under the deletion policy of ADR 0003.
- Both layers are tested through a real API server: the "rejects invalid
  specs" tables in `internal/controller` and `webhook_test.go`.
