#!/usr/bin/env bash

# Copyright 2026 The Kanister Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Shows backups with job pods on a new kind cluster. Each scene checks its own
# results and stops the script if one is wrong. See README.md.

set -o errexit
set -o nounset
set -o pipefail

cd "$(dirname "${BASH_SOURCE[0]}")"

CLUSTER="${CLUSTER:-kanister-demo}"
KUBE_VERSION="${KUBE_VERSION:-v1.37.0}"
# With CLUSTER=none, the demo uses the current cluster of kubectl. Its nodes have to
# have the two images already.
CONTROLLER_IMAGE="${CONTROLLER_IMAGE:-ghcr.io/kanisterio/controller:demo}"
KANDO_IMAGE="${KANDO_IMAGE:-ghcr.io/kanisterio/kando:demo}"
# PAUSE=1 waits for the Enter key before each command.
PAUSE="${PAUSE:-}"
SNAPSHOTTER_VERSION=v8.7.1
BUILD=build
KANCTL="${KANCTL:-$BUILD/kanctl}"

LARGE_SIZE="${LARGE_SIZE:-3221225472}"
SCENES="setup blueprint backup restore failure isolation before kopia files databases"

bold() { printf '\033[1m%s\033[0m\n' "$*"; }
note() { printf '\033[36m# %s\033[0m\n' "$*"; }
good() { printf '\033[32m✓ %s\033[0m\n' "$*"; }
fail() { printf '\033[31m✗ %s\033[0m\n' "$*" >&2; exit 1; }

scene() { printf '\n'; bold "=== $* ==="; }

# run shows a command and then runs it.
run() {
  printf '\033[33m$ %s\033[0m' "$*"
  if [ -n "$PAUSE" ]; then read -r _ < /dev/tty; else printf '\n'; fi
  eval "$*"
}

same() { # what, wanted, got
  [ "$2" = "$3" ] || fail "$1: expected '$2', but got '$3'"
  good "$1: ${3:-none}"
}

# --- Things that the scenes need ---

sql() { kubectl -n orders exec orders-0 -c postgres -- psql -U postgres -qAtc "$1"; }

# The number of rows, and a checksum of all of them
orders() { sql "select count(*) || ' rows, checksum ' || md5(string_agg(o::text, ',' order by id)) from orders o"; }

files() { kubectl -n orders exec deploy/uploads -- sh -c 'cd /uploads && find . -type f -exec md5sum {} + | sort -k 2'; }

s3() { kubectl get --raw "/api/v1/namespaces/s3mock/services/s3mock:9000/proxy/demo-backups$1"; }

# objects lists what is stored below a prefix, as size and name.
objects() {
  s3 "?list-type=2&prefix=$1" | tr '<' '\n' | awk -F'>' '$1=="Key"{key=$2} $1=="Size"{print $2, key}'
}

stored_bytes() { objects "$1" | awk '{sum+=$1} END {print sum+0}'; }

field() { kubectl -n kanister get actionset "$1" -o jsonpath="$2"; }

# kando_memory asks the kubelet for the working set of the kando container, in bytes.
kando_memory() {
  local node
  node=$(kubectl get nodes -o jsonpath='{.items[0].metadata.name}')
  kubectl get --raw "/api/v1/nodes/$node/proxy/metrics/resource" 2>/dev/null |
    awk -v pod="pod=\"$1\"" '/^container_memory_working_set_bytes/ && /container="kando"/ && index($0, pod) {printf "%d", $2}'
}

# finish waits for the end of an ActionSet, which has to be the given one.
finish() {
  local state=""
  note "Waiting for the ActionSet $1"
  for _ in $(seq 600); do
    state=$(field "$1" '{.status.state}')
    case "$state" in complete|failed) break;; esac
    sleep 0.5
  done
  if [ "$state" != "$2" ]; then
    kubectl -n kanister get actionset "$1" -o yaml
    kubectl -n kanister logs deploy/kanister-kanister-operator --tail=30
    fail "the ActionSet $1 is '$state' instead of '$2'"
  fi
  good "the ActionSet $1 is $state after $(($(date +%s) - STARTED)) seconds"
}

