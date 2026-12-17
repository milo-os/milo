#!/usr/bin/env bash
# Moves a Milo in a local kind cluster from etcd to CockroachDB and back with
# `milo cutover`, and checks each move. See README.md.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
work=$repo/bin/storage-cutover
cluster=${CUTOVER_KIND_CLUSTER:-storage-cutover}
kubeconfig=$work/kubeconfig
dsn="postgresql://root@cockroachdb:26257/defaultdb?sslmode=disable"

kubectl() { command kubectl --kubeconfig "$kubeconfig" --context "kind-$cluster" "$@"; }
k() { kubectl -n milo "$@"; }
fail() { echo "FAIL: $*" >&2; exit 1; }
step() { echo "== $*"; }
now() { date -u +%H:%M:%S; }

build_image() {
  step "build the image"
  mkdir -p "$work"
  (cd "$repo" && GOOS=linux GOARCH="$(go env GOARCH)" CGO_ENABLED=0 go build -o "$work/milo" ./cmd/milo)
  (cd "$repo" && GOOS=linux GOARCH="$(go env GOARCH)" CGO_ENABLED=0 go build -o "$work/leader" ./test/storage-cutover/leader)
  printf 'FROM gcr.io/distroless/static\nCOPY milo leader /\nENTRYPOINT ["/milo"]\n' > "$work/Dockerfile"
  docker build -q -t milo:cutover "$work" >/dev/null
}

start_cluster() {
  step "start the kind cluster $cluster"
  if ! kind get clusters 2>/dev/null | grep -qx "$cluster"; then
    rm -rf "$work/certs"
    kind create cluster --name "$cluster" --kubeconfig "$kubeconfig" --wait 120s
  fi
  kind export kubeconfig --name "$cluster" --kubeconfig "$kubeconfig" >/dev/null
  kind load docker-image milo:cutover --name "$cluster" >/dev/null
}

# A rerun keeps the certificates the running servers use.
make_certs() {
  [ -f "$work/certs/serving.crt" ] && return
  mkdir -p "$work/certs"
  openssl genrsa -out "$work/certs/sa.key" 2048 2>/dev/null
  openssl req -x509 -newkey rsa:2048 -nodes -days 7 -subj /CN=milo-apiserver.milo.svc \
    -addext subjectAltName=DNS:milo-apiserver.milo.svc,DNS:milo-apiserver.milo.svc.cluster.local \
    -keyout "$work/certs/serving.key" -out "$work/certs/serving.crt" 2>/dev/null
  echo "admin-token,admin,admin,system:masters" > "$work/certs/tokens.csv"
  echo admin-token > "$work/certs/token"
  # The cutover Job reads the servers' metrics with a client certificate, as
  # production's scraper does.
  openssl req -x509 -newkey rsa:2048 -nodes -days 7 -subj /CN=test-client-ca \
    -keyout "$work/certs/client-ca.key" -out "$work/certs/client-ca.crt" 2>/dev/null
  openssl req -newkey rsa:2048 -nodes -subj "/O=system:masters/CN=cutover" \
    -keyout "$work/certs/cutover.key" -out "$work/cutover.csr" 2>/dev/null
  openssl x509 -req -in "$work/cutover.csr" -CA "$work/certs/client-ca.crt" -CAkey "$work/certs/client-ca.key" \
    -CAcreateserial -days 7 -out "$work/certs/cutover.crt" 2>/dev/null
}

deploy() {
  step "deploy etcd, CockroachDB and Milo"
  kubectl apply -f "$repo/config/crd/bases/infrastructure/infrastructure.miloapis.com_storagemigrations.yaml" >/dev/null
  kubectl wait --for=condition=Established crd/storagemigrations.infrastructure.miloapis.com >/dev/null
  kubectl create namespace milo --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  k create secret generic milo-certs --from-file="$work/certs" --dry-run=client -o yaml | k apply -f - >/dev/null
  # A rerun keeps the move the cluster is in. Applying the manifests again
  # would put the Service selector and replicas back on etcd.
  k get storagemigration m >/dev/null 2>&1 && return
  # Servers on etcd need a mode before they serve.
  storage_migration Etcd CockroachDB 100000 '[ReadOnly]'
  start_job
  kubectl apply -f "$here/manifests.yaml" >/dev/null
  k wait --for=condition=Complete job/cockroachdb-schema --timeout=180s >/dev/null
  k rollout status deployment/milo-etcd --timeout=180s >/dev/null
  k wait --for=condition=Ready pod/probe --timeout=120s >/dev/null
  wait_leading
  label_crd_like_flux organizations.resourcemanager.miloapis.com
}

