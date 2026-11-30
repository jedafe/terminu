#!/usr/bin/env bash
# Ref: .teos/roadmaps/ROADMAP-V1.md 4.02 — tag-release publication for the
# OCI artifact. Workflow and local rehearsal share the same tag/push logic.
set -euo pipefail

usage() {
	echo "usage: $0 <local-image> <repository> <tag> [--dry-run]" >&2
	exit 2
}
[[ $# -ge 3 ]] || usage
LOCAL_IMAGE="$1"
REPOSITORY="$2"
TAG="$3"
DRY_RUN="${4:-}"
[[ -n "$LOCAL_IMAGE" && -n "$REPOSITORY" && -n "$TAG" ]] || usage
[[ "$DRY_RUN" == "" || "$DRY_RUN" == "--dry-run" ]] || usage
command -v docker >/dev/null || { echo "docker is required" >&2; exit 2; }
docker image inspect "$LOCAL_IMAGE" >/dev/null 2>&1 || {
	echo "local image not found: $LOCAL_IMAGE" >&2
	exit 1
}

REGISTRY="${GHCR_REGISTRY:-ghcr.io}"
REPOSITORY="${REPOSITORY,,}"
IMAGE="${REGISTRY}/${REPOSITORY}"
USER_NAME="${GHCR_USER:-${GITHUB_ACTOR:-}}"

if [[ "$DRY_RUN" == "--dry-run" ]]; then
	echo "would login: docker login $REGISTRY -u '${USER_NAME:-<actor>}' --password-stdin"
	echo "would run: docker tag '$LOCAL_IMAGE' '$IMAGE:$TAG'"
	echo "would run: docker tag '$LOCAL_IMAGE' '$IMAGE:latest'"
	echo "would run: docker push '$IMAGE:$TAG'"
	echo "would run: docker push '$IMAGE:latest'"
	exit 0
fi

[[ -n "$USER_NAME" ]] || { echo "GHCR_USER or GITHUB_ACTOR is required" >&2; exit 2; }
[[ -n "${GHCR_TOKEN:-${GH_TOKEN:-}}" ]] || { echo "GHCR_TOKEN or GH_TOKEN is required" >&2; exit 2; }
TOKEN="${GHCR_TOKEN:-${GH_TOKEN:-}}"

echo "$TOKEN" | docker login "$REGISTRY" -u "$USER_NAME" --password-stdin
docker tag "$LOCAL_IMAGE" "$IMAGE:$TAG"
docker tag "$LOCAL_IMAGE" "$IMAGE:latest"
docker push "$IMAGE:$TAG"
docker push "$IMAGE:latest"
