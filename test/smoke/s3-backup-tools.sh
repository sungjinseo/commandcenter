#!/usr/bin/env bash
# Builds the image, starts one commandcenter node with PostgreSQL and the
# S3-compatible API on :9000, and backs up to and restores from the raw
# hosted repository "backups" (the bucket) with the backup tools:
#   1. barman-cloud, what CloudNativePG runs (the barman-cloud tools of
#      CloudNativePG's PostgreSQL image): WAL archiving, a base backup of one
#      PostgreSQL, a restore with later WAL into a new one, the row counts
#      compared, then the backup deleted
#   2. Velero with velero-plugin-for-aws in a k3s cluster (one privileged
#      container): a namespace with two ConfigMaps backed up, deleted and
#      restored, the ConfigMaps compared, then the backup deleted
# Each part prints "barman-cloud: ok" or "velero: ok". After a failure the
# server's refused S3 requests are printed. The images, and Velero's in the
# cluster, need network.
#
# With arguments NETWORK HOST it starts no server and tests the S3 API of
# the container HOST on the docker network NETWORK (port 9000) instead: the
# bucket "backups" must exist there and SMOKE_S3_KEY ("<access key id>
# <secret>") be a key that may write and delete in it. replication-smoke.sh
# runs it so against its three nodes behind HAProxy.
#   SMOKE_BARMAN_IMAGE  PostgreSQL with barman-cloud
#   SMOKE_K3S_IMAGE     the cluster
#   SMOKE_VELERO_IMAGE, SMOKE_VELERO_PLUGIN_IMAGE
set -euo pipefail
export MSYS_NO_PATHCONV=1
cd "$(dirname "$0")/../.."
root="$(pwd -W 2>/dev/null || pwd)"
work="test/smoke/.work-s3-tools-$$"
name="${SMOKE_NAME:-commandcenter-s3-tools-$$}"
net="${1:-$name-net}"
host="${2:-commandcenter}"
external="${2:+1}" # the server is the caller's
server="${2:-$name}" # its container
vol="$name-data"
image=commandcenter:smoke-s3
barman_image="${SMOKE_BARMAN_IMAGE:-ghcr.io/cloudnative-pg/postgresql:17-system-bookworm}"
k3s_image="${SMOKE_K3S_IMAGE:-rancher/k3s:v1.35.12-k3s1}"
velero_image="${SMOKE_VELERO_IMAGE:-velero/velero:v1.19.0}"
plugin_image="${SMOKE_VELERO_PLUGIN_IMAGE:-velero/velero-plugin-for-aws:v1.14.5}"
. test/smoke/s3-lib.sh

cleanup() {
  docker rm -f -v "$name-src" "$name-dst" "$name-k3s" "$name-c" >/dev/null 2>&1 || true
  if [ -z "$external" ]; then
    docker rm -f -v "$name" "$name-pg" >/dev/null 2>&1 || true
    docker network rm "$net" >/dev/null 2>&1 || true
    docker volume rm "$vol" >/dev/null 2>&1 || true
  fi
  rm -rf "$work" 2>/dev/null || docker run --rm -v "$root/test/smoke:/s" alpine:3.20 rm -rf "/s/${work##*/}" || true
}
trap cleanup EXIT
cleanup
rm -rf "$work" && mkdir -p "$work" && chmod 777 "$work"

# own_server: the server of the test, and its S3 access key in ID and SECRET.
own_server() {
s3_image
cat > "$work/config.yaml" <<EOF
anonymousRead: false
baseURL: "http://commandcenter:8081"
maxUploadMiB: 2048
s3: { listen: ":9000" }
users:
  - { name: admin, passwordHash: "$hash", roles: [admin] }
  - { name: ci, passwordHash: "$hash", roles: [deployer] }
roles:
  deployer: { write: [backups] }
repositories:
  - { name: backups, format: raw, type: hosted, writePolicy: allow }
EOF
chmod 644 "$work/config.yaml"
s3_backend
s3_node "$name" commandcenter
read -r ID SECRET <<<"$(key ci)"
test -n "$ID" || { echo "FAIL: S3 access key"; exit 1; }
}
if [ -n "$external" ]; then
  read -r ID SECRET <<<"${SMOKE_S3_KEY:-}"
  test -n "${SECRET:-}" || { echo "FAIL: SMOKE_S3_KEY must be \"<access key id> <secret>\" with a server given"; exit 1; }
else
  own_server
fi

# ---- barman-cloud ----

endpoint=http://$host:9000
dest=s3://backups/barman
pgdata=/var/lib/postgresql/data/pgdata

