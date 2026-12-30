#!/usr/bin/env bash
# Compose adapter for the pinned client's browser fixture. The Linux runner's
# disposable databases and local feeds are on loopback.
set -euo pipefail
dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
export FOLOSCALE_IMAGE
FOLOSCALE_IMAGE=$(cat "$dir/fixture-image")
# The database service is omitted. This value only satisfies Compose interpolation.
export FOLOSCALE_DB_PASSWORD=fixture-unused
export MINIFLUX_ADMIN_USERNAME="$ADMIN_USERNAME" MINIFLUX_ADMIN_PASSWORD="$ADMIN_PASSWORD"
export MINIFLUX_BASE_URL="$BASE_URL"
export FOLO_WEB_HOSTS="${FOLO_WEB_HOSTS:-$LISTEN_ADDR}"
cat > "$dir/loopback.yaml" <<'YAML'
services:
  app:
    ports: !reset []
    network_mode: host
    restart: "no"
    environment:
      LISTEN_ADDR: "${LISTEN_ADDR:?}"
      DATABASE_URL: "${DATABASE_URL:?}"
      HTTP_CLIENT_TIMEOUT: "${HTTP_CLIENT_TIMEOUT:-2}"
      POLLING_FREQUENCY: "${POLLING_FREQUENCY:-1}"
      BATCH_SIZE: "${BATCH_SIZE:-200}"
    healthcheck:
      test: ["CMD", "/usr/local/bin/miniflux-folo", "-healthcheck", "http://${LISTEN_ADDR:?}/readyz"]
YAML
compose=(docker compose --project-name "foloscale-browser-$BASHPID" --file "$dir/compose.yaml" --file "$dir/loopback.yaml")
cleanup() { "${compose[@]}" down --remove-orphans >/dev/null 2>&1; }
trap cleanup EXIT
trap 'exit 0' TERM INT
"${compose[@]}" up -d --no-deps app
docker wait "$("${compose[@]}" ps -aq app)" &
wait "$!"
