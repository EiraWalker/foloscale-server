#!/usr/bin/env bash
# Run on a disposable Linux host with PostgreSQL fixture databases for the browser test.
set -euo pipefail

image=${1:?Usage: deploy/test-container.sh IMAGE [FOLO_CLIENT_CHECKOUT]}
client=${2:-}
deploy_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
test_dir=$(mktemp -d)
project="foloscale-acceptance-$BASHPID"
compose=(docker compose --project-name "$project" --project-directory "$test_dir" --file "$test_dir/compose.yaml")
cleanup() {
  if ! "${compose[@]}" down --volumes --remove-orphans >/dev/null 2>&1; then
    printf 'Could not remove Compose test project %s\n' "$project" >&2
  fi
  rm -f "$test_dir/compose.yaml" "$test_dir/run-fixture-container.sh" "$test_dir/fixture-image" "$test_dir/loopback.yaml"
  rmdir "$test_dir"
}
cp "$deploy_dir/compose.yaml" "$test_dir/compose.yaml"
trap cleanup EXIT

port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
export FOLOSCALE_PORT="$port" FOLOSCALE_IMAGE="$image"
export FOLOSCALE_DB_PASSWORD="$(openssl rand -hex 24)" MINIFLUX_ADMIN_PASSWORD="$(openssl rand -hex 24)"
export MINIFLUX_ADMIN_USERNAME=compose-acceptance@example.test
"${compose[@]}" up -d --wait --wait-timeout 90
origin="http://localhost:$port"
curl -fsS "$origin/readyz" >/dev/null
curl -fsS "$origin/folo/healthz" >/dev/null
curl -fsS "$origin/folo/connect" >/dev/null
curl -fsS -H "Accept: text/html" "$origin/timeline/articles" | python3 -c 'import sys; assert "env_injection" in sys.stdin.read(), "Built-in Folo Web missing"'
python3 - "$origin" <<'PY'
import json
import os
import sys
from urllib.request import Request, urlopen

origin = sys.argv[1]
creds = {"email": os.environ["MINIFLUX_ADMIN_USERNAME"], "password": os.environ["MINIFLUX_ADMIN_PASSWORD"]}
request = Request(origin + "/better-auth/sign-in/email", data=json.dumps(creds).encode(), headers={"Content-Type": "application/json"})
with urlopen(request, timeout=10) as response:
    assert response.status == 200
    assert any("session_token=fs_" in value for value in response.headers.get_all("Set-Cookie", []))
PY
"${compose[@]}" restart app
"${compose[@]}" up -d --wait --wait-timeout 90
curl -fsS "$origin/folo/healthz" >/dev/null
printf 'Fresh public Compose started PostgreSQL and the image; health, embedded Web, sign-in and restart passed.\n'

if [[ -n "$client" ]]; then
  cp "$deploy_dir/run-fixture-container.sh" "$test_dir/run-fixture-container.sh"
  printf '%s\n' "$image" > "$test_dir/fixture-image"
  export FOLOSCALE_BIN="$test_dir/run-fixture-container.sh"
  export FOLO_WEB_ALL_UI=1 FOLOSCALE_WEB_CLI="$client/apps/cli/dist/index.js"
  node "$client/scripts/test-foloscale-web.mjs" /srv/folo-web
fi
