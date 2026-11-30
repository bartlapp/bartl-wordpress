#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Package check on a disposable single-node K3s in Docker. Installs the chart
# with the controller, initializes, writes a private plan, requests a backup
# through the application interface, reconstructs it in an independent
# namespace with an upgrade, and exercises stop, interrupted capture and a
# failed-observation case. Developer check, not release qualification.
set -euo pipefail
export MSYS_NO_PATHCONV=1

IMAGE=${IMAGE:-bartl-wordpress:dev}
P=bartl-e2e
NET=$P-net
K3S_IMAGE=rancher/k3s:v1.36.5-k3s1
HELM_IMAGE=alpine/helm:4.0.0
WORK=$(mktemp -d)
# Native Windows tools under Git Bash need Windows paths; elsewhere identity.
hostpath() { if command -v cygpath >/dev/null; then cygpath -w "$1"; else printf '%s' "$1"; fi; }
KUBECONFIG=$(hostpath "$WORK/kubeconfig")
export KUBECONFIG
KEEP=${KEEP:-}

log() { printf '\n== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; kubectl get wpapp -A -o wide >&2 || true; exit 1; }

cleanup() {
  test -n "$KEEP" && { printf 'Kept cluster; KUBECONFIG=%s\n' "$KUBECONFIG"; return; }
  docker rm -f "$P-k3s" "$P-registry" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
}
trap cleanup EXIT
docker rm -f "$P-k3s" "$P-registry" >/dev/null 2>&1 || true
docker network rm "$NET" >/dev/null 2>&1 || true

log "Cluster and registry"
docker network create "$NET" >/dev/null
docker run -d --name "$P-registry" --network "$NET" -p 15000:5000 registry:2 >/dev/null
cat > "$WORK/registries.yaml" <<EOF
mirrors:
  "registry.local:5000":
    endpoint: ["http://$P-registry:5000"]
EOF
docker run -d --name "$P-k3s" --network "$NET" --privileged -p 16443:6443 \
  -v "$(hostpath "$WORK/registries.yaml"):/etc/rancher/k3s/registries.yaml:ro" \
  "$K3S_IMAGE" server --disable=traefik --disable=metrics-server --tls-san=127.0.0.1 --tls-san="$P-k3s" >/dev/null
for _ in $(seq 1 60); do
  docker exec "$P-k3s" test -s /etc/rancher/k3s/k3s.yaml 2>/dev/null && break
  sleep 2
done
docker exec "$P-k3s" cat /etc/rancher/k3s/k3s.yaml | sed 's#https://127.0.0.1:6443#https://127.0.0.1:16443#' > "$WORK/kubeconfig"
docker exec "$P-k3s" cat /etc/rancher/k3s/k3s.yaml | sed "s#https://127.0.0.1:6443#https://$P-k3s:6443#" > "$WORK/kubeconfig-net"
for _ in $(seq 1 60); do
  test -n "$(kubectl get nodes -o name 2>/dev/null)" && break
  sleep 2
done
kubectl wait node --all --for=condition=Ready --timeout=180s >/dev/null
for _ in $(seq 1 60); do
  kubectl get storageclass local-path >/dev/null 2>&1 && kubectl -n default get serviceaccount default >/dev/null 2>&1 && break
  sleep 2
done

docker tag "$IMAGE" localhost:15000/bartl-wordpress:dev
docker push -q localhost:15000/bartl-wordpress:dev >/dev/null
DIGEST=$(docker inspect --format '{{index .RepoDigests 0}}' localhost:15000/bartl-wordpress:dev | sed 's/.*@//')
PINNED="registry.local:5000/bartl-wordpress@$DIGEST"
echo "image $PINNED"

helm() {
  docker run --rm --network "$NET" -v "$(hostpath "$WORK"):/work" \
    -v "$(hostpath "$PWD/chart"):/chart:ro" -e KUBECONFIG=/work/kubeconfig-net "$HELM_IMAGE" "$@"
}

log "Backup endpoint (append-only rest-server)"
kubectl create namespace backup >/dev/null
kubectl -n backup create deployment rest --image=restic/rest-server:0.14.0 --port=8000 \
  -- rest-server --path /data --no-auth --append-only >/dev/null
kubectl -n backup expose deployment rest --port=8000 >/dev/null
kubectl -n backup rollout status deployment/rest --timeout=180s >/dev/null
REPO=rest:http://rest.backup.svc.cluster.local:8000/inhalt/

secret_values() { head -c 48 /dev/urandom | base64 | tr -d '\n/+='; }
CONF="$WORK/wordpress.conf"
{
  echo "SITE_URL = https://inhalt.lab.example"
  for k in AUTH_KEY SECURE_AUTH_KEY LOGGED_IN_KEY NONCE_KEY AUTH_SALT SECURE_AUTH_SALT LOGGED_IN_SALT NONCE_SALT; do
    echo "$k = $(secret_values)"
  done
} > "$CONF"
RESTIC_PW=$(secret_values)

# inputs NAMESPACE: claims and Secrets an administrator provides.
inputs() {
  local ns=$1
  kubectl create namespace "$ns" >/dev/null
  for c in state staging; do
    kubectl -n "$ns" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: $c}
spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}
EOF
  done
  kubectl -n "$ns" create secret generic wordpress-configuration --from-file=wordpress.conf="$(hostpath "$CONF")" >/dev/null
  kubectl -n "$ns" create secret generic wordpress-bootstrap --from-literal=username=admin \
    --from-literal=password="$(secret_values)" --from-literal=email=admin@example.org --from-literal=title=Inhaltsdienst >/dev/null
  for role in reader writer; do
    kubectl -n "$ns" create secret generic "wordpress-backup-$role" --from-literal=password="$RESTIC_PW" \
      --from-literal=username="$role" --from-literal=restPassword=unused >/dev/null
  done
}

