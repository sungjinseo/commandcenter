#!/usr/bin/env bash
# Renders the chart in deploy/helm/commandcenter with replication.enabled and
# checks the result with grep: a StatefulSet of 3 pods with a claim template
# each, the headless Service <fullname>-replicas with the cluster port, no
# cluster port on the Service, the read readiness path, the advertise URL and
# the refused settings (replicaCount 2, a shared claim, no secret key, ...).
# helm lint --strict runs on the replication values too.
#
# BASELINE_REF=<git ref> also renders the chart of that ref with the CI values
# (test/helm/values) and diffs it with the chart here: with replication off the
# output must not change. Without BASELINE_REF that diff is skipped.
#
# Uses helm from PATH, else the container image $HELM_IMAGE (alpine/helm).
set -euo pipefail
export MSYS_NO_PATHCONV=1
cd "$(dirname "$0")/../.."
root="$(pwd -W 2>/dev/null || pwd)"
chart=deploy/helm/commandcenter
vals=test/helm/values
work="test/helm/.work-$$"
helm_image="${HELM_IMAGE:-alpine/helm:3.22.1}"
fails=0

cleanup() { rm -rf "$work"; }
trap cleanup EXIT
mkdir -p "$work"

h() { # h <helm args>: paths relative to the repository root
  if command -v helm >/dev/null 2>&1; then
    helm "$@"
  else
    docker run --rm -v "$root":/w -w /w "$helm_image" "$@"
  fi
}

fail() { echo "FAIL: $*"; fails=$((fails + 1)); }
pass() { echo "ok: $*"; }

# doc <kind> <name> <file>: the rendered document of that kind and name.
doc() {
  awk -v kind="$1" -v name="$2" '
    function flush() { if (d ~ ("\nkind: " kind "\n") && d ~ ("\nmetadata:\n  name: " name "\n")) printf "%s", d; d = "\n" }
    BEGIN { d = "\n" }
    /^---/ { flush(); next }
    { d = d $0 "\n" }
    END { flush() }' "$3"
}

# has <description> <file> <fixed string>; hasnt likewise.
has() { if grep -qF -- "$3" "$2"; then pass "$1"; else fail "$1: no \"$3\""; fi; }
hasnt() { if grep -qF -- "$3" "$2"; then fail "$1: has \"$3\""; else pass "$1"; fi; }

render() { # render <out> <helm flags>
  local out="$1"; shift
  h template cc "$chart" "$@" >"$out"
}

# refused <description> <message> <helm flags>: rendering fails with that message.
refused() {
  local what="$1" msg="$2"; shift 2
  local out
  if out="$(h template cc "$chart" "$@" 2>&1)"; then
    fail "$what: rendered"
  elif grep -qF -- "$msg" <<<"$out"; then
    pass "$what"
  else
    fail "$what: $out"
  fi
}

rep=(-f "$vals/required.yaml" -f "$vals/replication.yaml")

echo "== helm lint"
for flags in "-f $vals/required.yaml" "-f $vals/required.yaml -f $vals/replication.yaml" \
  "-f $vals/required.yaml -f $vals/full.yaml -f $vals/replication.yaml"; do
  # shellcheck disable=SC2086
  if h lint --strict "$chart" $flags >"$work/lint.txt" 2>&1; then pass "lint $flags"; else fail "lint $flags"; cat "$work/lint.txt"; fi
done