# label_crd_like_flux NAME adds the labels Flux puts on the CRDs it applies to
# Milo in production, so a CRD differs from the copy embedded in Milo.
label_crd_like_flux() {
  k exec probe -- sh -c 'curl -sf -o /dev/null --cacert /certs/serving.crt -H "Authorization: Bearer $(cat /certs/token)" \
    -X PATCH -H "Content-Type: application/merge-patch+json" \
    -d "{\"metadata\": {\"labels\": {\"kustomize.toolkit.fluxcd.io/name\": \"milo-crds\", \"kustomize.toolkit.fluxcd.io/namespace\": \"flux-system\"}}}" \
    "https://milo-apiserver.milo.svc:6443/apis/apiextensions.k8s.io/v1/customresourcedefinitions/$0"' "$1" ||
    fail "couldn't label the CRD $1"
}

# storage_migration SOURCE DESTINATION BUFFER GATES replaces the
# StorageMigration, under the name the servers follow. Each storage type's
# servers are the Deployment milo-<type>.
storage_migration() {
  local from to
  from=milo-$(echo "$1" | tr '[:upper:]' '[:lower:]')
  to=milo-$(echo "$2" | tr '[:upper:]' '[:lower:]')
  k delete storagemigration m --ignore-not-found >/dev/null
  k apply -f - >/dev/null <<EOF
apiVersion: infrastructure.miloapis.com/v1alpha1
kind: StorageMigration
metadata: {name: m, namespace: milo}
spec:
  source: {type: $1, deploymentRef: {name: $from}}
  destination: {type: $2, deploymentRef: {name: $to}}
  serviceRefs: [{name: milo-apiserver}, {name: milo-apiserver-passthrough}]
  revisionBuffer: $3
  gates: $4
  etcdBackup: {namespace: etcd-system, cronJobName: etcd-backup, maxAge: 1h}
EOF
}

start_job() {
  k delete job cutover --ignore-not-found --wait >/dev/null
  k apply -f "$here/job.yaml" >/dev/null
}

# set_gates GATES replaces the StorageMigration's gates, as a JSON list.
set_gates() { k patch storagemigration m --type=merge -p "{\"spec\": {\"gates\": $1}}" >/dev/null; }

condition() { k get storagemigration m -o jsonpath="{.status.conditions[?(@.type==\"$1\")].status}"; }

# wait_condition TYPE STATUS [SECONDS]
wait_condition() {
  for _ in $(seq "${3:-300}"); do [ "$(condition "$1")" = "$2" ] && return; sleep 1; done
  k get storagemigration m -o yaml >&2
  fail "condition $1 never became $2"
}

# run_milo NAME ARGS... runs `milo ARGS` in a pod to completion and prints its
# last log line.
run_milo() {
  local name=$1; shift
  k delete pod "$name" --ignore-not-found --wait >/dev/null
  k run "$name" --image=milo:cutover --image-pull-policy=Never --restart=Never -- "$@" >/dev/null
  k wait --for=jsonpath='{.status.phase}'=Succeeded "pod/$name" --timeout=180s >/dev/null || fail "milo $1 $2 failed"
  echo "  $(k logs "$name" | tail -1)"
}

# Every move needs a recent etcd backup, as in production.
backup() {
  kubectl -n etcd-system delete job manual-backup --ignore-not-found --wait >/dev/null
  kubectl -n etcd-system create job manual-backup --from=cronjob/etcd-backup >/dev/null
  kubectl -n etcd-system wait --for=condition=Complete job/manual-backup --timeout=120s >/dev/null
}

leader_restarts() { k get pod leader -o jsonpath='{.status.containerStatuses[0].restartCount}'; }

# wait_leading waits until the leader pod holds its Lease.
wait_leading() {
  for _ in $(seq 60); do k logs leader 2>/dev/null | grep -q 'started leading' && return; sleep 1; done
  fail "the leader pod never started leading"
}