# install NAMESPACE VERSION [extra helm args]
install() {
  local ns=$1 version=$2; shift 2
  helm upgrade --install wordpress /chart -n "$ns" --set image="$PINNED" --set identity.installation=lab \
    --set identity.instance=inhalt --set version="$version" --set claim=state --set stagingClaim=staging \
    --set configurationSecret=wordpress-configuration --set bootstrapSecret=wordpress-bootstrap \
    --set backup.repository="$REPO" --set backup.readerSecret=wordpress-backup-reader \
    --set backup.writerSecret=wordpress-backup-writer "$@" >/dev/null
}

# current NAMESPACE TYPE STATUS: condition at the current generation.
current() {
  kubectl -n "$1" get wpapp wordpress -o json | python -c "
import json,sys
a=json.load(sys.stdin); g=a['metadata']['generation']; s=a.get('status',{})
c=[c for c in s.get('conditions',[]) if c['type']=='$2']
ok=s.get('observedGeneration')==g and c and c[0]['observedGeneration']==g and c[0]['status']=='$3'
sys.exit(0 if ok else 1)"
}
await() { # await NAMESPACE TYPE STATUS SECONDS
  for _ in $(seq 1 $(( $4 / 3 ))); do current "$1" "$2" "$3" && return 0; sleep 3; done
  kubectl -n "$1" get wpapp wordpress -o yaml | sed -n '/^status:/,$p' >&2
  fail "$1: $2 did not become $3"
}
await_backup() { # await_backup NAMESPACE REQUEST
  for _ in $(seq 1 100); do
    r=$(kubectl -n "$1" get wpapp wordpress -o jsonpath='{.status.backup.request}/{.status.backup.success}')
    case "$r" in
      "$2/true") return 0 ;;
      "$2/false")
        kubectl -n "$1" get wpapp wordpress -o jsonpath='{.status.backup.message}' >&2
        kubectl -n "$1" logs -l wordpress.bartl.sh/role=publish --tail=30 >&2 || true
        kubectl -n "$1" logs -l wordpress.bartl.sh/role=capture --tail=30 >&2 || true
        fail "$1: backup $2 failed" ;;
    esac
    sleep 3
  done
  fail "$1: backup $2 not completed"
}
wp() { # wp NAMESPACE VERSION ARGS
  local ns=$1 v=$2; shift 2
  kubectl -n "$ns" exec deploy/wordpress -- php /usr/local/lib/wp-cli/wp-cli.phar --path="/usr/local/lib/wordpress/$v" "$@"
}

