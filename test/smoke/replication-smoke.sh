#!/usr/bin/env bash
# Builds the image and starts test/smoke/replication/compose.yaml: three
# commandcenter nodes in blob replication mode (cluster.replication), each on
# a volume of its own, one PostgreSQL and HAProxy in front (round robin, no
# session affinity, health check /-/api/status/ready). Every request goes
# through the load balancer; the disks are read from the volumes. The checks
# run in order, each printing "<check>: ok":
#   1. start: the three replicas become active, every node takes writes
#   2. uploads: docker push, a raw upload and an S3 multipart upload (aws cli)
#      reach every node's disk
#   3. chunked: a Docker upload in chunks whose requests the load balancer
#      spreads over the nodes (they forward them to the node holding the
#      session)
#   4. one-down: with one node stopped uploads and downloads keep working and
#      its copies are queued; started again, three chunked uploads at once
#      (the others' cached replica lists may still have it gone), then it
#      drains the queue and has every blob
#   5. two-down: with two nodes stopped downloads work, uploads and
#      /service/rest/v1/status/writable answer 503, /-/api/status/ready 200
#   6. replace: a node stopped, its replica decommissioned, its volume wiped;
#      started again, it joins with a new replica id, fills and turns active
#   7. backup-tools: s3-backup-tools.sh (barman-cloud, Velero) against the
#      cluster; SMOKE_REPLICATION_BACKUP_TOOLS=0 skips it (it takes the
#      longest: a k3s cluster and the tools' images)
# The last line is "replication smoke: ok". Waits poll every second up to a
# bound; a joining replica turns active a minute after it joined at the
# earliest (repairJoinDelay), so checks 1 and 6 take that long.
#   SMOKE_REPLICATION_PORT  the host port of the load balancer (default 18087)
set -euo pipefail
export MSYS_NO_PATHCONV=1
cd "$(dirname "$0")/../.."
root="$(pwd -W 2>/dev/null || pwd)"
work="test/smoke/.work-replication-$$"
proj="commandcenter-replication-$$"
net="${proj}_default"
port="${SMOKE_REPLICATION_PORT:-18087}"
lb="http://localhost:$port"
reg="localhost:$port"
image=commandcenter:smoke-replication
curl_image=curlimages/curl:8.23.0
aws_image=amazon/aws-cli
started=$SECONDS

export CC_IMAGE="$image" CC_WORK="$root/$work" CC_PORT="$port"
dc() { docker compose -p "$proj" -f test/smoke/replication/compose.yaml "$@"; }
# dk: the host's docker with a login store of the test's own.
dk() { DOCKER_CONFIG="$root/$work/dockercfg" docker "$@"; }
host_images() {
  docker images --format '{{.Repository}}:{{.Tag}}' 2>/dev/null | awk -v r="$reg/" 'index($1, r) == 1' || true
}

cleanup() {
  dc down -v --remove-orphans >/dev/null 2>&1 || true
  host_images | xargs -r docker rmi >/dev/null 2>&1 || true
  rm -rf "$work" 2>/dev/null || docker run --rm -v "$root/test/smoke:/s" alpine:3.20 rm -rf "/s/${work##*/}" || true
}
trap cleanup EXIT
cleanup
rm -rf "$work" && mkdir -p "$work/dockercfg" "$work/img" && chmod 777 "$work"

fail() {
  echo "FAIL: $*"
  echo "== replicas"; replicas || true
  dc ps -a || true
  echo "== blob files only on some disks"
  disks 'for n in 1 2 3; do (cd /n$n/blobs/sha256 && find . -type f | sed "s/^/n$n /"); done' 2>/dev/null | awk '{ c[$2]++; w[$2] = w[$2] " " $1 } END { for (f in c) if (c[f] < 3) print f w[f] }' | head -20 || true
  for s in cc1 cc2 cc3 lb; do echo "== $s"; dc logs --no-color --tail 30 "$s" 2>&1 || true; done
  exit 1
}
# poll SECONDS WHAT COMMAND...: COMMAND every second until it succeeds.
poll() {
  local n="$1" what="$2"
  shift 2
  for _ in $(seq "$n"); do "$@" >/dev/null 2>&1 && return; sleep 1; done
  fail "$what (after ${n}s)"
}
# incurl ARGS...: curl in the compose network (the nodes by name).
incurl() { docker run --rm --network "$net" "$curl_image" "$@"; }
# code ARGS...: the status code curl got (000 for none), whatever its exit code
# (a server may answer an upload before reading its body). Not -o /dev/null:
# with MSYS_NO_PATHCONV a Windows curl cannot write there.
code() { curl -s -o "$work/resp" -w '%{http_code}' "$@" || true; }
# aws ARGS...: aws cli against the load balancer's S3 port, $work as /work.
aws() {
  docker run --rm --network "$net" -v "$root/$work:/work" -w /work -e AWS_ACCESS_KEY_ID="$ID" -e AWS_SECRET_ACCESS_KEY="$SECRET" \
    -e AWS_DEFAULT_REGION=us-east-1 -e AWS_MAX_ATTEMPTS="${AWS_MAX_ATTEMPTS:-3}" "$aws_image" --endpoint-url http://lb:9000 "$@"
}
sha() { sha256sum "$1" | cut -d' ' -f1; }
rnd() { head -c "$2" /dev/urandom > "$work/$1"; }

