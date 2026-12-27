# pgtenant-operator

A Kubernetes operator, written in Go, that provisions databases, roles and grants on an existing PostgreSQL server from custom resources. It rotates credentials without an invalid-password window and repairs changes made by hand in PostgreSQL. It never creates or configures the server itself.

**How it compares.** CloudNativePG and zalando/postgres-operator create and operate PostgreSQL clusters: instances, replication, failover, backups. This operator runs no PostgreSQL. It manages tenants (databases, roles, grants, credentials) on a server that already exists, for example a managed or shared instance.

## What it does

- **CRDs.** `PostgresServer` (host, port, `sslMode`, Secret with the admin credentials), `Database`, `DatabaseRole`, in `pgtenant.dev/v1alpha1`.
- **Reconciliation.** Every pass reads the real state with SQL (`pg_database`, `pg_roles`, `pg_auth_members`, ACLs through `aclexplode`, `pg_stat_activity`) and issues only the statements that are missing. Nothing is kept in memory between two passes.
- **Credentials.** Each `DatabaseRole` gets a Secret with the keys `username`, `password`, `host`, `port`, `database` and `uri`.
- **Rotation.** Two login roles (`<roleName>_a`, `<roleName>_b`) behind one `NOLOGIN` group role that holds the grants. The new password is set on the login role that is not in the Secret, then the Secret is switched. The previous login role keeps working for `spec.rotation.gracePeriod` (default 5m), then is set to `NOLOGIN`. Open sessions are not terminated. On a schedule (`spec.rotation.interval`) or on demand (annotation).
- **Drift repair.** Passwords, role attributes, memberships, database and schema privileges, privileges handed back to PUBLIC, a dropped database and a deleted Secret are put back. Each repair increments `pgtenant_drift_repairs_total{kind,type}`; each pass that repairs something emits one `DriftRepaired` event.
- **Deletion.** `deletionPolicy: Retain` (default) or `Drop`. `Drop` waits while the database has a connection, or while the role has a session or owns objects. A refusal at the first checks changes nothing; a role refused later waits with its logins closed (see Deletion under limits). `DROP DATABASE ... WITH (FORCE)` and `DROP OWNED` are never issued.
- **Validation.** CEL and schema rules in the CRDs (identifier pattern, reserved names, rotation bounds); a validating webhook refuses changes to immutable fields.
- **Status.** `Ready` and `Synced` conditions on `Database` and `DatabaseRole`, `Ready` on `PostgresServer`, all with `observedGeneration`. No secret material in status, events or logs.
- **Operations.** Leader election, per-resource exponential backoff, a 30s deadline on the work of a pass, Prometheus metrics, Helm chart, Grafana dashboard.

## Architecture

```mermaid
flowchart LR
    user["kubectl / Helm"] --> api["API server<br/>CRDs, validating webhook"]
    api --> op["operator<br/>3 controllers<br/>leader election, metrics"]
    op -->|"SQL: pg_database, pg_roles, ACLs"| pg[("PostgreSQL")]
    op -->|"writes"| sec["Secret"]
    sec -->|"mounted"| app["application pod"]
    app -->|"connects"| pg
```

The webhook is served by the operator pods. Only the elected leader reconciles. The operator's own metrics (`pgtenant_drift_repairs_total`, `pgtenant_credential_rotations_total`, `pgtenant_postgres_connect_failures_total`) are served next to the controller-runtime ones.

## Try it

Prerequisites: Docker (or Colima), kind, kubectl, helm, make, Go.

```sh
make demo
make demo-clean  # deletes the kind cluster
```

`make demo` creates a kind cluster if there is none, builds the operator image and loads it with `postgres:18-alpine`, then runs `hack/demo.sh`: it installs PostgreSQL and the operator with Helm, applies the sample `Database` and `DatabaseRole`, starts a client that connects with the generated Secret, changes the role by hand (`SUPERUSER`, password) and shows the repair, then forces a rotation while the client stays connected. The script exits non-zero if any connection attempt of the client fails during the rotation.

## What you see

Excerpt of a real run, complete output in [`docs/demo-output.txt`](docs/demo-output.txt). The output was captured at commit `1407b44` and not regenerated for the commits after it.

