# Architecture decision records

| ADR | Decision |
| --- | --- |
| [0001](0001-reconcile-against-external-state.md) | Every step reads the PostgreSQL catalogs first and applies only the difference |
| [0002](0002-two-credential-rotation.md) | Two login roles behind one group role, rotated without an invalid-password window |
| [0003](0003-deletion-policy-and-finalizers.md) | `Retain` by default; `Drop` never forces out sessions or destroys tenant data |
| [0004](0004-passwords-as-scram-verifiers.md) | Passwords reach PostgreSQL as SCRAM-SHA-256 verifiers only |
| [0005](0005-validation-cel-and-webhook.md) | CEL for single-object rules, a validating webhook for immutable fields |
| [0006](0006-backoff-and-error-classes.md) | Three error classes decide the condition and the retry policy |
