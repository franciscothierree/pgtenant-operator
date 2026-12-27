#!/usr/bin/env bash
# The scenario behind `make demo`. It expects a kind cluster with the operator
# and PostgreSQL images already loaded (the Makefile does that) and then:
#   1. installs PostgreSQL and the operator with Helm
#   2. applies a Database and a DatabaseRole
#   3. runs a client that connects with the generated Secret
#   4. changes PostgreSQL by hand and shows the operator repairing it
#   5. forces a credential rotation while the client stays connected
set -euo pipefail
cd "$(dirname "$0")/.."

KIND_CLUSTER="${KIND_CLUSTER:-pgtenant}"
IMG="${IMG:-pgtenant-operator:dev}"
OPERATOR_NAMESPACE="${OPERATOR_NAMESPACE:-pgtenant-system}"
NS=demo
K="kubectl --context kind-${KIND_CLUSTER}"
H="helm --kube-context kind-${KIND_CLUSTER}"

step() { printf '\n\033[1m==> %s\033[0m\n' "$*"; }
# run prints a command, then executes it.
run() { printf '$ %s\n' "$*"; "$@"; }
# psql_admin runs SQL as the PostgreSQL superuser, inside the server pod.
psql_admin() { $K exec -n "$NS" postgres-0 -- psql -U postgres -At -c "$1"; }
# sql prints a statement the way psql would show it, then runs it.
sql() { printf 'postgres=# %s;\n' "$1"; psql_admin "$1"; }
# wait_for retries a command until it succeeds: wait_for <seconds> <description> <command...>
wait_for() {
  local timeout=$1 what=$2; shift 2
  local deadline=$((SECONDS + timeout))
  until "$@" > /dev/null 2>&1; do
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "timed out after ${timeout}s waiting for: ${what}" >&2
      exit 1
    fi
    sleep 2
  done
}
operator_metrics() {
  $K get --raw "/api/v1/namespaces/${OPERATOR_NAMESPACE}/services/pgtenant-operator-metrics:metrics/proxy/metrics"
}
secret_username() {
  $K get secret orders-db-credentials -n "$NS" -o jsonpath='{.data.username}' | base64 -d
}
client_logs() { $K logs -n "$NS" deploy/orders-client -c "$1" --since-time="$2"; }

step "1/5 Install PostgreSQL (the server that 'already exists') and the operator with Helm"
# The admin password is generated here and never written to the repository.
# It is kept across re-runs: the data volume remembers the first one. Only a
# Secret that does not exist leads to a new password; any other failure to
# read it stops the script, since a new password would not match the volume.
if existing="$($K get secret postgres-admin -n "$NS" -o jsonpath='{.data.password}' 2>&1)"; then
  admin_password="$(printf '%s' "$existing" | base64 -d)"
elif printf '%s' "$existing" | grep -q 'NotFound'; then
  admin_password="$(openssl rand -hex 16)"
else
  echo "cannot read Secret postgres-admin in namespace ${NS}: ${existing}" >&2
  exit 1
fi
$H upgrade --install postgres hack/charts/postgres --namespace "$NS" --create-namespace \
  --set adminPassword="$admin_password" --wait --timeout 180s > /dev/null
echo "helm release 'postgres' installed in namespace ${NS}"
$H upgrade --install pgtenant-operator charts/pgtenant-operator --namespace "$OPERATOR_NAMESPACE" --create-namespace \
  --set image.repository="${IMG%:*}" --set image.tag="${IMG##*:}" \
  --set resyncInterval=10s --wait --timeout 180s > /dev/null
echo "helm release 'pgtenant-operator' installed in namespace ${OPERATOR_NAMESPACE} (resync every 10s for the demo)"
run $K get pods -n "$OPERATOR_NAMESPACE"

step "2/5 Declare a database and a tenant role"
run $K apply -f config/samples/pgtenant_v1alpha1_postgresserver.yaml \
  -f config/samples/pgtenant_v1alpha1_database.yaml \
  -f config/samples/pgtenant_v1alpha1_databaserole.yaml
$K wait -n "$NS" --for=condition=Synced database/orders databaserole/orders-app --timeout=120s > /dev/null
run $K get postgresservers,databases,databaseroles -n "$NS"
echo
echo "What the operator created in PostgreSQL:"
psql_admin "SELECT rolname || '  login=' || rolcanlogin FROM pg_roles WHERE rolname LIKE 'orders%' ORDER BY 1"
echo "Keys of the generated Secret (values not shown):"
$K get secret orders-db-credentials -n "$NS" -o go-template='{{range $k, $v := .data}}  {{$k}}{{"\n"}}{{end}}'

