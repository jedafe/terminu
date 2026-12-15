#!/usr/bin/env bash
# Ref: .teos/roadmaps/ROADMAP-V1.md 4.02 — tag-release publication for the
# static binary. Kept out of workflow YAML so the exact command sequence
# can be rehearsed locally with --dry-run before a tag is cut.
set -euo pipefail

usage() {
	echo "usage: $0 <tag> <binary> <binary.sha256> [extra-artifact extra.sha256 ...] [--dry-run]" >&2
	exit 2
}
[[ $# -ge 3 ]] || usage
TAG="$1"
BINARY="$2"
CHECKSUM="$3"
shift 3
EXTRA_FILES=()
DRY_RUN=""
while [[ $# -gt 0 ]]; do
	if [[ "$1" == "--dry-run" ]]; then
		DRY_RUN="--dry-run"
	else
		EXTRA_FILES+=("$1")
	fi
	shift
done
[[ -z "$TAG" ]] && usage
[[ -f "$BINARY" ]] || { echo "missing binary: $BINARY" >&2; exit 1; }
[[ -f "$CHECKSUM" ]] || { echo "missing checksum: $CHECKSUM" >&2; exit 1; }
for f in ${EXTRA_FILES[@]+"${EXTRA_FILES[@]}"}; do
	[[ -f "$f" ]] || { echo "missing artifact: $f" >&2; exit 1; }
done

REPOSITORY="${GITHUB_REPOSITORY:-jedafe/terminu}"
REPOSITORY="${REPOSITORY,,}"
NOTES="OCI image: ghcr.io/${REPOSITORY}:${TAG}"

if [[ "$DRY_RUN" == "--dry-run" ]]; then
	echo "would check: gh release view '$TAG'"
	echo "if absent, would run: gh release create '$TAG' '$BINARY' '$CHECKSUM' ${EXTRA_FILES[@]+"${EXTRA_FILES[@]}"} --title 'Terminu $TAG' --notes '$NOTES'"
	echo "if present, would run: gh release upload '$TAG' '$BINARY' '$CHECKSUM' ${EXTRA_FILES[@]+"${EXTRA_FILES[@]}"} --clobber"
	exit 0
fi

command -v gh >/dev/null || { echo "GitHub CLI (gh) is required" >&2; exit 2; }
[[ -n "${GH_TOKEN:-}" ]] || { echo "GH_TOKEN is required" >&2; exit 2; }

if gh release view "$TAG" >/dev/null 2>&1; then
	gh release upload "$TAG" "$BINARY" "$CHECKSUM" ${EXTRA_FILES[@]+"${EXTRA_FILES[@]}"} --clobber
else
	gh release create "$TAG" "$BINARY" "$CHECKSUM" ${EXTRA_FILES[@]+"${EXTRA_FILES[@]}"} \
		--title "Terminu $TAG" \
		--notes "$NOTES"
fi