# replicas: one line per replica, "<id> <state> <alive> <backlog>" (GET
# /-/api/replicas through the load balancer; the keys of an object come sorted).
replicas() {
  curl -fsS -u admin:smoke-pass "$lb/-/api/replicas" | tr '{' '\n' |
    sed -n 's/.*"alive":\([a-z]*\),"backlog":\([0-9]*\),.*"id":"\([^"]*\)",.*"state":"\([a-z]*\)".*/\3 \4 \1 \2/p'
}
# all_active N: exactly N replicas are not decommissioned, all active and live.
all_active() {
  local r
  r="$(replicas)" || return 1
  [ "$(grep -vc ' decommissioned ' <<<"$r")" = "$1" ] && ! grep -v ' decommissioned ' <<<"$r" | grep -qv ' active true '
}
# disks SCRIPT: SCRIPT in a container with the three volumes at /n1 /n2 /n3.
disks() {
  docker run --rm -v "${proj}_cc1-data:/n1:ro" -v "${proj}_cc2-data:/n2:ro" -v "${proj}_cc3-data:/n3:ro" alpine:3.20 sh -c "$1"
}
replica_id() { disks "cat /n$1/replica-id"; }
# down ID: replica ID is active and its node gone; backlog ID: the copies
# queued for it; listed ID STATE...: it is listed in one of the states.
down() { replicas | grep -q "^$1 active false "; }
backlog() { replicas | awk -v id="$1" '$1 == id { print $4 }'; }
listed() {
  local r st
  r="$(replicas)" || return 1
  for st in "${@:2}"; do grep -q "^$1 $st " <<<"$r" && return; done
  return 1
}
# on_disks "N..." SHA...: every blob is in the default store of nodes N.
on_disks() {
  local s="" n x
  for n in $1; do
    for x in "${@:2}"; do s="$s test -f /n$n/blobs/sha256/${x:0:2}/${x:2:2}/$x &&"; done
  done
  disks "$s true"
}
# same_blobs [SHA]: the three disks hold the same blob files, but for blob
# SHA (a refused upload leaves its copy where it was written, unreferenced,
# until the full check removes it an hour later).
same_blobs() {
  disks "for n in 1 2 3; do (cd /n\$n/blobs/sha256 && find . -type f | grep -v '/${1:-none}\$' | sort | md5sum); done" |
    sort -u | [ "$(wc -l)" = 1 ]
}
writable() { incurl -s -o /dev/null -w '%{http_code}' "http://$1:8081/service/rest/v1/status/writable"; }
# forwards KIND: the upload session requests of KIND the three nodes
# forwarded to the session's node, summed.
forwards() {
  local n t=0 v
  for n in cc1 cc2 cc3; do
    v="$(incurl -fsS -u admin:smoke-pass "http://$n:8081/-/metrics/prometheus" |
      sed -n "s/^commandcenter_replication_forwarded_requests_total{kind=\"$1\",result=\"ok\"} \([0-9]*\)$/\1/p")"
    t=$((t + ${v:-0}))
  done
  echo "$t"
}
# image TAG MIB: an image of two random layers (MIB and 1 MiB), built without network.
build_image() {
  rnd img/a.bin "$(($2 << 20))"
  rnd img/b.bin 1048576
  printf 'FROM scratch\nCOPY a.bin /a.bin\nCOPY b.bin /b.bin\n' > "$work/img/Dockerfile"
  docker build -q -t "$reg/docker-hosted/smoke/app:$1" "$work/img" >/dev/null
}
# push_pull TAG: push the image, remove it here and pull it back.
push_pull() {
  local ref="$reg/docker-hosted/smoke/app:$1" id
  dk push -q "$ref" >/dev/null || fail "docker push $1"
  id="$(docker image inspect -f '{{.Id}}' "$ref")"
  docker rmi "$ref" >/dev/null
  dk pull -q "$ref" >/dev/null || fail "docker pull $1"
  [ "$(docker image inspect -f '{{.Id}}' "$ref")" = "$id" ] || fail "docker pull $1: another image"
}
# raw_put PATH FILE: upload through the load balancer; raw_get PATH FILE: compare.
raw_put() { curl -fsS -u ci:smoke-pass -T "$work/$2" "$lb/repository/files/$1" || fail "raw upload $1"; }
raw_get() { curl -fsS -u ci:smoke-pass "$lb/repository/files/$1" | cmp - "$work/$2" || fail "raw download $1"; }
s3_put() { aws s3 cp "/work/$2" "s3://backups/$1" >/dev/null || fail "S3 upload $1"; }
s3_get() { aws s3 cp "s3://backups/$1" "/work/got.bin" >/dev/null && cmp "$work/got.bin" "$work/$2" || fail "S3 download $1"; }
# test_eq WANT COMMAND...: COMMAND prints WANT; test_ne: anything else.
test_eq() { [ "$("${@:2}")" = "$1" ]; }
test_ne() { [ "$("${@:2}")" != "$1" ]; }
ok() { echo "$1: ok ($((SECONDS - t0))s)"; }

