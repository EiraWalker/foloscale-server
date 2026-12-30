#!/usr/bin/env bash
set -euo pipefail

input="oci-archive:$RUNNER_TEMP/foloscale.oci.tar"
immutable="sha-$GITHUB_SHA"
auth=$(mktemp -d)
trap 'rm -f "$auth/auth.json" "$auth/manifest.json"; rmdir "$auth"' EXIT
export REGISTRY_AUTH_FILE="$auth/auth.json"
printf '%s' "$GITHUB_TOKEN" | skopeo login --username "$GITHUB_ACTOR" --password-stdin ghcr.io
unset GITHUB_TOKEN

digest="sha256:$(skopeo inspect --raw "$input" | sha256sum | cut -d' ' -f1)"
publish() {
  skopeo copy --all --preserve-digests "$input" "docker://$IMAGE:$1"
  test "sha256:$(skopeo inspect --raw "docker://$IMAGE:$1" | sha256sum | cut -d' ' -f1)" = "$digest"
  printf '%s:%s @ %s\n' "$IMAGE" "$1" "$digest" | tee -a "$GITHUB_STEP_SUMMARY"
}

# Create the commit tag once even when retrying a run.
if skopeo inspect --raw "docker://$IMAGE:$immutable" > "$auth/manifest.json" 2>/dev/null; then
  test "sha256:$(sha256sum "$auth/manifest.json" | cut -d' ' -f1)" = "$digest"
  printf '%s:%s @ %s\n' "$IMAGE" "$immutable" "$digest" | tee -a "$GITHUB_STEP_SUMMARY"
else
  publish "$immutable"
fi

if [[ "$GITHUB_REF_TYPE" == tag ]]; then
  version=${GITHUB_REF_NAME#foloscale-}
  publish "$version"
  if [[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    publish latest
  fi
elif [[ "$(git ls-remote origin refs/heads/main | cut -f1)" == "$GITHUB_SHA" ]]; then
  publish main
fi
printf 'digest=%s\n' "$digest" >> "$GITHUB_OUTPUT"
