#!/usr/bin/env bash
# Long-running fault test of blob replication (cluster.replication): the three
# nodes, PostgreSQL and HAProxy of test/smoke/replication/compose.yaml take a
# steady load while one fault at a time hits them (a node killed, a node cut
# off the network, now and then a disk lost and replaced). After
# CHAOS_DURATION the load stops, the faults are lifted, and within
# CHAOS_CONVERGE every node must hold every blob that was acknowledged.
# The last line is "chaos: ok" (exit 0) or "chaos: FAIL <reason>" (exit 1).
# test/chaos/README.md has the pass criteria and the logs in test/chaos/.work/.
#   CHAOS_DURATION  how long load and faults run: 90s, 30m, 2h (default 2h)
#   CHAOS_CONVERGE  the bound for converging afterwards (default 30m)
#   CHAOS_SEED      seeds the faults and the load (default: the time)
#   CHAOS_PAUSE     seconds between two operations of the load (default 5);
#                   less writes more, and every node holds all of it
#   CHAOS_PORT      the host port of the load balancer (default 18097)
set -euo pipefail
export MSYS_NO_PATHCONV=1
cd "$(dirname "$0")/../.."
root="$(pwd -W 2>/dev/null || pwd)"

# seconds DURATION: "90s", "30m", "2h" or plain seconds.
seconds() {
  [[ "$1" =~ ^([0-9]+)([smh]?)$ ]] || { echo "chaos: FAIL bad duration: $1" >&2; return 1; }
  case "${BASH_REMATCH[2]}" in
    h) echo $((10#${BASH_REMATCH[1]} * 3600)) ;;
    m) echo $((10#${BASH_REMATCH[1]} * 60)) ;;
    *) echo $((10#${BASH_REMATCH[1]})) ;;
  esac
}
duration="$(seconds "${CHAOS_DURATION:-2h}")"
converge="$(seconds "${CHAOS_CONVERGE:-30m}")"
seed="${CHAOS_SEED:-$(date +%s)}"
pause="${CHAOS_PAUSE:-5}"
port="${CHAOS_PORT:-18097}"
[[ "$seed" =~ ^[0-9]+$ ]] || { echo "chaos: FAIL CHAOS_SEED is not a number: $seed"; exit 1; }

work=test/chaos/.work
tmp="$work/tmp"
proj="commandcenter-chaos-$$"
net="${proj}_default"
lb="http://localhost:$port"
reg="localhost:$port"
image=commandcenter:smoke-chaos
curlbox="$proj-curl"
awsbox="$proj-aws"
. test/smoke/s3-lib.sh

export CC_IMAGE="$image" CC_WORK="$root/$tmp" CC_PORT="$port" CC_SECRET_KEY=unset
dc() { docker compose -p "$proj" -f test/smoke/replication/compose.yaml "$@"; }
# dk: the host's docker with a login store of the test's own.
dk() { DOCKER_CONFIG="$root/$tmp/dockercfg" docker "$@"; }

loadpid="" faultpid=""
cleanup() {
  local p
  for p in $loadpid $faultpid; do kill "$p" 2>/dev/null || true; done
  wait 2>/dev/null || true
  docker rm -f "$curlbox" "$awsbox" >/dev/null 2>&1 || true
  dc down -v --remove-orphans >/dev/null 2>&1 || true
  { docker images --format '{{.Repository}}:{{.Tag}}' | awk -v r="$reg/" 'index($1, r) == 1' | xargs -r docker rmi; } >/dev/null 2>&1 || true
  rm -rf "$tmp" 2>/dev/null || true
}
trap cleanup EXIT
trap 'exit 130' INT TERM

rm -rf "$work" && mkdir -p "$tmp/dockercfg" "$tmp/img" "$tmp/disk"
chmod 777 "$tmp"
: > "$work/written.log"
: > "$work/docker-written.log"
: > "$work/deleted.log"
: > "$work/unknown.log"
: > "$work/load.log"
: > "$work/faults.log"

now() { date -u +%Y-%m-%dT%H:%M:%SZ; }
note() { echo "$(now) $*" | tee -a "$work/faults.log"; }
save_logs() {
  local s
  for s in cc1 cc2 cc3 lb postgres; do dc logs --no-color -t "$s" > "$work/$s.log" 2>&1 || true; done
}
fail() {
  save_logs
  echo "seed $seed; logs in $work/"
  echo "chaos: FAIL $*"
  exit 1
}
# incurl ARGS...: curl in the compose network (the nodes by name), $tmp as /work.
incurl() { docker exec "$curlbox" curl -s --max-time 60 "$@"; }
ready() { [ "$(incurl --max-time 5 -o /dev/null -w '%{http_code}' "http://$1:8081/-/api/status/ready")" = 200 ]; }
# replicas NODE: one line per replica as NODE lists them, "<id> <state> <alive>
# <backlog>" (the keys of an object come sorted).
replicas() {
  incurl -f -u admin:smoke-pass "http://$1:8081/-/api/replicas" | tr '{' '\n' |
    sed -n 's/.*"alive":\([a-z]*\),"backlog":\([0-9]*\),.*"id":"\([^"]*\)",.*"state":\"\([a-z]*\)".*/\3 \4 \1 \2/p'
}
# all_active NODE: exactly 3 replicas are not decommissioned, all active and live.
all_active() {
  local r
  r="$(replicas "$1" | grep -v ' decommissioned ')" || return 1
  [ "$(grep -c ' active true ' <<<"$r")" = 3 ] && [ "$(wc -l <<<"$r")" = 3 ]
}
replica_id() { docker run --rm -v "${proj}_$1-data:/d:ro" alpine:3.20 cat /d/replica-id 2>/dev/null; }
# poll SECONDS COMMAND...: COMMAND every second until it succeeds.
poll() {
  local end=$((SECONDS + $1))
  shift
  while ! "$@" >/dev/null 2>&1; do
    [ "$SECONDS" -lt "$end" ] || return 1
    sleep 1
  done
}

echo "chaos: seed $seed, duration ${duration}s, converge ${converge}s, project $proj"
s3_image # builds $image, sets hash (of smoke-pass) and secret
export CC_SECRET_KEY="$secret"
cat > "$tmp/config.yaml" <<EOF
anonymousRead: false
baseURL: "$lb"
maxUploadMiB: 2048
s3: { listen: ":9000" }
cluster: { replication: true, repairEvery: 2m }
users:
  - { name: admin, passwordHash: "$hash", roles: [admin] }
  - { name: ci, passwordHash: "$hash", roles: [deployer] }
roles:
  deployer: { write: [chaos, docker-hosted] }
repositories:
  - { name: chaos, format: raw, type: hosted, writePolicy: allow, anonymousRead: true }
  - { name: docker-hosted, format: docker, type: hosted, writePolicy: allow }
EOF
chmod 644 "$tmp/config.yaml"

dc up -d --quiet-pull >/dev/null 2>&1 || { dc up -d || fail "docker compose up"; }
docker run -d --name "$curlbox" --network "$net" -v "$root/$tmp:/work" --entrypoint sleep curlimages/curl:8.23.0 2000000 >/dev/null
poll 60 incurl -f "http://lb:$port/service/rest/v1/status" || fail "the load balancer does not answer"
for n in cc1 cc2 cc3; do poll 240 all_active "$n" || fail "no three active replicas on $n at the start"; done
read -r key_id key_secret <<<"$(incurl -f -u ci:smoke-pass -H 'X-Command-Center-UI: 1' -X POST "http://lb:$port/-/api/s3keys" |
  sed -n 's/.*"accessKeyId":"\([^"]*\)".*"secretAccessKey":"\([^"]*\)".*/\1 \2/p')"
[ -n "${key_id:-}" ] || fail "no S3 access key"
docker run -d --name "$awsbox" --network "$net" -v "$root/$tmp:/work" -w /work \
  -e AWS_ACCESS_KEY_ID="$key_id" -e AWS_SECRET_ACCESS_KEY="$key_secret" -e AWS_DEFAULT_REGION=us-east-1 -e AWS_MAX_ATTEMPTS=2 \
  --entrypoint sleep amazon/aws-cli 2000000 >/dev/null
# Parts of 5 MiB: the 15 MiB files of the load are uploaded in three.
docker exec "$awsbox" aws configure set default.s3.multipart_threshold 5MB
docker exec "$awsbox" aws configure set default.s3.multipart_chunksize 5MB
s3() { docker exec "$awsbox" timeout 120 aws --endpoint-url http://lb:9000 --cli-connect-timeout 5 --cli-read-timeout 60 "$@"; }
printf 'smoke-pass' | dk login "$reg" -u ci --password-stdin >/dev/null 2>&1 || fail "docker login"

# ---- load ----

stopping() { [ -e "$tmp/stop" ]; }
# record OP KEY RESULT
record() { echo "$(now) $1 $2 $3" >> "$work/load.log"; }
# why OUTPUT: "503" for a refusal without a quorum, else the error on one line.
why() {
  if grep -qE 'ServiceUnavailable|\(503\)|503 Service Unavailable' <<<"$1"; then
    echo 503
  else
    echo "error: $(tr '\r\n' '  ' <<<"$1" | tail -c 300)"
  fi
}
# put KEY SIZE OP COMMAND...: uploads SIZE random bytes as KEY with COMMAND
# (which reads /work/obj) and writes KEY and its sha256 down once acknowledged.
put() {
  local key="$1" size="$2" op="$3" out sum
  shift 3
  head -c "$size" /dev/urandom > "$tmp/obj"
  sum="$(sha256sum "$tmp/obj" | cut -d' ' -f1)"
  if out="$(s3 "$@" 2>&1)"; then
    echo "$key $sum" >> "$work/written.log"
    live+=("$key")
    record "$op" "$key" ok
  else
    record "$op" "$key" "$(why "$out")"
  fi
}
# remove: deletes one acknowledged key. A delete that was not acknowledged may
# or may not have happened: the key is checked neither way (unknown.log).
remove() {
  local i="$1" key out
  key="${live[$i]}"
  live=("${live[@]:0:$i}" "${live[@]:$((i + 1))}")
  if out="$(s3 s3api delete-object --bucket chaos --key "$key" 2>&1)"; then
    echo "$key" >> "$work/deleted.log"
    record delete "$key" ok
  else
    echo "$key" >> "$work/unknown.log"
    record delete "$key" "$(why "$out")"
  fi
}
# digests REF: the blobs of the manifest REF (a digest) of chaos/app and of
# the manifests it lists, one hex digest per line.
digests() {
  local body d
  body="$(incurl -f -H "Authorization: Bearer $tok" \
    -H 'Accept: application/vnd.docker.distribution.manifest.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json' \
    "http://lb:$port/v2/docker-hosted/chaos/app/manifests/$1")" || return 1
  echo "${1#sha256:}"
  if grep -qE '"manifests" *:' <<<"$body"; then
    for d in $(grep -oE 'sha256:[0-9a-f]{64}' <<<"$body"); do digests "$d" || return 1; done
  else
    grep -oE 'sha256:[0-9a-f]{64}' <<<"$body" | cut -d: -f2
  fi
}
# push TAG: builds a small image with new content and pushes it as TAG.
push() {
  local ref="$reg/docker-hosted/chaos/app:$1" out d tok blobs x
  head -c 65536 /dev/urandom > "$tmp/img/a.bin"
  printf 'FROM scratch\nCOPY a.bin /a.bin\n' > "$tmp/img/Dockerfile"
  docker build -q -t "$ref" "$tmp/img" >/dev/null 2>&1 || { record docker "$1" "error: docker build"; return 0; }
  if out="$(DOCKER_CONFIG="$root/$tmp/dockercfg" timeout 180 docker push "$ref" 2>&1)"; then
    d="$(sed -n 's/.*digest: \(sha256:[0-9a-f]*\).*/\1/p' <<<"$out" | tail -1)"
    # The manifest names the blobs the push left on the server.
    for _ in $(seq 30); do
      tok="$(incurl -f -u ci:smoke-pass "http://lb:$port/v2/token?service=$reg&scope=repository:docker-hosted/chaos/app:pull" | sed 's/.*"token":"\([^"]*\)".*/\1/')" || true
      if [ -n "$d" ] && blobs="$(digests "$d")"; then
        for x in $blobs; do echo "docker:$1@$d $x" >> "$work/docker-written.log"; done
        record docker "$1" ok
        break
      fi
      blobs=""
      sleep 2
    done
    [ -n "${blobs:-}" ] || record docker "$1" "error: pushed, but its manifest $d could not be read"
  else
    record docker "$1" "$(why "$out")"
  fi
  docker rmi "$ref" >/dev/null 2>&1 || true
}
# load: one operation after another until $tmp/stop. Of 100: 60 PutObject
# (1 KiB to 8 MiB, each power of two as likely as the next), 15 DeleteObject,
# 15 multipart uploads (15 MiB, three parts), 10 docker pushes.
load() {
  local n=0 r base size live=()
  RANDOM=$((seed + 1))
  while ! stopping; do
    n=$((n + 1))
    r=$((RANDOM % 100))
    [ "$r" -ge 60 ] && [ "$r" -lt 75 ] && [ "${#live[@]}" = 0 ] && r=0
    if [ "$r" -lt 60 ]; then
      base=$((1 << (10 + RANDOM % 13)))
      size=$((base + (RANDOM * 32768 + RANDOM) % base))
      put "put/$n" "$size" put s3api put-object --bucket chaos --key "put/$n" --body /work/obj
    elif [ "$r" -lt 75 ]; then
      remove $((RANDOM % ${#live[@]}))
    elif [ "$r" -lt 90 ]; then
      put "mp/$n" $((15 << 20)) multipart s3 cp --no-progress /work/obj "s3://chaos/mp/$n"
    else
      push "t$((RANDOM % 5))"
    fi
    sleep "$pause"
  done
}

# ---- faults ----

# nap SECONDS: sleeps, less when the test is stopping.
nap() {
  local i
  for ((i = 0; i < $1; i++)); do
    stopping && return
    sleep 1
  done
}
broken() {
  note "FAILED: $*"
  echo "$*" > "$tmp/failed"
  exit 1
}
back() {
  poll 300 ready "$1" || broken "$1 is not ready 300s after $2"
  note "$1 ready again"
}
# wipe NODE: the disk replacement of the smoke test's check 6: the node
# stopped, its replica decommissioned, its volume removed, started again on an
# empty one. Done once all replicas are active again: only then may the next
# disk go.
wipe() {
  local node="$1" old new code k="$2"
  for n in cc1 cc2 cc3; do poll 600 all_active "$n" || broken "not all replicas active on $n before wiping $node"; done
  old="$(replica_id "$node")" || broken "no replica id on $node"
  note "fault $k: wiping the disk of $node (replica $old)"
  dc logs --no-color -t "$node" > "$work/$node-before-wipe-$k.log" 2>&1 || true
  dc stop "$node" >/dev/null 2>&1 || broken "stop $node"
  code="$(incurl -o /dev/null -w '%{http_code}' -u admin:smoke-pass -H 'X-Command-Center-UI: 1' -X POST "http://lb:$port/-/api/replicas/$old/decommission")" || true
  [ "$code" = 200 ] || broken "decommission of $old answered $code"
  dc rm -f "$node" >/dev/null 2>&1 || broken "rm $node"
  docker volume rm "${proj}_$node-data" >/dev/null || broken "volume rm $node"
  dc up -d --no-deps "$node" >/dev/null 2>&1 || broken "up $node"
  back "$node" "its disk was wiped"
  new="$(replica_id "$node")" || broken "no new replica id on $node"
  [ "$new" != "$old" ] || broken "$node kept its replica id $old"
  poll 600 all_active "$node" || broken "replica $new of $node not active 600s after the wipe"
  note "$node: replica $new active"
}
# faults: one fault at a time until $tmp/stop. Every draw is made here, in the
# same order whatever happens, so the seed fixes the sequence: the gap
# (30..180s), the kind (10% disk, 45% kill, 45% network), the node and how
# long it stays down (20..120s).
faults() {
  local k=0 gap r node down n
  RANDOM=$seed
  while ! stopping; do
    gap=$((30 + RANDOM % 151))
    r=$((RANDOM % 100))
    node="cc$((1 + RANDOM % 3))"
    down=$((20 + RANDOM % 101))
    k=$((k + 1))
    nap "$gap"
    stopping && break
    for n in cc1 cc2 cc3; do ready "$n" || broken "$n is not ready before fault $k, without a fault on it"; done
    if [ "$r" -lt 10 ]; then
      wipe "$node" "$k"
    elif [ "$r" -lt 55 ]; then
      note "fault $k: kill $node for ${down}s"
      docker kill "$proj-$node-1" >/dev/null || broken "docker kill $node"
      nap "$down"
      docker start "$proj-$node-1" >/dev/null || broken "docker start $node"
      back "$node" "it was killed"
    else
      note "fault $k: $node off the network for ${down}s"
      docker network disconnect "$net" "$proj-$node-1" || broken "disconnect $node"
      nap "$down"
      docker network connect --alias "$node" "$net" "$proj-$node-1" || broken "connect $node"
      back "$node" "its network came back"
    fi
  done
  note "faults stopped after $k draws"
}

note "load and faults for ${duration}s (seed $seed)"
load &
loadpid=$!
faults &
faultpid=$!
end=$((SECONDS + duration))
while [ "$SECONDS" -lt "$end" ]; do
  [ ! -e "$tmp/failed" ] || fail "$(cat "$tmp/failed")"
  kill -0 "$loadpid" 2>/dev/null || fail "the load loop died"
  kill -0 "$faultpid" 2>/dev/null || fail "the fault loop died"
  sleep 5
done
touch "$tmp/stop"
wait "$faultpid" || fail "$(cat "$tmp/failed" 2>/dev/null || echo "the fault loop died")"
faultpid=""
wait "$loadpid" || fail "the load loop died"
loadpid=""

# ---- convergence ----

# count OP RESULT: how many operations of the load ended that way.
count() { awk -v o="$1" -v r="$2" '$2 == o && index($4, r) == 1' "$work/load.log" | wc -l | tr -d ' '; }
for op in put delete multipart docker; do
  echo "load $op: $(count "$op" ok) ok, $(count "$op" 503) without a quorum, $(count "$op" error:) failed"
done
for op in put delete multipart docker; do
  [ "$(count "$op" ok)" -gt 0 ] || fail "no $op succeeded: the run proves nothing about it"
done

# What must be there: "<key> <sha256>" of every acknowledged upload not deleted
# since, and the raw keys that must answer 200 (live) and 404 (deleted).
awk 'FILENAME == ARGV[1] { gone[$1]; next } !($1 in gone)' <(cat "$work/deleted.log" "$work/unknown.log") "$work/written.log" > "$work/live.log"
cat "$work/live.log" "$work/docker-written.log" > "$work/expected.log"
echo "checking $(wc -l < "$work/live.log") live objects, $(wc -l < "$work/docker-written.log") docker blobs, $(wc -l < "$work/deleted.log") deleted keys"
: > "$tmp/head.keys"
awk '{ print $1, 200 }' "$work/live.log" >> "$tmp/head.keys"
awk '{ print $1, 404 }' "$work/deleted.log" >> "$tmp/head.keys"

# check: one look at the cluster; what is wrong goes to $work/problems.log.
check() {
  local n r bad=0
  : > "$work/problems.log"
  for n in cc1 cc2 cc3; do
    if ! r="$(replicas "$n")" || [ -z "$r" ]; then
      echo "$n: GET /-/api/replicas failed" >> "$work/problems.log"
      bad=1
    elif ! all_active "$n" || grep -v ' decommissioned ' <<<"$r" | grep -qv ' 0$'; then
      grep -v ' decommissioned ' <<<"$r" | sed "s/^/$n lists (id state alive backlog): /" >> "$work/problems.log"
      bad=1
    fi
  done
  [ "$bad" = 0 ] || return 1 # hashing the disks waits for an empty backlog
  for n in cc1 cc2 cc3; do
    docker run --rm -v "${proj}_$n-data:/d:ro" alpine:3.20 sh -c 'cd /d/blobs/sha256 && find . -type f -exec sha256sum {} +' > "$tmp/disk/$n" ||
      { echo "$n: cannot read the disk" >> "$work/problems.log"; return 1; }
    # A disk line is "<hash of the content>  ./xx/yy/<name>".
    awk -v n="$n" 'FILENAME == ARGV[1] { name = $2; sub(/.*\//, "", name); have[name] = $1; next }
      !($2 in have) { print n ": missing " $1 " " $2; next }
      have[$2] != $2 { print n ": corrupt " $1 " " $2 " (content " have[$2] ")" }' \
      "$tmp/disk/$n" "$work/expected.log" >> "$work/problems.log"
    awk -v n="$n" '{ print "url = \"http://" n ":8081/repository/chaos/" $1 "\"" }' "$tmp/head.keys" > "$tmp/head.cfg"
    { docker exec "$curlbox" curl -s -I -K /work/head.cfg -w 'CODE %{http_code} %{url_effective}\n' || true; } |
      awk -v n="$n" 'FILENAME == ARGV[1] { want[$1] = $2; next }
        $1 == "CODE" { k = $3; sub(/.*\/repository\/chaos\//, "", k); got[k] = $2 }
        END { for (k in want) if (got[k] != want[k]) print n ": HEAD " k " answered " got[k] ", want " want[k] }' \
        "$tmp/head.keys" - >> "$work/problems.log"
  done
  [ ! -s "$work/problems.log" ]
}

echo "faults lifted; converging (bound ${converge}s)"
t0=$SECONDS
until check; do
  if [ $((SECONDS - t0)) -ge "$converge" ]; then
    echo "== still wrong after ${converge}s ($(wc -l < "$work/problems.log") lines, all in $work/problems.log)"
    head -40 "$work/problems.log"
    echo "== backlog per replica"
    replicas cc1 || true
    fail "not converged: $(grep -c ': missing ' "$work/problems.log" || true) missing and $(grep -c ': corrupt ' "$work/problems.log" || true) corrupt copies, $(grep -c ': HEAD ' "$work/problems.log" || true) wrong HEAD answers"
  fi
  sleep 10
done
save_logs
echo "converged in $((SECONDS - t0))s"
echo "seed $seed; logs in $work/"
echo "chaos: ok"
