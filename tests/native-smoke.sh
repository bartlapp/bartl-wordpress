#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Native procedure check for a development image, using Docker only.
# Exercises: initialization, restart, capture, publication, restore on an
# independent empty volume with upgrade 7.0.8 -> 7.1.4, application-password
# read of a private post, downgrade refusal and sticky mutation failure.
# This is a developer check, not package qualification.
set -euo pipefail
export MSYS_NO_PATHCONV=1

IMAGE=${IMAGE:-bartl-wordpress:dev}
P=bartl-smoke
NET=$P-net
REPO=rest:http://$P-backup:8000/inhalt/
LOGDIR=$(mktemp -d)

# Native Windows curl under Git Bash cannot open /dev/null when path
# conversion is disabled.
NULLDEV=/dev/null
case "$(uname -s)" in MINGW*|MSYS*) NULLDEV=NUL ;; esac

log() { printf '\n== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
  docker rm -f "$P-serve" "$P-backup" >/dev/null 2>&1 || true
  docker volume rm -f "$P-state" "$P-state2" "$P-state3" "$P-staging" "$P-config" "$P-bootstrap" "$P-backup-keys" "$P-repo" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
}
trap cleanup EXIT
cleanup

docker network create "$NET" >/dev/null
for v in state state2 state3 staging config bootstrap backup-keys repo; do docker volume create "$P-$v" >/dev/null; done