# action creates an ActionSet with kanctl and waits for its end.
action() { # name, wanted state, arguments
  local name="$1" state="$2"; shift 2
  kubectl -n kanister delete actionset "$name" --ignore-not-found >/dev/null
  STARTED=$(date +%s)
  run "$KANCTL create actionset --namespace kanister --name $name $*"
  finish "$name" "$state"
}

nothing_left() {
  same "Secrets left in kanister-backups" 0 "$(kubectl -n kanister-backups get secrets -o name | wc -l | tr -d ' ')"
}

# --- Before and after the scenes ---

up() {
  scene "Create a cluster with Kubernetes $KUBE_VERSION, and the images from this code"
  for tool in docker kind kubectl helm curl; do
    command -v "$tool" >/dev/null || fail "$tool isn't installed"
  done
  run "kind create cluster --name $CLUSTER --image kindest/node:$KUBE_VERSION --wait 3m"
  run "docker build --file Dockerfile --build-arg HOST_OS=$(uname -s | tr '[:upper:]' '[:lower:]') --output $BUILD ../.."
  run "docker build --tag $CONTROLLER_IMAGE --file ../../docker/controller/Dockerfile $BUILD/controller"
  run "docker build --tag $KANDO_IMAGE --file ../../docker/kando/Dockerfile $BUILD/kando"
  run "kind load docker-image --name $CLUSTER $CONTROLLER_IMAGE $KANDO_IMAGE"
  drivers
}

drivers() {
  scene "Install a storage driver with snapshots, and an S3 server"
  local crds="https://raw.githubusercontent.com/kubernetes-csi/external-snapshotter/$SNAPSHOTTER_VERSION/client/config/crd"
  mkdir -p "$BUILD/crds"
  for crd in volumesnapshots volumesnapshotclasses volumesnapshotcontents; do
    curl --fail --silent --show-error --location --retry 5 --retry-all-errors --output "$BUILD/crds/$crd.yaml" "$crds/snapshot.storage.k8s.io_$crd.yaml"
  done
  run "kubectl apply -f $BUILD/crds"
  run "kubectl wait --for=condition=Established crd/volumesnapshotclasses.snapshot.storage.k8s.io --timeout=1m"
  run "kubectl apply -f manifests/csi-hostpath.yaml"
  run "kubectl apply -f manifests/storage.yaml"
  run "kubectl -n csi rollout status statefulset/csi-hostpathplugin --timeout=5m"
  run "kubectl -n s3mock rollout status deployment/s3mock --timeout=5m"
}

# tests runs the Go tests that need a cluster. They start their own controller, and
# want to create Blueprints that the webhook of an installed Kanister refuses.
tests() {
  scene "Run the Go tests of job pods on this cluster"
  [ "$CLUSTER" != none ] || fail "this needs a kind cluster"
  if helm -n kanister status kanister >/dev/null 2>&1; then run "helm -n kanister uninstall kanister --wait"; fi
  run "docker build --file Dockerfile --target tests --tag kanister-demo-tests ../.."
  kind get kubeconfig --name "$CLUSTER" --internal > "$BUILD/kubeconfig-internal"
  local storage
  storage="http://$(kubectl -n s3mock get service s3mock -o jsonpath='{.spec.clusterIP}'):9000"
  # In the network of the node, the tests reach the storage like the pods do.
  run "docker run --rm --network container:$CLUSTER-control-plane \
    --volume '$PWD/$BUILD/kubeconfig-internal:/kubeconfig:ro' --env KUBECONFIG=/kubeconfig \
    --env TEST_KANDO_IMAGE=$KANDO_IMAGE --env USE_S3MOCK=true --env AWS_REGION=us-west-2 \
    --env AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE --env AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY \
    --env LOCATION_ENDPOINT=$storage --env LOCATION_CLUSTER_ENDPOINT=$storage \
    --env TEST_CSI_STORAGE_CLASS=csi-hostpath --env TEST_CSI_RETAIN_STORAGE_CLASS=csi-hostpath-retain \
    --env TEST_CSI_SNAPSHOT_CLASS=csi-snapshots --env TEST_CSI_RETAIN_SNAPSHOT_CLASS=csi-snapshots-retain \
    kanister-demo-tests"
}

down() { run "kind delete cluster --name $CLUSTER"; }