# pg NAME: a container of the PostgreSQL image with barman-cloud, idle.
pg() {
  docker run -d --name "$1" --network "$net" --memory 1g -e AWS_ACCESS_KEY_ID="$ID" -e AWS_SECRET_ACCESS_KEY="$SECRET" \
    -e AWS_DEFAULT_REGION=us-east-1 --tmpfs /var/lib/postgresql/data:uid=26,gid=102,mode=0700 --entrypoint sleep "$barman_image" 3600 >/dev/null
}
sql() { docker exec "$1" psql -h /tmp -U postgres -d postgres -XAtqc "$2"; }
# barman CONTAINER TOOL ARGS...: a barman-cloud tool against the bucket
barman() {
  local c="$1" tool="$2"
  shift 2
  docker exec "$c" "$tool" --cloud-provider aws-s3 --endpoint-url "$endpoint" "$@"
}
pg_start() { # pg_start CONTAINER: and wait until it takes writes
  docker exec "$1" pg_ctl -D "$pgdata" -l /tmp/pg.log -o "-k /tmp" -w -t 120 start >/dev/null ||
    { docker exec "$1" tail -40 /tmp/pg.log; return 1; }
  for _ in $(seq 60); do
    [ "$(sql "$1" 'select pg_is_in_recovery()')" = f ] && return
    sleep 1
  done
  echo "FAIL: $1 did not finish recovery"; docker exec "$1" tail -40 /tmp/pg.log; return 1
}

barman_test() {
  echo "== barman-cloud: a database, its WAL archived to the bucket"
  pg "$name-src"
  docker exec "$name-src" barman-cloud-backup --version
  docker exec "$name-src" initdb -D "$pgdata" -U postgres --auth=trust >/dev/null
  docker exec -i "$name-src" sh -c "cat >> $pgdata/postgresql.conf" <<EOF
archive_mode = on
archive_command = 'barman-cloud-wal-archive --cloud-provider aws-s3 --endpoint-url $endpoint --gzip $dest src %p'
EOF
  pg_start "$name-src"
  barman "$name-src" barman-cloud-wal-archive --test "$dest" src 000000010000000000000001
  barman "$name-src" barman-cloud-check-wal-archive "$dest" src
  # Random text, so that the compressed backup still needs a multipart upload.
  sql "$name-src" 'create table t (id int primary key, v text);
    insert into t select i, md5(random()::text) || md5(random()::text) from generate_series(1, 300000) i'

  echo "== barman-cloud: a base backup, then rows that only the WAL has"
  barman "$name-src" barman-cloud-backup --gzip --immediate-checkpoint --name smoke -h /tmp -U postgres "$dest" src
  barman "$name-src" barman-cloud-backup-list "$dest" src
  sql "$name-src" "insert into t select i, 'after' from generate_series(300001, 300500) i"
  local wal archived=0
  wal="$(sql "$name-src" 'select pg_walfile_name(pg_switch_wal())')"
  for _ in $(seq 60); do
    [ "$(sql "$name-src" "select coalesce(last_archived_wal >= '$wal', false) from pg_stat_archiver")" = t ] && { archived=1; break; }
    sleep 1
  done
  [ "$archived" = 1 ] || { echo "FAIL: $wal was not archived"; docker exec "$name-src" tail -40 /tmp/pg.log; return 1; }
  local want got
  want="$(sql "$name-src" 'select count(*) from t')"
  docker rm -f -v "$name-src" >/dev/null

  echo "== barman-cloud: restore into a new PostgreSQL"
  pg "$name-dst"
  barman "$name-dst" barman-cloud-restore "$dest" src smoke "$pgdata"
  docker exec "$name-dst" chmod 700 "$pgdata"
  docker exec -i "$name-dst" sh -c "cat >> $pgdata/postgresql.conf && touch $pgdata/recovery.signal" <<EOF
archive_mode = off
restore_command = 'barman-cloud-wal-restore --cloud-provider aws-s3 --endpoint-url $endpoint $dest src %f %p'
EOF
  pg_start "$name-dst"
  got="$(sql "$name-dst" 'select count(*) from t')"
  echo "rows: $want in the source, $got restored"
  [ "$want" = 300500 ] && [ "$got" = "$want" ] || { echo "FAIL: the row counts"; return 1; }

  echo "== barman-cloud: delete the backup"
  barman "$name-dst" barman-cloud-backup-delete --backup-id smoke "$dest" src
  [ "$(barman "$name-dst" barman-cloud-backup-list --format json "$dest" src | tr -d ' \n')" = '{"backups_list":[]}' ] ||
    { echo "FAIL: the backup is still listed"; return 1; }
  docker rm -f -v "$name-dst" >/dev/null
}

# ---- Velero ----

kc() { docker exec -i "$name-k3s" kubectl "$@"; }
velero() {
  docker run --rm --name "$name-c" --network "$net" -v "$root/$work:/work" "$velero_image" \
    /velero --kubeconfig /work/kubeconfig "$@"
}
configmaps() { kc get configmap -n demo one two -o jsonpath='{range .items[*]}{.metadata.name}={.data}{"\n"}{end}'; }
# phase KIND NAME WANT: the phase of a Velero backup or restore
phase() {
  local got
  got="$(kc get "$1.velero.io" -n velero "$2" -o jsonpath='{.status.phase}')"
  [ "$got" = "$3" ] && return
  echo "FAIL: $1 $2 is $got"
  velero "$1" describe "$2" --details || true
  velero "$1" logs "$2" | grep -E 'level=(error|warning)' | tail -20 || true
  return 1
}

