#!/bin/sh
# Build, validate and launch the store workload on Antithesis.
#
#   scripts/launch.sh <max-compute-hours> [fault-tolerance] [description]
#
# Check the compute budget (antithesis/notes/PROGRESS.md) before each launch.
set -eu
# Images are pushed with the Antithesis service account's docker login, kept
# apart from the user's own docker config, whose gcloud helper cannot push
# to the tenant's registry.
if [ -z "${DOCKER_CONFIG:-}" ] && [ -d "$HOME/.antithesis/docker-config" ]; then
  export DOCKER_CONFIG="$HOME/.antithesis/docker-config"
fi
hours=${1:?max compute hours}
faults=${2:-high_availability}
desc=${3:-hull store workload}
cd "$(dirname "$0")/../config"
unset COMPOSE_FILE
docker compose build
docker compose down -v >/dev/null 2>&1 || true
snouty validate . --timeout 5m
commit=$(git rev-parse --short HEAD)
snouty launch --launcher basic_test --config . \
  --test-name hull-store \
  --description "$desc" \
  --max-compute-hours "$hours" \
  --fault-tolerance "$faults" \
  --fault-exclusions '^driver$' \
  --param attrs.workload=store \
  --param attrs.hull_commit="$commit" \
  --param attrs.plugin_version=0.1.1