# --- Scenes ---

setup() {
  scene "1. Set up: Kanister with little access, and an app that knows nothing of it"
  local again=""
  if helm -n kanister status kanister >/dev/null 2>&1; then again=true; fi
  note "The jobs get a namespace of their own. The controller has no access to other namespaces."
  run "helm upgrade --install kanister ../../helm/kanister-operator --namespace kanister --create-namespace --wait --timeout 5m \
    --set image.repository=${CONTROLLER_IMAGE%:*},image.tag=${CONTROLLER_IMAGE##*:} \
    --set jobPods.kando.image=$KANDO_IMAGE \
    --set jobPods.namespace=kanister-backups,jobPods.createNamespace=true \
    --set jobPods.fileBackups=true \
    --set rbac.clusterWide.resources=false,rbac.clusterWide.volumes=false \
    --set 'rbac.storageSecrets={orders-storage,orders-kopia}'"
  if [ -n "$again" ]; then # Helm has replaced the certificate of the webhook
    run "kubectl -n kanister rollout restart deployment/kanister-kanister-operator"
    run "kubectl -n kanister rollout status deployment/kanister-kanister-operator --timeout=2m"
  fi
  run "kubectl apply -f manifests/kanister.yaml"
  run "kubectl apply -f manifests/orders.yaml"
  run "kubectl -n orders rollout status statefulset/orders --timeout=5m"
  run "kubectl -n orders rollout status deployment/uploads --timeout=5m"
  local who=system:serviceaccount:kanister:kanister-kanister-operator
  same "The controller can read the login that the app admin allowed" yes "$(kubectl auth can-i get secret/orders-db-backup -n orders --as=$who || true)"
  same "The controller can read any other Secret of the app" no "$(kubectl auth can-i get secret/other -n orders --as=$who 2>/dev/null || true)"
  same "The controller can run commands in the pods of the app" no "$(kubectl auth can-i create pods --subresource=exec -n orders --as=$who 2>/dev/null || true)"
  sql "drop table if exists orders; create table orders (id serial primary key, customer text, total numeric(10,2), note text)"
  sql "insert into orders (customer, total, note) select 'customer ' || i % 1000, i % 977, md5(i::text) from generate_series(1, 1000000) i"
  good "the database has $(orders)"
}

blueprint() {
  scene "2. The Blueprint: the official image, a plain command, no storage credentials"
  run "cat blueprints/postgres.yaml"
  run "$KANCTL validate blueprint -f blueprints/postgres.yaml"
  run "kubectl apply -f blueprints/postgres.yaml"
}

backup() {
  scene "3. Back up"
  kubectl apply -f blueprints/postgres.yaml >/dev/null
  action backup complete --action backup --blueprint postgres-stream --statefulset orders/orders --profile kanister/orders-storage
  run "kubectl -n kanister get actionset backup -o jsonpath='{.status.actions[0].phases[0].output}'"; echo
  local path size
  path=$(field backup '{.status.actions[0].artifacts.dump.keyValue.path}')
  size=$(field backup '{.status.actions[0].phases[0].output.size}')
  note "This is what the storage has:"
  objects postgres/
  same "Size of the stored object" "$size" "$(objects "$path" | cut -d' ' -f1)"
  note "The pod and its copies of Secrets are gone:"
  run "kubectl -n kanister-backups get pods,secrets"
  nothing_left
}

restore() {
  scene "4. Destroy the data and restore it"
  local before
  before=$(orders)
  good "before: $before"
  run "kubectl -n orders exec orders-0 -c postgres -- psql -U postgres -c 'drop table orders'"
  same "Tables called orders" 0 "$(sql "select count(*) from pg_tables where tablename = 'orders'")"
  action restore complete --action restore --from backup --profile kanister/orders-storage
  same "The database again has" "$before" "$(orders)"
  nothing_left
}