echo "== replication on"
r="$work/replication.yaml"
render "$r" "${rep[@]}"
doc StatefulSet cc-commandcenter "$r" >"$work/sts.yaml"
doc Service cc-commandcenter "$r" >"$work/svc.yaml"
doc Service cc-commandcenter-replicas "$r" >"$work/headless.yaml"
doc PodDisruptionBudget cc-commandcenter "$r" >"$work/pdb.yaml"
doc NetworkPolicy cc-commandcenter "$r" >"$work/netpol.yaml"
doc Secret cc-commandcenter-config "$r" >"$work/config.yaml"
has "StatefulSet of 3" "$work/sts.yaml" "  replicas: 3"
has "pods start together" "$work/sts.yaml" "podManagementPolicy: Parallel"
has "pod names under the headless Service" "$work/sts.yaml" "serviceName: cc-commandcenter-replicas"
has "a claim per pod" "$work/sts.yaml" "volumeClaimTemplates:"
has "the claim is ReadWriteOnce" "$work/sts.yaml" "- ReadWriteOnce"
has "readiness reads" "$work/sts.yaml" "path: /-/api/status/ready"
hasnt "readiness is not the write quorum" "$work/sts.yaml" "path: /service/rest/v1/status/writable"
has "POD_NAME" "$work/sts.yaml" "fieldPath: metadata.name"
has "replication from the environment" "$work/sts.yaml" "name: COMMANDCENTER_CLUSTER_REPLICATION"
has "listen from the environment" "$work/sts.yaml" 'value: ":8082"'
has "advertise URL" "$work/sts.yaml" 'value: "http://$(POD_NAME).cc-commandcenter-replicas.default.svc:8082"'
has "cluster port on the pod" "$work/sts.yaml" "containerPort: 8082"
has "secret key" "$work/sts.yaml" "name: COMMANDCENTER_SECRET_KEY"
hasnt "no shared claim" "$work/sts.yaml" "claimName:"
if grep -q '^kind: Deployment$' "$r"; then fail "no Deployment"; else pass "no Deployment"; fi
if grep -q '^kind: PersistentVolumeClaim$' "$r"; then fail "no shared PersistentVolumeClaim"; else pass "no shared PersistentVolumeClaim"; fi
has "headless" "$work/headless.yaml" "clusterIP: None"
has "peers find unready pods" "$work/headless.yaml" "publishNotReadyAddresses: true"
has "headless cluster port" "$work/headless.yaml" "port: 8082"
hasnt "headless has no http port" "$work/headless.yaml" "port: 8081"
has "Service http port" "$work/svc.yaml" "port: 8081"
hasnt "Service has no cluster port" "$work/svc.yaml" "8082"
has "PodDisruptionBudget" "$work/pdb.yaml" "maxUnavailable: 1"
has "NetworkPolicy cluster port" "$work/netpol.yaml" "port: cluster"
has "NetworkPolicy http port" "$work/netpol.yaml" "port: http"
awk '/^  config.yaml: /{print $2}' "$work/config.yaml" | base64 -d >"$work/config.txt"
has "config: replication" "$work/config.txt" "replication: true"
has "config: cluster listen" "$work/config.txt" 'listen: :8082'
has "config: dataDir on the pod's volume" "$work/config.txt" "dataDir: /data"
if grep -q 'cc-commandcenter-test-replicas' "$r"; then pass "chart test of the replicas"; else fail "chart test of the replicas"; fi
for i in 0 1 2; do
  has "chart test reaches pod $i" "$r" "http://cc-commandcenter-$i.cc-commandcenter-replicas.default.svc:8081/service/rest/v1/status/writable"
done