step "3/5 A client connects with the generated Secret"
run $K apply -f config/samples/client.yaml
$K rollout status -n "$NS" deploy/orders-client --timeout=120s > /dev/null
wait_for 60 "the client to write its first row" sh -c "$K logs -n $NS deploy/orders-client -c reconnect | grep -q ' ok '"
sleep 4
echo "reconnect container (a new connection every second):"
$K logs -n "$NS" deploy/orders-client -c reconnect --tail=3
echo "session container (one long-lived connection):"
$K logs -n "$NS" deploy/orders-client -c session --tail=2

step "4/5 Manual drift: escalate the role and change its password by hand"
drift_start="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
active="$(secret_username)"
# One psql call, so that the state shown is the one right after the change.
drift="ALTER ROLE orders SUPERUSER; ALTER ROLE ${active} PASSWORD 'changed-by-hand'"
printf 'postgres=# %s;\n' "$drift"
echo "before repair: $(psql_admin "$drift; SELECT 'orders superuser=' || rolsuper FROM pg_roles WHERE rolname = 'orders'" | tail -1)"
wait_for 60 "the operator to repair the drift" sh -c \
  "[ \"\$($K exec -n $NS postgres-0 -- psql -U postgres -At -c \"SELECT rolsuper FROM pg_roles WHERE rolname = 'orders'\")\" = f ] && $K exec -n $NS postgres-0 -- psql \"\$($K get secret orders-db-credentials -n $NS -o jsonpath='{.data.uri}' | base64 -d)\" -c 'SELECT 1'"
echo "after repair:  $(psql_admin "SELECT 'orders superuser=' || rolsuper FROM pg_roles WHERE rolname = 'orders'")"
run $K get events -n "$NS" --field-selector reason=DriftRepaired \
  -o custom-columns=KIND:.involvedObject.kind,NAME:.involvedObject.name,REASON:.reason,MESSAGE:.message
echo "drift counter exposed to Prometheus:"
operator_metrics | grep '^pgtenant_drift_repairs_total'
sleep 3
echo "the client during the drift (logins fail between the change and the repair, the open session does not notice):"
client_logs reconnect "$drift_start" | awk '/FAIL/ { fails++; if (fails == 1) print; next } { last = $0 } END { printf "  ... %d failed attempt(s) in total\n", fails; print last }'
client_logs session "$drift_start" | tail -1

step "5/5 Force a credential rotation while the client is connected"
rotation_start="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
before_rotation="$(secret_username)"
echo "Secret holds: ${before_rotation}"
run $K annotate databaserole orders-app -n "$NS" "pgtenant.dev/rotate=$(date +%s)" --overwrite
wait_for 360 "the Secret to switch to the other login role (postponed if a rotation ran in the last 5 minutes)" sh -c "[ \"\$($K get secret orders-db-credentials -n $NS -o jsonpath='{.data.username}' | base64 -d)\" != ${before_rotation} ]"
after_rotation="$(secret_username)"
echo "Secret holds: ${after_rotation}"
run $K get databaserole orders-app -n "$NS"
run $K get events -n "$NS" --field-selector reason=CredentialRotated -o custom-columns=REASON:.reason,MESSAGE:.message
echo
echo "Waiting for the kubelet to refresh the Secret mounted in the client pod (this can take a minute or two)..."
wait_for 240 "the client to log in as ${after_rotation}" sh -c \
  "$K logs -n $NS deploy/orders-client -c reconnect --since-time=$rotation_start | grep -q 'login=${after_rotation} '"
sleep 3
echo "reconnect container around the switch:"
client_logs reconnect "$rotation_start" | grep -B2 -A2 -m1 "login=${after_rotation} "
failures="$(client_logs reconnect "$rotation_start" | grep -c FAIL || true)"
attempts="$(client_logs reconnect "$rotation_start" | wc -l | tr -d ' ')"
echo "connection attempts since the rotation: ${attempts}, failed: ${failures}"
echo "session container, same connection as before the rotation:"
client_logs session "$rotation_start" | tail -2
echo "rotation counter exposed to Prometheus:"
operator_metrics | grep '^pgtenant_credential_rotations_total'
if [ "$failures" != 0 ]; then
  echo "the client failed ${failures} time(s) during the rotation" >&2
  exit 1
fi

step "Done"
cat <<TXT
The cluster is still running. Things to try:
  kubectl --context kind-${KIND_CLUSTER} get databases,databaseroles -n ${NS}
  kubectl --context kind-${KIND_CLUSTER} delete database orders -n ${NS}   # refused while the client is connected
Clean up with: make demo-clean
TXT