# loc: the Location header of the last response ($work/h), absolute.
loc() {
  local l
  l="$(sed -n 's/^[Ll]ocation: *\([^[:space:]]*\).*/\1/p' "$work/h")"
  case "$l" in /*) l="$lb$l" ;; esac
  echo "$l"
}
# chunked_upload TAG: a Docker blob of 3 MiB uploaded in three PATCH chunks
# (POST, PATCH x3, PUT: round robin puts them on different nodes), a config
# and a manifest TAG naming it, the blob read back and on every disk.
chunked_upload() {
  local repo=docker-hosted/smoke/chunked tok auth layer cfg l i
  tok="$(curl -fsS -u ci:smoke-pass "$lb/v2/token?service=$reg&scope=repository:$repo:pull,push" | sed 's/.*"token":"\([^"]*\)".*/\1/')"
  auth="Authorization: Bearer $tok"
  rnd layer.bin 3145728
  layer="$(sha "$work/layer.bin")"
  curl -fsS -o "$work/resp" -D "$work/h" -H "$auth" -X POST "$lb/v2/$repo/blobs/uploads/" || fail "start the upload"
  for i in 0 1 2; do
    l="$(loc)"
    dd if="$work/layer.bin" of="$work/chunk" bs=1048576 skip="$i" count=1 2>/dev/null
    curl -fsS -o "$work/resp" -D "$work/h" -H "$auth" -X PATCH -H 'Content-Type: application/octet-stream' \
      -H "Content-Range: $((i << 20))-$((((i + 1) << 20) - 1))" --data-binary "@$work/chunk" "$l" || fail "chunk $i"
  done
  l="$(loc)"
  case "$l" in *\?*) l="$l&" ;; *) l="$l?" ;; esac
  [ "$(code -X PUT -H "$auth" "${l}digest=sha256:$layer")" = 201 ] || fail "finish the upload"
  printf '{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":["sha256:%s"]}}' "$layer" > "$work/config.json"
  cfg="$(sha "$work/config.json")"
  [ "$(code -X POST -H "$auth" -H 'Content-Type: application/octet-stream' --data-binary "@$work/config.json" "$lb/v2/$repo/blobs/uploads/?digest=sha256:$cfg")" = 201 ] ||
    fail "upload the config"
  printf '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:%s","size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":"sha256:%s","size":3145728}]}' \
    "$cfg" "$(wc -c < "$work/config.json")" "$layer" > "$work/manifest.json"
  [ "$(code -X PUT -H "$auth" -H 'Content-Type: application/vnd.oci.image.manifest.v1+json' --data-binary "@$work/manifest.json" "$lb/v2/$repo/manifests/$1")" = 201 ] ||
    fail "put the manifest"
  curl -fsS -H "$auth" "$lb/v2/$repo/blobs/sha256:$layer" | cmp - "$work/layer.bin" || fail "download the layer"
  poll 30 "the layer on every disk" on_disks "1 2 3" "$layer" "$cfg"
}