failure() {
  scene "5. Break it: the dump sends one megabyte and then fails"
  run "sed -n '/command:/,/exit 1/p' blueprints/broken.yaml"
  kubectl apply -f blueprints/broken.yaml >/dev/null
  local before pod
  before=$(objects postgres/)
  action broken failed --action backup --blueprint postgres-broken --statefulset orders/orders --profile kanister/orders-storage
  run "kubectl -n kanister get actionset broken -o jsonpath='{.status.error.message}'"; echo
  same "Reason" CommandFailed "$(field broken '{.status.actions[0].phases[0].run.reason}')"
  same "Left behind" "" "$(field broken '{.status.actions[0].phases[0].run.leftBehind}')"
  note "The storage has the same objects as before, and no half of a dump:"
  objects postgres/
  [ "$before" = "$(objects postgres/)" ] || fail "the objects have changed"
  good "nothing was added or removed"
  note "The team of the app sees the reason in its own namespace:"
  run "kubectl -n orders get events --field-selector type=Warning -o custom-columns=REASON:.reason,MESSAGE:.message | grep CommandFailed"
  pod=$(field broken '{.status.actions[0].phases[0].run.podName}')
  note "The failed pod is kept for an hour, so that the backup admin can read its log:"
  run "kubectl -n kanister-backups logs $pod --container backup"
  nothing_left
}

isolation() {
  scene "6. Who can get the storage credentials?"
  local pod mounts
  pod=$(field broken '{.status.actions[0].phases[0].run.podName}')
  note "The volumes of each container in the failed pod:"
  mounts=$(kubectl -n kanister-backups get pod "$pod" -o jsonpath='{range .spec.initContainers[*]}{.name}: {.volumeMounts[*].name}{"\n"}{end}{range .spec.containers[*]}{.name}: {.volumeMounts[*].name}{"\n"}{end}')
  echo "$mounts"
  same "Containers that mount the credentials" kando "$(echo "$mounts" | grep credentials | cut -d: -f1)"
  note "This backup image searches its own container for credentials:"
  run "sed -n '/for name/,/^ \{12\}done$/p' blueprints/nosy.yaml"
  kubectl apply -f blueprints/nosy.yaml >/dev/null
  kubectl -n kanister delete actionset nosy --ignore-not-found >/dev/null
  STARTED=$(date +%s)
  run "$KANCTL create actionset --namespace kanister --name nosy --action backup --blueprint nosy --statefulset orders/orders --profile kanister/orders-storage"
  note "While it runs, nobody else can run commands in it, not even the admin of this cluster:"
  pod=""
  while [ -z "$pod" ]; do sleep 0.5; pod=$(field nosy '{.status.actions[0].phases[0].run.podName}'); done
  kubectl -n kanister-backups wait --for=condition=Ready "pod/$pod" --timeout=3m >/dev/null
  run "kubectl -n kanister-backups exec $pod --container backup -- env 2>&1 | tee $BUILD/exec.txt || true"
  grep -q "Only the Kanister controller can" "$BUILD/exec.txt" || fail "the command wasn't refused"
  good "refused"
  finish nosy complete
  note "Its report:"
  s3 /nosy/report | tee "$BUILD/report.txt"
  grep -q "^database credentials: /proc/" "$BUILD/report.txt" || fail "the search doesn't work"
  same "It found of the storage credentials" nothing "$(sed -n 's/^storage credentials: //p' "$BUILD/report.txt")"
}

before() {
  scene "7. Blueprints of today still work, and get a warning"
  run "sed -n '/command:/,\$p' blueprints/before.yaml"
  run "$KANCTL validate blueprint -f blueprints/before.yaml 2>&1 | tee $BUILD/warnings.txt"
  grep -q "^Warning:" "$BUILD/warnings.txt" || fail "there is no warning"
  note "The cluster gives the same warning, but accepts the Blueprint:"
  run "kubectl apply --dry-run=server -f blueprints/before.yaml 2>&1 | tee $BUILD/webhook.txt"
  grep -q "^Warning:" "$BUILD/webhook.txt" || fail "there is no warning"
  grep -q "created\|configured\|unchanged" "$BUILD/webhook.txt" || fail "the Blueprint wasn't accepted"
  good "accepted, with warnings"
}

