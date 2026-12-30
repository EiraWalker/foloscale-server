#!/usr/bin/env bash
# Adapter for the pinned client's browser fixture. Its disposable feeds and
# databases are on the Linux runner's loopback interface.
set -euo pipefail
exec docker run --rm --network host \
  -e LISTEN_ADDR -e BASE_URL -e DATABASE_URL -e RUN_MIGRATIONS \
  -e CREATE_ADMIN -e ADMIN_USERNAME -e ADMIN_PASSWORD \
  -e FOLO_ENABLED -e FOLO_API_HOSTS -e FOLO_WEB_HOSTS \
  -e FOLO_SUBSCRIPTION_LIMIT -e FOLO_TRUSTED_RSSHUB_BASES -e FOLO_TRUSTED_FEED_BASES \
  -e FETCHER_ALLOW_PRIVATE_NETWORKS=0 -e FETCHER_ALLOW_PRIVATE_FEED_PROXY=0 \
  -e HTTP_CLIENT_TIMEOUT -e LOG_LEVEL -e POLLING_FREQUENCY -e BATCH_SIZE \
  "${FOLOSCALE_IMAGE:?Set the test image}" "$@"
