#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Starts a sluice image with the hello-sluice example and runs one query
# against its SQLite source. Attaching that source LOADs an extension
# from the image, so the check fails when the extensions cannot be read.
#
# Usage: check-image-uid.sh <image> [uid]
#   Without uid the image runs as its own user (nonroot). With uid it
#   runs as uid:uid, the way Kubernetes runAsUser does.

set -euo pipefail

if [[ $# -lt 1 || $# -gt 2 ]]; then
  echo "usage: $0 <image> [uid]" >&2
  exit 1
fi
image="$1"
uid="${2:-}"

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
example="$repo_root/examples/hello-sluice"
work="$(mktemp -d)"
name="sluice-uid-check-$$"
port="${SLUICE_CHECK_PORT:-18080}"

cleanup() {
  docker rm -f "$name" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

python3 "$repo_root/examples/seed.py" "$example/seed.sql" "$work/data/shop.db"
chmod -R a+rX "$work"

run_args=(-d --name "$name" -p "127.0.0.1:$port:8080" -w /etc/sluice)
audit_owner=65532
if [[ -n "$uid" ]]; then
  # HOME stays /home/nonroot, which this user cannot read, as with a
  # Kubernetes runAsUser.
  run_args+=(--user "$uid:$uid" -e HOME=/home/nonroot)
  audit_owner="$uid"
fi

# The audit log needs a directory that only the running user can write.
docker run "${run_args[@]}" \
  --tmpfs "/var/lib/sluice/audit:uid=$audit_owner,gid=$audit_owner,mode=0700" \
  -v "$example/server.yaml:/etc/sluice/server.yaml:ro" \
  -v "$example/policies.d:/etc/sluice/policies.d:ro" \
  -v "$work/data:/etc/sluice/data:ro" \
  -e SLUICE_AUDIT__FILE__PATH=/var/lib/sluice/audit \
  -e SLUICE_APIKEY_PEPPER=hello-sluice-demo-pepper \
  -e SLUICE_AUDIT_GENESIS=hello-sluice-demo-genesis \
  -e SLUICE_APIKEY_HELLO_HASH=c0c9ab61795cbbb79767ef51dd0199cfbfd93ed4fd5fe767af1e81192f385153 \
  "$image" serve --config=/etc/sluice/server.yaml --policies-dir=/etc/sluice/policies.d \
  >/dev/null

fail() {
  echo "check-image-uid: $1" >&2
  docker logs "$name" >&2 || true
  exit 1
}

ready=""
for _ in $(seq 1 60); do
  if [[ "$(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null)" != "true" ]]; then
    fail "the container stopped"
  fi
  if curl -fsS --max-time 10 "http://127.0.0.1:$port/v1/ready" >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 1
done
[[ -n "$ready" ]] || fail "not ready after 60 seconds"

answer="$(curl -fsS --max-time 30 "http://127.0.0.1:$port/v1/query" \
  -H "X-Api-Key: sl_demo_hello.world" \
  -H "Content-Type: application/json" \
  -d '{"sql": "SELECT count(*) AS n FROM shop.main.customers"}')" || fail "the query failed"
case "$answer" in
  *'"row_count":1'*) ;;
  *) fail "unexpected answer: $answer" ;;
esac

echo "check-image-uid: ok (${uid:-image user})"