kopia() {
  scene "8. Encrypted backups that share what they have in common"
  kubectl apply -f blueprints/postgres-kopia.yaml >/dev/null
  local prefix=kopia/orders/orders/ start first second before
  start=$(stored_bytes "$prefix")
  action kopia-1 complete --action backup --blueprint postgres-kopia --statefulset orders/orders --profile kanister/orders-storage
  first=$(stored_bytes "$prefix")
  before=$(orders)
  note "A thousand new orders:"
  sql "insert into orders (customer, total) select 'new customer', i from generate_series(1, 1000) i"
  action kopia-2 complete --action backup --blueprint postgres-kopia --statefulset orders/orders --profile kanister/orders-storage
  second=$(stored_bytes "$prefix")
  good "the dump has $(field kopia-2 '{.status.actions[0].phases[0].output.size}') bytes. The first backup stored $((first - start)) bytes, the second one $((second - first))"
  [ $((second - first)) -lt $((first / 2)) ] || fail "the second backup didn't share the data of the first"
  note "Go back to the first backup, before the new orders:"
  action kopia-restore complete --action restore --from kopia-1 --profile kanister/orders-storage
  same "The database again has" "$before" "$(orders)"
  action kopia-delete complete --action delete --from kopia-2 --profile kanister/orders-storage
  nothing_left
}

volume() { # claim
  kubectl -n orders patch deployment uploads --type=json -p "[{\"op\":\"replace\",\"path\":\"/spec/template/spec/volumes/0/persistentVolumeClaim/claimName\",\"value\":\"$1\"}]"
  kubectl -n orders rollout status deployment/uploads --timeout=3m
}

files_scene() {
  scene "9. The files on a volume, from a snapshot and without a user image"
  kubectl apply -f blueprints/files.yaml >/dev/null
  # From an earlier run of this scene
  if kubectl -n orders get pvc orders-uploads-restored >/dev/null 2>&1; then
    volume orders-uploads >/dev/null
    kubectl -n orders delete pvc orders-uploads-restored
  fi
  kubectl -n orders exec deploy/uploads -- sh -c 'mkdir -p /uploads/invoices && for i in 1 2 3; do head -c 1000000 /dev/urandom > /uploads/invoices/$i.pdf; done; echo hello > /uploads/readme.txt'
  local before
  before=$(files)
  echo "$before"
  action files complete --action backup --blueprint files --deployment orders/uploads --profile kanister/orders-storage
  run "kubectl -n orders exec deploy/uploads -- sh -c 'rm -r /uploads/*'"
  same "Files on the volume" "" "$(files)"
  action files-restore complete --action restore --from files --profile kanister/orders-storage
  note "The restore made a new volume. The app gets that one instead:"
  volume orders-uploads-restored
  [ "$before" = "$(files)" ] || fail "the files are different: $(files)"
  files
  good "all files are back"
  same "Temporary volumes and snapshots left" "" "$(kubectl get pvc,volumesnapshot --all-namespaces --selector=kanister.io/job -o name; kubectl get pv,volumesnapshotcontent --selector=kanister.io/job -o name)"
}

# example backs up, destroys, restores and deletes the data of one more database.
example() { # name, title, Blueprint, function that prints all data, command that destroys it
  local namespace="orders-$1" data path
  bold "$2"
  run "kubectl apply -f blueprints/$1.yaml"
  action "$1-backup" complete --action backup --blueprint "$3" --statefulset "$namespace/orders" --profile kanister/orders-storage
  data=$("$4")
  "$5"
  [ "$("$4" 2>/dev/null || true)" != "$data" ] || fail "the data wasn't destroyed"
  good "the data is destroyed"
  action "$1-restore" complete --action restore --from "$1-backup" --profile kanister/orders-storage
  same "The database again has" "$data" "$("$4")"
  path=$(field "$1-backup" '{.status.actions[0].artifacts.dump.keyValue.path}')
  action "$1-delete" complete --action delete --from "$1-backup" --profile kanister/orders-storage
  same "Objects left of this backup" "" "$(objects "$path")"
}

mysql_run() { kubectl -n orders-mysql exec orders-0 -- env MYSQL_PWD=demo-database-secret mysql --host=127.0.0.1 --user=root --batch --skip-column-names -e "$1"; }
mysql_data() { mysql_run "select count(*), sum(crc32(concat(id, customer))) from shop.orders"; }
mysql_destroy() { mysql_run "drop table shop.orders"; }
mongo_run() { kubectl -n orders-mongo exec orders-0 -- mongosh --authenticationDatabase=admin --username=root --password=demo-database-secret --quiet shop --eval "$1"; }
mongo_data() { mongo_run "print(db.orders.countDocuments({}) + ' orders, total ' + db.orders.aggregate([{\$group: {_id: null, t: {\$sum: '\$total'}}}]).toArray()[0].t)"; }
mongo_destroy() { mongo_run "db.orders.drop()" >/dev/null; }

