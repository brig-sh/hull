#!/bin/sh
# Run the gateway workload locally with coverage builds, per the local loop.
#
#   scripts/local.sh [seconds]           run with the eventually off
#   EVENTUALLY_AFTER_SECONDS=90 scripts/local.sh 150
#                                        run, then call the eventually
#
# Evidence lands in antithesis/runs/local-<timestamp>/ (git-ignored).
set -eu
cd "$(dirname "$0")/../config"
secs=${1:-300}
out=../../runs/local-$(date +%Y%m%d-%H%M%S)
mkdir -p "$out"
export COMPOSE_FILE=docker-compose.yaml:../docker-compose.coverage.yaml
if [ -n "${EVENTUALLY_AFTER_SECONDS:-}" ]; then export DISABLE_EVENTUALLY=; fi
docker compose down -v >/dev/null 2>&1 || true
docker compose up -d --build
docker compose exec -T driver /opt/antithesis/test/v1/main/first_start_workload
timeout 600 sh -c 'until docker compose exec -T driver grep -qs antithesis_setup /tmp/sdk.jsonl; do sleep 5; done' ||
  docker compose cp driver:/tmp/sdk.jsonl "$out/" 2>/dev/null || true
echo "setup complete; running for ${secs}s"
sleep "$secs"
docker compose cp driver:/tmp/sdk.jsonl "$out/sdk.jsonl" || true
docker compose logs --no-color > "$out/compose.log" 2>&1
docker compose ps -a > "$out/ps.txt"
docker compose stop
docker run --rm -v hull-gateway_coverage:/coverage -v "$(cd "$out" && pwd)":/out debian:trixie-slim \
  sh -c 'cp -r /coverage /out/' 2>/dev/null || true
cp "$out"/coverage/upstream/sdk-*.jsonl "$out"/ 2>/dev/null || true
docker compose down -v >/dev/null 2>&1 || true
echo "evidence in $out"
jq -rs '[.[].antithesis_assert // empty] | group_by(.message)[]
  | select(if .[0].assert_type == "sometimes" then any(.hit and .condition) | not
           else any(.hit and (.condition | not)) or (.[0].must_hit and (any(.hit) | not)) end)
  | "\(.[0].display_type)\t\(.[0].message)"' "$out"/sdk*.jsonl || true