```text
==> 4/5 Manual drift: escalate the role and change its password by hand
postgres=# ALTER ROLE orders SUPERUSER; ALTER ROLE orders_a PASSWORD 'changed-by-hand';
before repair: orders superuser=true
after repair:  orders superuser=false
KIND           NAME         REASON          MESSAGE
DatabaseRole   orders-app   DriftRepaired   PostgreSQL was changed outside the operator; repaired: role, password
drift counter exposed to Prometheus:
pgtenant_drift_repairs_total{kind="DatabaseRole",type="password"} 1
pgtenant_drift_repairs_total{kind="DatabaseRole",type="role"} 1
the client during the drift (logins fail between the change and the repair, the open session does not notice):
11:25:01 FAIL psql: error: connection to server at "postgres.demo.svc" (10.96.162.54), port 5432 failed: FATAL:  password authentication failed for user "orders_a"
  ... 4 failed attempt(s) in total
11:25:08 ok   login=orders_a row=9
11:25:08 ok   login=orders_a backend_pid=153

==> 5/5 Force a credential rotation while the client is connected
Secret holds: orders_a
databaserole.pgtenant.dev/orders-app annotated
Secret holds: orders_b
REASON              MESSAGE
CredentialRotated   forced rotation: Secret "orders-db-credentials" now holds login role "orders_b"; "orders_a" stays valid for 5m0s

reconnect container around the switch:
11:26:23 ok   login=orders_a row=77
11:26:24 ok   login=orders_b row=78
connection attempts since the rotation: 74, failed: 0
session container, same connection as before the rotation:
11:26:29 ok   login=orders_a backend_pid=153
rotation counter exposed to Prometheus:
pgtenant_credential_rotations_total{trigger="forced"} 1
```

## Example

The three manifests of `config/samples/`, condensed:

```yaml
apiVersion: pgtenant.dev/v1alpha1
kind: PostgresServer
metadata: {name: main, namespace: demo}
spec:
  host: postgres.demo.svc
  port: 5432
  sslMode: disable            # the demo server has no TLS; the default is require
  adminSecretRef:
    name: postgres-admin      # keys username and password
---
apiVersion: pgtenant.dev/v1alpha1
kind: Database
metadata: {name: orders, namespace: demo}
spec:
  serverRef: {name: main}
  name: orders
  deletionPolicy: Drop        # default: Retain
---
apiVersion: pgtenant.dev/v1alpha1
kind: DatabaseRole
metadata: {name: orders-app, namespace: demo}
spec:
  serverRef: {name: main}
  databaseRef: {name: orders}
  roleName: orders            # login roles: orders_a, orders_b
  grants:
    schemas:
      - name: public
        privileges: [USAGE, CREATE]
  rotation:
    interval: 24h
    gracePeriod: 5m
  secretName: orders-db-credentials
  deletionPolicy: Drop
```

Force a rotation: `kubectl annotate databaserole <name> pgtenant.dev/rotate=$(date +%s) --overwrite`. Each new non-empty value triggers one rotation.

## Design decisions

| ADR | Decision |
| --- | --- |
| [0001](docs/adr/0001-reconcile-against-external-state.md) | Every step reads the PostgreSQL catalogs first and applies only the difference |
| [0002](docs/adr/0002-two-credential-rotation.md) | Two login roles behind one group role, rotated without an invalid-password window |
| [0003](docs/adr/0003-deletion-policy-and-finalizers.md) | `Retain` by default; `Drop` never forces out sessions or destroys tenant data |
| [0004](docs/adr/0004-passwords-as-scram-verifiers.md) | Passwords reach PostgreSQL as SCRAM-SHA-256 verifiers only |
| [0005](docs/adr/0005-validation-cel-and-webhook.md) | CEL for single-object rules, a validating webhook for immutable fields |
| [0006](docs/adr/0006-backoff-and-error-classes.md) | Three error classes decide the condition and the retry policy |

## Tested failure modes

The envtest suite (`internal/controller/*_test.go`) runs the controllers against a real API server and a real PostgreSQL started in a container. The e2e suite (`test/e2e/e2e_test.go`) runs the Helm chart on kind with two operator replicas. Test names are the exact `It` / `Entry` texts.