log "Inputs"
docker run --rm -v "$P-config:/c" -v "$P-bootstrap:/b" -v "$P-backup-keys:/k" -v "$P-state:/s1" -v "$P-state2:/s2" -v "$P-state3:/s3" -v "$P-staging:/st" \
  alpine:3.22 sh -euc '
    salt() { head -c 48 /dev/urandom | base64 | tr -d "\n/+=" ; }
    { echo "SITE_URL = http://localhost:18080"
      for k in AUTH_KEY SECURE_AUTH_KEY LOGGED_IN_KEY NONCE_KEY AUTH_SALT SECURE_AUTH_SALT LOGGED_IN_SALT NONCE_SALT; do echo "$k = $(salt)"; done
    } > /c/wordpress.conf
    echo admin > /b/username; salt > /b/password; echo admin@example.org > /b/email; echo Inhaltsdienst > /b/title
    salt > /k/password
    chown -R 1000:1000 /c /b /k /s1 /s2 /s3 /st; chmod 0400 /c/* /b/* /k/*'

docker run -d --name "$P-backup" --network "$NET" -v "$P-repo:/data" restic/rest-server:0.14.0 \
  rest-server --path /data --no-auth --append-only >/dev/null

# worker STATE VERSION COMMAND [extra docker args...]
worker() {
  local state=$1 version=$2 command=$3; shift 3
  docker run --rm --network "$NET" --read-only --tmpfs /run/bartl:uid=1000,gid=1000,mode=0700 --tmpfs /tmp:uid=1000,gid=1000 \
    -v "$P-$state:/data" -v "$P-config:/configuration:ro" -v "$P-bootstrap:/bootstrap:ro" \
    -e INSTALLATION_ID=lab -e INSTANCE_ID=inhalt -e VERSION="$version" -e OPERATION_ID="op-$RANDOM$RANDOM" \
    -e TERMINATION_LOG=/tmp/termination "$@" "$IMAGE" "$command" 2>"$LOGDIR/$command.log" | tail -n 1 || true
}
expect() { # expect JSON_LINE success|failure
  local line=$1 want=$2
  printf '%s\n' "$line"
  case "$want:$line" in
    success:*'"success":true'*|failure:*'"success":false'*) ;;
    *) tail -n 25 "$LOGDIR"/*.log >&2; fail "expected $want" ;;
  esac
}

wp() { docker exec "$P-serve" php /usr/local/lib/wp-cli/wp-cli.phar --path="/usr/local/lib/wordpress/$1" "${@:2}"; }

serve() { # serve STATE VERSION
  docker run -d --name "$P-serve" --network "$NET" --read-only --tmpfs /run/bartl:uid=1000,gid=1000,mode=0700 --tmpfs /tmp:uid=1000,gid=1000 \
    -p 18080:8080 -v "$P-$1:/data" -v "$P-config:/configuration:ro" \
    -e INSTALLATION_ID=lab -e INSTANCE_ID=inhalt -e VERSION="$2" -e TERMINATION_LOG=/tmp/termination "$IMAGE" serve >/dev/null
  for _ in $(seq 1 60); do
    curl -fsS -o "$NULLDEV" 'http://localhost:18080/?rest_route=/' 2>/dev/null && return 0
    sleep 2
  done
  docker logs "$P-serve" 2>&1 | tail -n 30
  fail "serving did not become ready"
}
stop_serve() {
  docker stop -t 120 "$P-serve" >/dev/null
  local code; code=$(docker inspect -f '{{.State.ExitCode}}' "$P-serve")
  docker rm "$P-serve" >/dev/null
  test "$code" = 0 || fail "serving did not stop cleanly (exit $code)"
}

log "1 Initialization without backup configuration (7.0.8)"
expect "$(worker state 7.0.8 prepare)" success

log "2 Serve, write private plan and upload"
serve state 7.0.8
# Anonymous reads of the private plan must fail.
PLAN=$(wp 7.0.8 post create --post_type=post --post_status=private --post_title=Speiseplan \
  --post_content="Pruefkennung SMOKE-1: Montag Linsensuppe" --porcelain)
docker exec "$P-serve" sh -c 'printf "Speiseplan als Datei\n" > /tmp/plan.txt'
wp 7.0.8 media import /tmp/plan.txt --porcelain >/dev/null
test "$(wp 7.0.8 post get "$PLAN" --field=post_status)" = private || fail "plan is not private"
ANON=$(curl -s -o "$NULLDEV" -w '%{http_code}' "http://localhost:18080/?rest_route=/wp/v2/posts/$PLAN")
test "$ANON" != 200 || fail "private plan readable anonymously"
stop_serve

log "3 Restart without backup access keeps state"
expect "$(worker state 7.0.8 prepare)" success
serve state 7.0.8
test "$(wp 7.0.8 post get "$PLAN" --field=post_title)" = Speiseplan || fail "state lost on restart"
stop_serve

log "4 Capture with stopped writers"
# Capture and publication share one operation identity, as in the controller.
CAPOP=op-capture-$RANDOM
expect "$(worker state 7.0.8 capture -v "$P-staging:/staging" -e SOURCE_STOPPED=true -e OPERATION_ID=$CAPOP)" success

log "4b A leftover unpublished capture does not block the next capture"
expect "$(worker state 7.0.8 capture -v "$P-staging:/staging" -e SOURCE_STOPPED=true -e OPERATION_ID=op-orphan)" success
expect "$(worker state 7.0.8 capture -v "$P-staging:/staging" -e SOURCE_STOPPED=true -e OPERATION_ID=$CAPOP)" success

log "5 Publish to append-only repository"
docker run --rm --network "$NET" -v "$P-backup-keys:/backup:ro" -e RESTIC_REPOSITORY="$REPO" -e RESTIC_PASSWORD_FILE=/backup/password \
  --entrypoint restic "$IMAGE" init >/dev/null
PUB=$(worker state 7.0.8 publish -e OPERATION_ID=$CAPOP -v "$P-staging:/staging" -v "$P-backup-keys:/backup:ro" -e RESTIC_REPOSITORY="$REPO" -e RESTIC_PASSWORD_FILE=/backup/password)
expect "$PUB" success

log "6 Restore on an independent empty volume and upgrade to 7.1.4"
RESTORE=$(worker state2 7.1.4 prepare -v "$P-backup-keys:/backup:ro" -e RESTIC_REPOSITORY="$REPO" -e RESTIC_PASSWORD_FILE=/backup/password)
expect "$RESTORE" success
printf '%s' "$RESTORE" | grep -q '"snapshot":"[a-f0-9]\{64\}"' || fail "restore did not report its snapshot"

log "7 Useful behavior after reconstruction: application-password read of the private plan"
serve state2 7.1.4
test "$(wp 7.1.4 core version)" = 7.1.4 || fail "core version"
wp 7.1.4 role create speiseplan-leser "Speiseplan lesen" >/dev/null
wp 7.1.4 cap add speiseplan-leser read read_private_posts >/dev/null
wp 7.1.4 user create portal portal@example.org --role=speiseplan-leser >/dev/null
APP=$(wp 7.1.4 user application-password create portal portal --porcelain)
# Application passwords require HTTPS; the TLS ingress sets this header.
BODY=$(curl -fsS -H 'X-Forwarded-Proto: https' -u "portal:$APP" "http://localhost:18080/?rest_route=/wp/v2/posts/$PLAN&context=view")
printf '%s' "$BODY" | grep -q 'SMOKE-1' || fail "plan content not readable with application password"
CODE=$(curl -s -o "$NULLDEV" -w '%{http_code}' -H 'X-Forwarded-Proto: https' -u "portal:$APP" -X POST -H 'Content-Type: application/json' \
  -d '{"title":"x"}' "http://localhost:18080/?rest_route=/wp/v2/posts/$PLAN")
test "$CODE" = 403 || test "$CODE" = 401 || fail "reader could modify plan (HTTP $CODE)"
test "$(wp 7.1.4 post list --post_type=attachment --format=count)" = 1 || fail "upload not restored"
stop_serve

log "8 Downgrade refused without mutation"
expect "$(worker state2 7.0.8 prepare)" failure
expect "$(worker state2 7.1.4 prepare)" success

log "9 Damaged configuration on empty state fails before mutation; failed mutation stays failed"
docker run --rm -v "$P-state3:/data" alpine:3.22 sh -c 'mkdir -p /data/.bartl && echo "{}" > /data/.bartl/mutation.json && chown -R 1000:1000 /data'
OUT=$(worker state3 7.1.4 prepare)
expect "$OUT" failure
printf '%s' "$OUT" | grep -q '"mutated":true' || fail "interrupted mutation not reported as mutated"

log "All native checks passed"
