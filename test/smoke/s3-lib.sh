# Sourced by the S3 smoke tests (s3-smoke.sh, s3-backup-tools.sh), from the
# repository root: commandcenter with the S3-compatible API on :9000, its
# PostgreSQL and S3 access keys. The test sets name, net, vol, work, root
# and image before using it.
. test/postgres.sh

# s3_image: builds the image and sets hash (of the password smoke-pass, for
# the users of the test's configuration) and secret (the secret key).
s3_image() {
  docker build -q -t "$image" . >/dev/null
  hash="$(printf 'smoke-pass\n' | docker run --rm -i "$image" hash-password)"
  secret="$(head -c 32 /dev/urandom | base64)"
}
# s3_backend: the network, the data volume and PostgreSQL.
s3_backend() {
  docker network create "$net" >/dev/null
  docker volume create "$vol" >/dev/null
  docker run --rm -v "$vol:/data" --entrypoint chown alpine:3.20 65532:65532 /data
  start_postgres
}
# s3_node NAME ALIAS: a server on the data volume, configured by
# $work/config.yaml, ready when this returns.
s3_node() {
  docker run -d --name "$1" --network "$net" --network-alias "$2" --memory 128m \
    -e COMMANDCENTER_DATABASE_URL="$pg_url" -e COMMANDCENTER_SECRET_KEY="$secret" -v "$vol:/data" \
    -v "$root/$work/config.yaml:/etc/commandcenter/config.yaml:ro" "$image" >/dev/null
  for _ in $(seq 30); do docker exec "$1" commandcenter healthcheck >/dev/null 2>&1 && return; sleep 1; done
  echo "FAIL: $1 did not become ready"; docker logs "$1"; exit 1
}
curl_() { docker run --rm --network "$net" -v "$root/$work:/work" curlimages/curl:8.23.0 "$@"; }
# key USER: an S3 access key made by USER, as "id secret"
key() {
  curl_ -fsS -u "$1:smoke-pass" -H 'X-Command-Center-UI: 1' -X POST http://commandcenter:8081/-/api/s3keys |
    sed -n 's/.*"accessKeyId":"\([^"]*\)".*"secretAccessKey":"\([^"]*\)".*/\1 \2/p'
}