| Failure | What the operator does | Test that proves it |
| --- | --- | --- |
| Crash between role creation and Secret write | The next manager finds `_a` open with a password nobody received, so it issues the credential on `_b` and writes the Secret; `_a` is closed after the grace period | "converges after a crash between role creation and Secret write" (`failure_test.go`) |
| Crash in the middle of a rotation | The Secret still holds the previous credential, which still logs in; the next manager completes the rotation | "converges after a crash in the middle of a rotation, without ever invalidating the Secret" (`failure_test.go`) |
| Leader killed mid-reconcile | The standby takes the lease once it expires and finishes the work | "hands over to another replica when the leader is killed mid-reconcile" (`failure_test.go`); "converges when the leader is killed while it reconciles" (`e2e_test.go`) |
| Password changed by hand | Detects the refused login, sets the verifier again from the Secret | "repairs manual drift": "a password changed by hand" (`databaserole_controller_test.go`); "repairs manual drift and counts it" (`e2e_test.go`) |
| Role attributes changed by hand | Removes `SUPERUSER`, `CREATEDB`; restores `LOGIN` and the connection limit | "repairs manual drift": "a privilege escalation on the group role", "a login role locked by hand" (`databaserole_controller_test.go`) |
| Membership removed, login role dropped | Grants the group again, recreates the login role | "repairs manual drift": "a login role removed from its group", "a login role dropped by hand" (`databaserole_controller_test.go`) |
| Role added to another role by hand | Revokes the extra membership | "repairs manual drift": "a login role added to a predefined role", "the group role added to a predefined role" (`databaserole_controller_test.go`) |
| Privileges changed by hand | Grants what is missing, revokes what is extra | "repairs manual drift": "a revoked CONNECT privilege", "an extra database privilege", "a revoked schema privilege" (`databaserole_controller_test.go`); "revokes a privilege handed back to PUBLIC" (`database_controller_test.go`) |
| Database dropped by hand | Recreates it and counts the repair | "recreates a database dropped by hand and counts the repair" (`database_controller_test.go`) |
| Secret deleted | Recreates it on the other login role; the lost credential keeps its grace period | "recreates a deleted Secret on the other login role, keeping the lost credential valid" (`databaserole_controller_test.go`) |
| Secret deleted during the grace period of a rotation | Recreates it on the older login role; the lost credential keeps its grace period | "rebuilds a Secret deleted during the grace period on the older login role, keeping the lost credential valid" (`rotation_test.go`) |
| Rotation with a connected client | Open session untouched; old credential valid for the grace period, refused after it | "keeps a connected client working through a forced rotation" (`rotation_test.go`); "rotates the credential while a client stays connected" (`e2e_test.go`) |
| Second forced rotation during the grace period of the first | Postponed to the end of the grace period, with one `RotationDeferred` event per request; both credentials keep working | "postpones a second forced rotation until the grace period of the first is over" (`rotation_test.go`) |
| A statement never returns (lock held by another session) | The pass is cut after its deadline, reason `ServerUnreachable`, message "the pass did not finish within ..."; other resources are still reconciled | "gives up on a statement that hangs, without holding up the other resources" (`databaserole_controller_test.go`) |
| PostgreSQL unreachable | `Synced=False`, `Ready=Unknown`, reason `ServerUnreachable`; exponential backoff; Secret left alone; recovers | "backs off while PostgreSQL is unreachable and recovers when it returns" (`failure_test.go`); "backs off while PostgreSQL is down and recovers when it is back" (`e2e_test.go`) |
| Database deleted with `Drop` while in use | Not dropped; reason `ActiveConnections`; dropped once the sessions are closed | "refuses to drop a database with active connections and says why" (`database_controller_test.go`); "refuses to drop a database in use, then drops it once free" (`e2e_test.go`) |
| Role deleted with `Drop` while it has a session or owns objects | Nothing is revoked or dropped, the credential still works; reason `ActiveConnections` or `RoleOwnsObjects` | "drops the roles with deletionPolicy Drop, but not while a session is open", "does not drop a role that owns tenant data, and says why" (`databaserole_controller_test.go`) |
| Role deleted with `Drop` while a login role owns objects | Nothing is revoked or dropped; reason `RoleOwnsObjects` | "does not drop while a login role owns objects, and revokes nothing" (`databaserole_controller_test.go`) |
| Role deleted with `Drop` while it holds privileges the operator did not grant | Waits with reason `RoleOwnsObjects`, logins already closed; dropped once they are revoked | "waits, with its logins closed, while the role holds privileges the operator did not grant" (`databaserole_controller_test.go`) |
| Session opened while a role is being dropped | Logins are closed before the session count that allows the drop | "closes logins before the session count that allows a drop" (`databaserole_controller_test.go`), which tests the SQL step, not a forced race |
| Two objects claim the same database or role name | The older one keeps it; the other reports `NameConflict` / `RoleNameConflict`, drops nothing when deleted and is released without contacting PostgreSQL | "refuses a second Database for the same database, and does not let it drop the first one's" (`database_controller_test.go`); "refuses a roleName that overlaps the login roles of another DatabaseRole" (`databaserole_controller_test.go`); "releases a DatabaseRole refused for a name conflict while PostgreSQL is unreachable" (`failure_test.go`) |
| Admin Secret missing | `Synced=False`, reason `AdminSecretError`, retried every 10s; syncs once the Secret exists | "waits for an admin Secret that does not exist yet" (`database_controller_test.go`) |
| Wrong `sslMode` | `Ready=False`, reason `TLSError`, no backoff as for an outage | "reports a TLS failure as a configuration error, not as an outage" (`database_controller_test.go`) |
| Tenant creates its own schema | Its owner privileges are not treated as extra grants | "leaves schemas created by the tenant alone" (`databaserole_controller_test.go`) |
| `roleName` equal to the operator's admin role | Refused, reason `RoleNameConflict`; the admin role is not altered, and the object is released when deleted, also with `Drop` | "refuses a roleName that collides with the operator's own admin role" (`databaserole_controller_test.go`) |
| Target Secret exists and is not owned | Left untouched; reason `SecretConflict` | "does not overwrite a Secret it does not own" (`databaserole_controller_test.go`) |
| Secret material leaking | Passwords appear only in the Secret | "never writes a password to status, events or logs" (`rotation_test.go`) |
| Invalid or immutable change | Refused at admission | "rejects invalid specs with CEL and schema rules" (`database_controller_test.go`, `databaserole_controller_test.go`); `internal/webhook/v1alpha1/webhook_test.go`; "rejects invalid and immutable changes at admission" (`e2e_test.go`) |