databases() {
  scene "10. The same for MySQL and MongoDB, with the example Blueprints of the docs"
  run "kubectl apply -f manifests/orders-mysql.yaml -f manifests/orders-mongo.yaml"
  run "kubectl -n orders-mysql rollout status statefulset/orders --timeout=5m"
  run "kubectl -n orders-mongo rollout status statefulset/orders --timeout=5m"
  mysql_run "create table if not exists shop.orders (id int primary key auto_increment, customer text); truncate shop.orders; insert into shop.orders (customer) with recursive n as (select 1 i union all select i + 1 from n where i < 1000) select concat('it''s customer ', i) from n"
  mongo_run "db.orders.drop(); db.orders.insertMany([...Array(1000).keys()].map(i => ({customer: 'customer ' + i, total: i})))" >/dev/null
  example mysql MySQL mysql-stream mysql_data mysql_destroy
  example mongo MongoDB mongo-stream mongo_data mongo_destroy
}

# large isn't part of "all", because it takes time and twice this space on the disk.
large() {
  scene "Extra: a backup of $LARGE_SIZE bytes"
  run "kubectl apply -f blueprints/large.yaml"
  kubectl -n kanister delete actionset large --ignore-not-found >/dev/null
  action large complete --action backup --blueprint large --statefulset orders/orders --profile kanister/orders-storage --options size="$LARGE_SIZE" &
  local job=$! pod="" peak=0 now
  while kill -0 $job 2>/dev/null; do
    [ -n "$pod" ] || pod=$(field large '{.status.actions[0].phases[0].run.podName}' 2>/dev/null || true)
    if [ -n "$pod" ]; then
      now=$(kando_memory "$pod")
      [ "${now:-0}" -le "$peak" ] || peak=$now
    fi
    sleep 1
  done
  wait $job
  same "Size of the backup" "$LARGE_SIZE" "$(field large '{.status.actions[0].phases[0].output.size}')"
  [ "$peak" -gt 0 ] || fail "there are no numbers of the memory of kando"
  good "kando used at most $((peak / 1048576)) MiB of memory"
  note "The restore compares the checksum:"
  action large-restore complete --action restore --from large --profile kanister/orders-storage --options size="$LARGE_SIZE"
  action large-delete complete --action delete --from large --profile kanister/orders-storage
  same "Objects left" "" "$(objects large/)"
}

usage() {
  cat <<EOM
Usage: $0 up | down | drivers | tests | large | all | <scene>...

  up       creates the cluster and builds the images
  all      runs every scene in order: $SCENES
  large    backs up LARGE_SIZE bytes, by default 3 GiB
  tests    runs the Go tests that need a cluster. This removes Kanister, which
           the scene setup installs again
  down     deletes the cluster

PAUSE=1 waits for the Enter key before each command.
EOM
  exit 1
}

[ $# -gt 0 ] || usage
mkdir -p "$BUILD"
if [ "$CLUSTER" != none ] && [ "$1" != up ] && [ "$1" != down ]; then
  kind export kubeconfig --name "$CLUSTER" --kubeconfig "$BUILD/kubeconfig" 2>/dev/null || fail "there is no cluster $CLUSTER, run '$0 up' first"
fi
[ "$CLUSTER" = none ] || export KUBECONFIG="$PWD/$BUILD/kubeconfig"
start=$(date +%s)
if [ "$1" = all ]; then
  # shellcheck disable=SC2086 # This is a list.
  set -- $SCENES
fi
for step in "$@"; do
  case "$step" in
    files) files_scene;;
    up|down|drivers|tests|setup|blueprint|backup|restore|failure|isolation|before|kopia|databases|large) "$step";;
    *) usage;;
  esac
done
printf '\n'
good "done in $(($(date +%s) - start)) seconds: $*"