# start_move SOURCE DESTINATION BUFFER GATES starts a move and waits for its
# Preflight. It sets move_start, the time the move leaves its first gate, and
# restarts, the leader pod's restarts so far.
start_move() {
  backup
  restarts=$(leader_restarts)
  storage_migration "$@"
  start_job
  wait_condition Preflight True 120
  move_start=$(now)
}

# finish_move CONDITION SERVERS NAME waits for the Job and the CONDITION, then
# checks both Services select the SERVERS Deployment's servers and have
# endpoints, writes resume, no probe read failed since move_start, the
# probe's Lease went less than renew_deadline seconds without a renewal, and
# the leader pod kept its Lease. It keeps the probe log as probe-NAME.log.
finish_move() {
  k wait --for=condition=Complete job/cutover --timeout=300s >/dev/null || fail "the cutover Job did not complete"
  wait_condition "$1" True 30

  local want; want=$(k get deployment "$2" -o jsonpath='{.spec.selector.matchLabels}')
  for svc in milo-apiserver milo-apiserver-passthrough; do
    local selected; selected=$(k get service "$svc" -o jsonpath='{.spec.selector}')
    [ "$selected" = "$want" ] || fail "Service $svc selects $selected, not $2's servers $want"
  done
  [ -n "$(k get endpointslices -l kubernetes.io/service-name=milo-apiserver-passthrough -o jsonpath='{.items[*].endpoints[*].addresses}')" ] ||
    fail "Service milo-apiserver-passthrough has no endpoints"

  sleep 3
  k logs probe --tail=3 | grep -q 'write=201' || fail "the probe's writes aren't accepted"

  local log=$work/probe-$3.log
  k logs probe | awk -v since="$move_start" '$1 >= since' > "$log"
  awk '!/read=200/ {failed++}
    /write=429/ && !paused {paused = $1}
    paused && !resumed && /write=201/ {resumed = $1}
    END {printf "  %d probe rounds, %d failed reads, writes paused from %s to %s\n",
      NR, failed, paused ? paused : "never", resumed ? resumed : "?"}' "$log"
  grep -q 'write=429' "$log" || fail "the probe's writes were never held"
  local failed; failed=$(grep -v 'read=200' "$log" | head -3 | tr '\n' ' ' || true)
  [ -z "$failed" ] || fail "reads failed during the move: $failed"
  # The gaps count from the move's start to the log's last round, so a renewal
  # missing at either end counts too.
  local gap; gap=$(awk -v since="$move_start" 'function secs(t) { split(t, p, ":"); return p[1] * 3600 + p[2] * 60 + p[3] }
    BEGIN { last = secs(since) }
    /lease=200/ { if (secs($1) - last > gap) gap = secs($1) - last; last = secs($1); renewals++ }
    { end = secs($1) }
    END { if (end - last > gap) gap = end - last; print (renewals < 2 ? 9999 : gap + 0) }' "$log")
  [ "$gap" != 9999 ] || fail "the probe renewed its Lease fewer than twice during the move"
  echo "  the Lease went at most ${gap}s without a renewal"
  [ "$gap" -lt "$renew_deadline" ] || fail "the Lease went ${gap}s without a renewal, past leader election's ${renew_deadline}s deadline"
  [ "$(leader_restarts)" = "$restarts" ] ||
    fail "the leader pod lost its Lease during the move: $(k logs leader --previous 2>/dev/null | tail -3 | tr '\n' ' ')"
  echo "  the leader pod kept its Lease"
}

# renew_deadline is leader election's default renew deadline, in seconds.
renew_deadline=10

# lease_request METHOD PATH [BODY] sends a request for the Leases in the
# default namespace through the Service, and prints its status.
lease_request() {
  k exec probe -- sh -c 'curl -s -o /dev/null -w "%{http_code}" --cacert /certs/serving.crt -H "Authorization: Bearer $(cat /certs/token)" \
    -X "$0" -H "Content-Type: application/json" ${2:+-d "$2"} "https://milo-apiserver.milo.svc:6443/apis/coordination.k8s.io/v1/namespaces/default/leases$1"' "$@"
}

# create_lease_while_frozen NAME waits at the Switch gate, where writes other
# than to Leases are held, creates the Lease NAME, and lifts the gate.
create_lease_while_frozen() {
  wait_condition Start True
  [ "$(lease_request POST "" "{\"metadata\": {\"name\": \"$1\"}}")" = 201 ] || fail "couldn't create the Lease $1 while writes were held"
  set_gates "$2"
}

# compact_etcd compacts etcd's history up to its current revision, past the
# freeze, as the source's servers do every five minutes while a gate holds a
# move.
compact_etcd() {
  local rev; rev=$(k exec deploy/etcd -- etcdctl endpoint status -w json | grep -o '"revision":[0-9]*' | cut -d: -f2)
  [ -n "$rev" ] || fail "couldn't read etcd's revision"
  k exec deploy/etcd -- etcdctl compact "$rev" >/dev/null || fail "couldn't compact etcd at $rev"
  echo "  compacted etcd at revision $rev"
}

# require_lease NAME checks the Lease NAME exists.
require_lease() {
  [ "$(lease_request GET "/$1")" = 200 ] || fail "the Lease $1, created while writes were held, is gone after the move"
}

forward() {
  step "move from etcd to CockroachDB, creating a Lease while writes are held, and compacting etcd at the Switch gate"
  start_move Etcd CockroachDB 100000 '[ReadOnly, Switch]'
  set_gates '["Switch"]'
  wait_condition Start True
  compact_etcd
  local lease; lease=frozen-$(date +%s)
  create_lease_while_frozen "$lease" '[]'
  finish_move Ready milo-cockroachdb forward
  require_lease "$lease"
}

back() {
  step "pre-raise etcd's revision, then move back to etcd behind a Finish gate, creating a Lease while writes are held"
  run_milo raise cutover raise-revision --etcd-servers=http://etcd:2379 --etcd-prefix=/datum-core \
    "--cockroachdb-dsn=$dsn" --margin=60000
  start_move CockroachDB Etcd 50000 '[ReadOnly, Switch, Finish]'
  set_gates '["Switch", "Finish"]'
  local lease; lease=frozen-$(date +%s)
  create_lease_while_frozen "$lease" '["Finish"]'
  wait_condition AllowWrites True
  [ "$(k get job cutover -o jsonpath='{.status.active}')" = 1 ] || fail "the Job didn't wait at the Finish gate"
  set_gates '[]'
  finish_move Ready milo-etcd back
  require_lease "$lease"
  require_cockroachdb_empty
}

# require_cockroachdb_empty checks the move back's Finish emptied CockroachDB.
require_cockroachdb_empty() {
  local rows; rows=$(k exec deploy/cockroachdb -- ./cockroach sql --insecure --format=csv \
    -e 'SELECT (SELECT count(*) FROM defaultdb.objects) + (SELECT count(*) FROM defaultdb.storage_migration WHERE revision_before_first_write IS NOT NULL) + (SELECT count(*) FROM defaultdb.etcd_import_revision_floor)' | tail -1)
  [ "$rows" = 0 ] || fail "CockroachDB still holds $rows rows after the move back"
  echo "  $(condition_message Finish)"
}

condition_message() { k get storagemigration m -o jsonpath="{.status.conditions[?(@.type==\"$1\")].message}"; }

abort() {
  step "move from etcd to CockroachDB, and abort it at the Switch gate"
  start_move Etcd CockroachDB 100000 '[ReadOnly, Switch]'
  set_gates '["Switch"]'
  wait_condition Start True
  k patch storagemigration m --type=merge -p '{"spec": {"abort": true}}' >/dev/null
  finish_move Aborted milo-etcd abort
  [ "$(k get deployment milo-cockroachdb -o jsonpath='{.spec.replicas}')" = 0 ] || fail "the destination still has servers"
}

main() {
  for tool in go docker kind kubectl openssl; do type -P "$tool" >/dev/null || fail "the test needs $tool"; done
  build_image
  start_cluster
  make_certs
  deploy
  case "${1:-all}" in
    all) forward; back; abort; forward; back ;;
    forward | back | abort) "$1" ;;
    *) fail "unknown scenario $1; use all, forward, back or abort" ;;
  esac
  echo "PASS. The cluster stays up: kind delete cluster --name $cluster"
}

main "$@"