## Scope and limits

Personal project. Tested with envtest and on kind only. In my mission I made small changes to a team's operators; I did not write them. This repository is where I wrote one end to end.

Never run in production. One API version, `v1alpha1`; no CRD version upgrade has been exercised.

**Trust model**

- No ownership marker in PostgreSQL. A database or role that already exists with the requested name is adopted and brought in line with the spec. Whoever may create a `Database` or a `DatabaseRole` can therefore take over any existing database or role of the server, except the system databases, names starting with `pg_` and the operator's admin role.
- Two objects claiming the same name are refused only within one namespace and one `PostgresServer` object. Two namespaces or two `PostgresServer` objects pointing at the same server are not detected.
- References are same-namespace only: `serverRef`, `databaseRef`, and the admin Secret of a `PostgresServer`.
- The operator caches every Secret of the cluster and its ClusterRole can read, create and update all of them; it is not restricted to chosen namespaces.
- Metrics are served over plain HTTP without authentication (`--metrics-secure=false` in the chart).

**PostgreSQL**

- Tested only with a superuser admin role, on PostgreSQL 18 (`postgres:18-alpine`). With a less privileged admin, a `GRANT` or `REVOKE` that PostgreSQL answers with a warning would be taken for a success.
- Grants stop at database level (`CONNECT` always, `CREATE`, `TEMPORARY`) and schema level (`USAGE`, `CREATE`). No table-level grants, no default privileges. Schemas must already exist.
- Memberships are repaired in one direction: a tenant role added to another role is removed from it; another role added to a tenant's group role is not detected.
- TLS is limited to `sslMode`; there is no field for a CA certificate or a client certificate. `verify-ca` and `verify-full` therefore check the server certificate against the trust store of the operator image, which works only for a publicly trusted CA; not tested.
- A server without TLS is recognised by the text of the driver's error ("server refused TLS connection", `IsTLSFailure` in `internal/postgres/conn.go`); pgx has no typed error for it. The unit test builds that text itself, so it would not notice a pgx release that rewords it; the envtest case "reports a TLS failure as a configuration error, not as an outage" would. With a different wording the failure is reported as `ServerUnreachable` instead of `TLSError`.
- A server that refuses the operator's login as the tenant role (`pg_hba.conf`) is reported as `LoginRejected`; that path has a unit test of the error classification only.
- Database connections held by autovacuum workers are not counted as active; this filter has no test.