docker build -q -t "$image" . >/dev/null
hash="$(printf 'smoke-pass\n' | docker run --rm -i "$image" hash-password)"
CC_SECRET_KEY="$(head -c 32 /dev/urandom | base64)"
export CC_SECRET_KEY
cat > "$work/config.yaml" <<EOF
anonymousRead: false
baseURL: "$lb"
maxUploadMiB: 2048
s3: { listen: ":9000" }
cluster: { replication: true }
users:
  - { name: admin, passwordHash: "$hash", roles: [admin] }
  - { name: ci, passwordHash: "$hash", roles: [deployer] }
roles:
  deployer: { write: [docker-hosted, files, backups] }
repositories:
  - { name: docker-hosted, format: docker, type: hosted, writePolicy: allow }
  - { name: files, format: raw, type: hosted, writePolicy: allow }
  - { name: backups, format: raw, type: hosted, writePolicy: allow }
EOF
chmod 644 "$work/config.yaml"

echo "== start: three nodes, PostgreSQL, HAProxy"
t0=$SECONDS
dc up -d --quiet-pull >/dev/null 2>&1 || { dc up -d; fail "docker compose up"; }
poll 60 "the load balancer answers" curl -fs "$lb/service/rest/v1/status"
poll 240 "three active replicas" all_active 3
for n in cc1 cc2 cc3; do poll 30 "$n writable" test_eq 200 writable $n; done
replicas
read -r ID SECRET <<<"$(curl -fsS -u ci:smoke-pass -H 'X-Command-Center-UI: 1' -X POST "$lb/-/api/s3keys" |
  sed -n 's/.*"accessKeyId":"\([^"]*\)".*"secretAccessKey":"\([^"]*\)".*/\1 \2/p')"
test -n "$ID" || fail "S3 access key"
printf 'smoke-pass' | dk login "$reg" -u ci --password-stdin >/dev/null 2>&1 || fail "docker login"
ok start

echo "== uploads: docker push, raw, S3 multipart through the load balancer, on every disk"
t0=$SECONDS
build_image 1 4
push_pull 1
rnd b-raw.bin 3145728
raw_put b/raw.bin b-raw.bin
raw_get b/raw.bin b-raw.bin
rnd b-s3.bin 20000000
s3_put b/s3.bin b-s3.bin
aws s3api head-object --bucket backups --key b/s3.bin --query ETag --output text | grep -q -- '-3"$' || fail "not a multipart upload"
s3_get b/s3.bin b-s3.bin
[ "$(forwards s3)" -gt 0 ] || fail "no UploadPart went to another node than the one holding the upload"
poll 30 "the uploads on every disk" on_disks "1 2 3" "$(sha "$work/b-raw.bin")" "$(sha "$work/b-s3.bin")"
poll 30 "the same blobs on every disk" same_blobs
ok uploads

echo "== chunked: a Docker upload in three chunks over the nodes"
t0=$SECONDS
before="$(forwards docker)"
chunked_upload 1
after="$(forwards docker)"
echo "Docker upload requests forwarded to the session's node: $((after - before))"
[ "$((after - before))" -gt 0 ] || fail "no chunk went to another node than the one holding the upload"
ok chunked

echo "== one-down: cc2 stopped"
t0=$SECONDS
id2="$(replica_id 2)"
dc stop cc2 >/dev/null 2>&1
poll 30 "cc2 not live" down "$id2"
rnd c-raw.bin 2097152
raw_put c/raw.bin c-raw.bin
raw_get c/raw.bin c-raw.bin
rnd c-s3.bin 20000000
s3_put c/s3.bin c-s3.bin
s3_get c/s3.bin c-s3.bin
raw_get b/raw.bin b-raw.bin
build_image 2 2
push_pull 2
docker rmi "$reg/docker-hosted/smoke/app:1" >/dev/null
dk pull -q "$reg/docker-hosted/smoke/app:1" >/dev/null || fail "docker pull 1 with cc2 stopped"
on_disks "1 3" "$(sha "$work/c-raw.bin")" "$(sha "$work/c-s3.bin")" || fail "the uploads are not on cc1 and cc3"
queued="$(backlog "$id2")"
echo "copies queued for cc2's replica $id2: $queued"
[ "${queued:-0}" -gt 0 ] || fail "no copies queued for the stopped replica"
echo "== one-down: cc2 started again"
dc start cc2 >/dev/null 2>&1
poll 60 "cc2 live and active" all_active 3
# At once: the others' cached replica lists may still have cc2 gone, and
# a session cc2 holds must be forwarded to it all the same.
before="$(forwards docker)"
for n in 2 3 4; do chunked_upload "$n"; done
echo "Docker upload requests forwarded right after cc2 came back: $(($(forwards docker) - before))"
poll 60 "cc2's queue drained" test_eq 0 backlog "$id2"
poll 30 "the uploads on cc2's disk" on_disks 2 "$(sha "$work/c-raw.bin")" "$(sha "$work/c-s3.bin")"
poll 30 "the same blobs on every disk" same_blobs
ok one-down