echo "== replication on, other settings"
render "$work/five.yaml" "${rep[@]}" --set replicaCount=5
doc StatefulSet cc-commandcenter "$work/five.yaml" >"$work/sts5.yaml"
has "replicaCount 5" "$work/sts5.yaml" "  replicas: 5"
render "$work/tls.yaml" "${rep[@]}" --set replication.tls.secretName=cc-cluster-tls --set replication.port=9443
doc StatefulSet cc-commandcenter "$work/tls.yaml" >"$work/sts-tls.yaml"
has "TLS: https advertise URL" "$work/sts-tls.yaml" 'value: "https://$(POD_NAME).cc-commandcenter-replicas.default.svc:9443"'
has "TLS: the Secret" "$work/sts-tls.yaml" "secretName: cc-cluster-tls"
doc Secret cc-commandcenter-config "$work/tls.yaml" | awk '/^  config.yaml: /{print $2}' | base64 -d >"$work/config-tls.txt"
has "TLS: cert file" "$work/config-tls.txt" "certFile: /etc/commandcenter-cluster-tls/tls.crt"
has "TLS: CA file" "$work/config-tls.txt" "caFile: /etc/commandcenter-cluster-tls/ca.crt"
has "TLS: port" "$work/config-tls.txt" "listen: :9443"
render "$work/full-rep.yaml" -f "$vals/required.yaml" -f "$vals/full.yaml" -f "$vals/replication.yaml"
doc Service cc-commandcenter "$work/full-rep.yaml" >"$work/svc-full.yaml"
hasnt "full values: Service has no cluster port" "$work/svc-full.yaml" "8082"
doc NetworkPolicy cc-commandcenter "$work/full-rep.yaml" >"$work/netpol-full.yaml"
has "full values: NetworkPolicy s3 port" "$work/netpol-full.yaml" "port: s3"
doc Ingress cc-commandcenter "$work/full-rep.yaml" >"$work/ingress-full.yaml"
has "full values: Ingress" "$work/ingress-full.yaml" "kind: Ingress"
hasnt "full values: Ingress has no cluster port" "$work/ingress-full.yaml" "8082"
hasnt "full values: Ingress goes to the Service only" "$work/ingress-full.yaml" "cc-commandcenter-replicas"
doc HTTPRoute cc-commandcenter "$work/full-rep.yaml" >"$work/route-full.yaml"
has "full values: HTTPRoute" "$work/route-full.yaml" "kind: HTTPRoute"
hasnt "full values: HTTPRoute has no cluster port" "$work/route-full.yaml" "8082"
render "$work/existing.yaml" --set config.existingSecret=commandcenter-config -f "$vals/replication.yaml"
doc StatefulSet cc-commandcenter "$work/existing.yaml" >"$work/sts-existing.yaml"
has "config.existingSecret: replication from the environment" "$work/sts-existing.yaml" "name: COMMANDCENTER_CLUSTER_REPLICATION"
has "config.existingSecret: listen from the environment" "$work/sts-existing.yaml" "name: COMMANDCENTER_CLUSTER_LISTEN"

echo "== refused"
refused "replicaCount 2" "replication needs replicaCount >= 3" "${rep[@]}" --set replicaCount=2
refused "existingClaim" "replication.enabled gives every pod a volume of its own" "${rep[@]}" --set persistence.existingClaim=shared
refused "ReadWriteMany" "replication.enabled gives every pod a volume of its own" "${rep[@]}" --set "persistence.accessModes={ReadWriteMany}"
refused "no secret key" "replication needs the secret key" -f "$vals/required.yaml" --set replication.enabled=true
refused "port taken" "replication.port must differ" "${rep[@]}" --set replication.port=8081

if [ -n "${BASELINE_REF:-}" ]; then
  echo "== replication off: the same output as $BASELINE_REF"
  mkdir -p "$work/base"
  git archive "$BASELINE_REF" "$chart" | tar -x -C "$work/base"
  i=0
  for flags in "-f $vals/required.yaml" "-f $vals/required.yaml -f $vals/full.yaml" \
    "--set config.existingSecret=commandcenter-config --set serviceAccount.create=false --set persistence.storageClass=fast" \
    "-f $vals/required.yaml -f $vals/ha.yaml" "-f $vals/required.yaml -f $vals/full.yaml -f $vals/ha.yaml" \
    "-f $vals/required.yaml --set replicaCount=3 --set persistence.accessModes={ReadWriteMany}"; do
    i=$((i + 1))
    # shellcheck disable=SC2086
    h template cc "$work/base/$chart" $flags >"$work/before-$i.yaml"
    # shellcheck disable=SC2086
    h template cc "$chart" $flags >"$work/after-$i.yaml"
    # The PostgreSQL password is random on every render.
    sed -i -E 's/^(  (password|url): ).*/\1<random>/' "$work/before-$i.yaml" "$work/after-$i.yaml"
    if diff -u "$work/before-$i.yaml" "$work/after-$i.yaml"; then pass "unchanged: $flags"; else fail "changed: $flags"; fi
  done
fi

if [ "$fails" -gt 0 ]; then
  echo "$fails check(s) failed"
  exit 1
fi
echo "all checks passed"