**Deletion**

- A `Drop` of a `DatabaseRole` can also be refused after its first changes: the login roles are closed just before the drop, and the operator's grants are revoked. If a session slipped in at that moment, or if the role still holds privileges the operator did not grant, the object waits in that state, with the reason in its condition.
- Deleting a whole namespace can remove the `PostgresServer` or its admin Secret before the objects that need them for `Drop`; they then wait on `ServerNotFound` or `AdminSecretError` and must be released by hand (remove the finalizer).

**Timing and scale**

- Drift in PostgreSQL is found at the resync interval (`--resync-interval`, default 1m), not instantly. A deleted Secret is the exception: it is watched.
- While PostgreSQL is down, retries back off up to 5m per resource, so recovery can be noticed up to 5m late.
- A rotation forced during the grace period of the previous one is postponed to its end.
- The work of a pass is cut after 30s and retried with backoff, reported as `ServerUnreachable` with the message "the pass did not finish within 30s". The deadline covers the PostgreSQL statements and the Kubernetes API calls made between them, so that reason is also reported when the API server was the slow part. A pass cut this way is counted in `pgtenant_postgres_connect_failures_total` only if it was cut while opening a connection. The deadline is not configurable: a statement that legitimately needs longer never completes, and each retry can hold the worker for another 30s.
- The name conflict check lists every object of the kind in the namespace at every pass, from the informer cache: a resync round over n objects of one namespace compares n² pairs. Not measured.
- One worker per controller and no connection pool. Connections are opened per pass and closed at the end: one for a `Database`, up to three for a `DatabaseRole`, including one login with the tenant credential to detect password drift. Not measured beyond a handful of objects.

**Packaging**

- The webhook certificate is generated by Helm at install time (`webhook.certificateValidityDays`, default 3650) and kept on upgrade. No cert-manager integration, no automatic renewal; a renderer without cluster access (`helm template`, some GitOps tools) generates a new certificate at every render. With `failurePolicy: Fail`, updates of `Database` and `DatabaseRole` are refused while the webhook is unreachable.
- The chart ships the CRDs in `crds/`; Helm installs them once and does not upgrade them.

**Not verified**

- The CI workflow is written and checked with actionlint but has not run on GitHub yet.
- `make docker-buildx` (arm64 + amd64) has not completed here: the arm64 image is the one built and tested, the amd64 half was stopped for lack of disk space.
- The Grafana dashboard (`config/grafana/pgtenant-operator.json`) was validated as JSON but not loaded into a Grafana instance.

## Development

| Target | What it does |
| --- | --- |
| `make test` | Generate, `go fmt`, `go vet`, golangci-lint, `helm lint`, then the unit and envtest suites. Starts PostgreSQL in a container, so Docker must be running. First CI job. |
| `make test-e2e` | End-to-end suite on a kind cluster, which is kept afterwards. Second CI job. |
| `make demo` | The scenario of `hack/demo.sh` on kind. |
| `make demo-clean` | Deletes the kind cluster. |
| `make docker-buildx` | Multi-arch image (`linux/arm64,linux/amd64`) to an OCI archive in `dist/`; `PUSH=true` pushes it to `IMG`. |
| `make chart-sync` | Copies the generated CRDs, RBAC rules and dashboard into the Helm chart. |
| `make verify-generated` | Fails if generated files are not committed. |

Versions used:

- Go 1.27.5 toolchain (`go.mod`: go 1.26, image built with `golang:1.26`)
- Kubebuilder 4.16.0, controller-runtime v0.25.3, k8s.io/* v0.37.0, controller-gen v0.22.0
- envtest Kubernetes 1.37.0
- kind v0.33.0 with node image `kindest/node:v1.37.0`
- Helm v4.3.3, kubectl v1.38.0
- golangci-lint 2.16.0
- pgx v5.14.1
- PostgreSQL 18 (`postgres:18-alpine`)
- Docker via Colima on an Apple M1

## License

Apache-2.0, see [LICENSE](LICENSE).