echo "== two-down: cc2 and cc3 stopped"
t0=$SECONDS
dc stop cc2 cc3 >/dev/null 2>&1
poll 30 "writable 503 without a quorum" test_eq 503 code "$lb/service/rest/v1/status/writable"
[ "$(code "$lb/-/api/status/ready")" = 200 ] || fail "ready is not 200 on the last node"
raw_get b/raw.bin b-raw.bin
raw_get c/raw.bin c-raw.bin
s3_get b/s3.bin b-s3.bin
docker rmi "$reg/docker-hosted/smoke/app:2" >/dev/null
dk pull -q "$reg/docker-hosted/smoke/app:2" >/dev/null || fail "docker pull with two nodes stopped"
rnd d.bin 1024
got="$(code -u ci:smoke-pass -T "$work/d.bin" "$lb/repository/files/d/raw.bin")"
[ "$got" = 503 ] || fail "a raw upload without a quorum answered $got, not 503"
if out="$(AWS_MAX_ATTEMPTS=1 aws s3api put-object --bucket backups --key d/s3.bin --body /work/d.bin 2>&1)"; then fail "an S3 upload without a quorum succeeded"; fi
grep -q "(ServiceUnavailable)" <<<"$out" || fail "an S3 upload without a quorum: $out"
[ "$(code -u ci:smoke-pass "$lb/repository/files/d/raw.bin")" = 404 ] || fail "the refused upload is there"
echo "== two-down: started again"
dc start cc2 cc3 >/dev/null 2>&1
poll 60 "three live active replicas" all_active 3
poll 30 "writable again" test_eq 200 code "$lb/service/rest/v1/status/writable"
ok two-down

echo "== replace: cc3's disk lost"
t0=$SECONDS
old="$(replica_id 3)"
dc stop cc3 >/dev/null 2>&1
[ "$(code -u admin:smoke-pass -H 'X-Command-Center-UI: 1' -X POST "$lb/-/api/replicas/$old/decommission")" = 200 ] ||
  fail "decommission $old"
dc rm -f cc3 >/dev/null 2>&1
docker volume rm "${proj}_cc3-data" >/dev/null
dc up -d cc3 >/dev/null 2>&1
poll 30 "cc3's new replica id" test_ne "" replica_id 3
new="$(replica_id 3)"
[ "$new" != "$old" ] || fail "cc3 kept its replica id"
poll 30 "$new listed" listed "$new" joining active
listed "$old" decommissioned || fail "$old is not decommissioned"
echo "cc3: replica $old decommissioned, $new joined"
poll 240 "$new active" all_active 3
poll 30 "the same blobs on every disk" same_blobs "$(sha "$work/d.bin")"
rnd f-raw.bin 1048576
raw_put f/raw.bin f-raw.bin
poll 30 "a new upload on every disk" on_disks "1 2 3" "$(sha "$work/f-raw.bin")"
replicas
ok replace

if [ "${SMOKE_REPLICATION_BACKUP_TOOLS:-1}" != 0 ]; then
  echo "== backup-tools: barman-cloud and Velero against the cluster"
  t0=$SECONDS
  SMOKE_S3_KEY="$ID $SECRET" SMOKE_NAME="$proj-tools" bash test/smoke/s3-backup-tools.sh "$net" "$proj-lb-1" || fail "the backup tools"
  ok backup-tools
fi

echo "== memory"
docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' "$proj-cc1-1" "$proj-cc2-1" "$proj-cc3-1"
for n in cc1 cc2 cc3; do
  [ "$(docker inspect -f '{{.State.OOMKilled}} {{.RestartCount}}' "$proj-$n-1")" = "false 0" ] || fail "$n was OOM-killed or restarted"
done
echo "== errors in the nodes' logs"
dc logs --no-color cc1 cc2 cc3 2>&1 | grep '"level":"ERROR"' | tail -20 || true
echo "total: $((SECONDS - started))s"
echo "replication smoke: ok"