log "Repository initialization (administrator step)"
kubectl create namespace tools >/dev/null
kubectl -n tools run init --restart=Never --image="$PINNED" --command \
  --env=RESTIC_REPOSITORY="$REPO" --env=RESTIC_PASSWORD="$RESTIC_PW" --env=HOME=/tmp -- restic init >/dev/null
kubectl -n tools wait pod/init --for=jsonpath='{.status.phase}'=Succeeded --timeout=180s >/dev/null

log "A: install 7.0.8 on empty claims with an empty repository"
inputs wp-a
install wp-a 7.0.8
await wp-a Ready True 600
PLAN=$(wp wp-a 7.0.8 post create --post_status=private --post_title=Speiseplan \
  --post_content="Pruefkennung E2E-1: Dienstag Gemuesecurry" --porcelain)
echo "plan $PLAN"

log "A: backup request through the application interface"
kubectl -n wp-a annotate wpapp wordpress wordpress.bartl.sh/backup-request=req-1 --overwrite >/dev/null
await_backup wp-a req-1
await wp-a Ready True 300
SNAP=$(kubectl -n wp-a get wpapp wordpress -o jsonpath='{.status.backup.snapshot}')
echo "snapshot $SNAP"

log "A: the backup requester may only set its annotation"
AS=system:serviceaccount:wp-a:wordpress-requester
kubectl -n wp-a annotate wpapp wordpress wordpress.bartl.sh/backup-request=req-policy --overwrite --as="$AS" >/dev/null   || fail "requester could not submit a request"
await_backup wp-a req-policy
if kubectl -n wp-a patch wpapp wordpress --as="$AS" --type=merge -p '{"spec":{"replicas":0}}' >/dev/null 2>&1; then
  fail "requester changed the application spec"
fi

log "A: capture interrupted by stop resumes on start without new prepare"
kubectl -n wp-a annotate wpapp wordpress wordpress.bartl.sh/backup-request=req-2 --overwrite >/dev/null
sleep 2
install wp-a 7.0.8 --set replicas=0
await wp-a Stopped True 300
install wp-a 7.0.8 --set replicas=1
await wp-a Ready True 300
kubectl -n wp-a get wpapp wordpress -o jsonpath='{.status.conditions[?(@.type=="Failed")].status}' | grep -qx False \
  || fail "interrupted capture made the target fail"
test "$(wp wp-a 7.0.8 post get "$PLAN" --field=post_title)" = Speiseplan || fail "state lost"

log "A: stop for retirement before reconstruction"
install wp-a 7.0.8 --set replicas=0
await wp-a Stopped True 300

log "B: reconstruct on independent claims with upgrade to 7.1.4"
inputs wp-b
install wp-b 7.1.4
await wp-b Ready True 900
test "$(kubectl -n wp-b get wpapp wordpress -o jsonpath='{.status.preparedVersion}')" = 7.1.4 || fail "not prepared at 7.1.4"
test "$(wp wp-b 7.1.4 core version)" = 7.1.4 || fail "core version"
wp wp-b 7.1.4 post get "$PLAN" --field=post_content | grep -q E2E-1 || fail "plan not reconstructed"

log "B: new work and a subsequent usable backup"
wp wp-b 7.1.4 post update "$PLAN" --post_content="Pruefkennung E2E-2: Mittwoch Kaesespaetzle" >/dev/null
kubectl -n wp-b annotate wpapp wordpress wordpress.bartl.sh/backup-request=req-b1 --overwrite >/dev/null
await_backup wp-b req-b1

log "C: failed observation never initializes (unreadable repository credentials)"
inputs wp-c
kubectl -n wp-c delete secret wordpress-backup-reader >/dev/null
kubectl -n wp-c create secret generic wordpress-backup-reader --from-literal=password=wrong \
  --from-literal=username=reader --from-literal=restPassword=unused >/dev/null
install wp-c 7.1.4
for _ in $(seq 1 100); do
  r=$(kubectl -n wp-c get wpapp wordpress -o jsonpath='{.status.conditions[?(@.type=="Failed")].reason}')
  test -n "$r" && break
  sleep 3
done
test "$r" = PrepareFailed || fail "expected PrepareFailed, got '$r'"
kubectl -n wp-c get deploy wordpress -o jsonpath='{.spec.replicas}' | grep -qx 0 || fail "wp-c serves without state"

log "All package checks passed (snapshot $SNAP)"