velero_test() {
  echo "== velero: a k3s cluster"
  docker run -d --name "$name-k3s" --privileged --network "$net" --network-alias k3s --tmpfs /run --tmpfs /var/run "$k3s_image" \
    server --tls-san k3s --disable traefik --disable servicelb --disable metrics-server >/dev/null
  local ok=0
  for _ in $(seq 90); do
    kc wait --for=condition=Ready node --all --timeout=2s >/dev/null 2>&1 && { ok=1; break; }
    sleep 2
  done
  [ "$ok" = 1 ] || { echo "FAIL: the cluster did not start"; docker logs --tail 40 "$name-k3s"; return 1; }
  docker exec "$name-k3s" cat /etc/rancher/k3s/k3s.yaml | sed 's/127\.0\.0\.1/k3s/' > "$work/kubeconfig"
  printf '[default]\naws_access_key_id=%s\naws_secret_access_key=%s\n' "$ID" "$SECRET" > "$work/credentials"
  chmod 644 "$work/kubeconfig" "$work/credentials"
  # Pods do not resolve docker's network aliases: the server by its address.
  local ip url
  ip="$(docker inspect -f "{{(index .NetworkSettings.Networks \"$net\").IPAddress}}" "$server")"
  url="http://$ip:9000"

  echo "== velero: install, the bucket at $url"
  velero install --provider aws --image "$velero_image" --plugins "$plugin_image" --bucket backups --prefix velero \
    --secret-file /work/credentials --use-volume-snapshots=false \
    --backup-location-config "region=us-east-1,s3ForcePathStyle=true,s3Url=$url" >/dev/null
  kc rollout status -n velero deployment/velero --timeout=420s ||
    { kc get pods -n velero; kc describe pods -n velero | tail -30; return 1; }
  ok=0
  for _ in $(seq 60); do
    [ "$(kc get backupstoragelocation.velero.io -n velero default -o jsonpath='{.status.phase}')" = Available ] && { ok=1; break; }
    sleep 2
  done
  [ "$ok" = 1 ] || { echo "FAIL: the backup location is not Available"; kc logs -n velero deployment/velero | grep -E 'level=(error|warning)' | tail -20; return 1; }

  echo "== velero: back up a namespace, delete it, restore it"
  kc create namespace demo
  kc create configmap one -n demo --from-literal=greeting=hello --from-literal=target=world
  kc create configmap two -n demo --from-literal=config.yaml="$(printf 'a: 1\nb: two\n')"
  local want got
  want="$(configmaps)"
  velero backup create smoke --include-namespaces demo --wait
  phase backup smoke Completed
  # The log comes from the bucket through a presigned URL.
  velero backup logs smoke | grep 'level=info' >/dev/null || { echo "FAIL: velero backup logs"; return 1; }
  kc delete namespace demo --wait=true
  velero restore create smoke --from-backup smoke --wait
  phase restore smoke Completed
  got="$(configmaps)"
  [ "$got" = "$want" ] || { printf 'FAIL: the ConfigMaps differ\nwant:\n%s\ngot:\n%s\n' "$want" "$got"; return 1; }

  echo "== velero: delete the backup"
  velero backup delete smoke --confirm
  ok=0
  for _ in $(seq 60); do
    [ -z "$(kc get backup.velero.io -n velero -o name)" ] && { ok=1; break; }
    sleep 2
  done
  [ "$ok" = 1 ] || { echo "FAIL: the backup was not deleted"; velero backup describe smoke; return 1; }
}

# Each part in its own shell that stops at the first error, so that one
# failing tool does not keep the other from running.
failed=()
for part in barman-cloud velero; do
  set +e
  ( set -e; "${part%-cloud}_test" )
  rc=$?
  set -e
  if [ "$rc" = 0 ]; then echo "$part: ok"; else echo "$part: FAIL"; failed+=("$part"); fi
done

if [ -n "$external" ]; then
  [ "${#failed[@]}" = 0 ] || { echo "S3 BACKUP TOOLS SMOKE FAILED: ${failed[*]}"; exit 1; }
  echo "S3 BACKUP TOOLS SMOKE OK"
  exit 0
fi
echo "== S3 requests the server answered with 4xx or 5xx"
# 404 on HEAD or GET is how the tools ask whether an object exists.
docker logs "$name" 2>&1 | grep '"api":"s3"' | grep -E '"status":[45][0-9][0-9]' |
  sed -E 's/.*"method":"([^"]*)","path":"([^"]*)","status":([0-9]*).*/\3 \1 \2/' | sort | uniq -c | sort -rn | head -40 || true
echo "== memory"
docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' "$name"
[ "$(docker inspect -f '{{.State.OOMKilled}} {{.RestartCount}}' "$name")" = "false 0" ] || { echo "FAIL: $name was OOM-killed or restarted"; exit 1; }
if [ "${#failed[@]}" != 0 ]; then
  docker logs "$name" 2>&1 | grep '"level":"ERROR"' | tail -20 || true
  echo "S3 BACKUP TOOLS SMOKE FAILED: ${failed[*]}"
  exit 1
fi
echo "S3 BACKUP TOOLS SMOKE OK"
