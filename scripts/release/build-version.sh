#!/usr/bin/env bash
# Ref: .teos/sections/12-deployment-operations.md — one version contract for
# binary, container, and reference-deployment builds.
set -euo pipefail

valid_version() {
	[[ "$1" =~ ^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$ ]]
}

if [[ -n "${TERMINU_VERSION:-}" ]]; then
	VERSION="$TERMINU_VERSION"
else
	ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
	VERSION="dev"
	if git -C "$ROOT" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
		dirty="$(git -C "$ROOT" status --porcelain 2>/dev/null)"
		if exact="$(git -C "$ROOT" describe --tags --exact-match --match 'v*' 2>/dev/null)"; then
			VERSION="$exact"
			if [[ -n "$dirty" ]]; then
				VERSION="$VERSION-dirty"
			fi
		elif described="$(git -C "$ROOT" describe --tags --always --dirty --match 'v*' 2>/dev/null)"; then
			case "$described" in
				v*) VERSION="$described" ;;
				*) VERSION="dev+$described" ;;
			esac
		elif commit="$(git -C "$ROOT" rev-parse --short=12 HEAD 2>/dev/null)"; then
			VERSION="dev+$commit"
			if [[ -n "$dirty" ]]; then
				VERSION="$VERSION-dirty"
			fi
		fi
	fi
fi

if ! valid_version "$VERSION"; then
	echo "invalid build version '$VERSION' (use letters, digits, dot, underscore, hyphen, plus; max 128 chars)" >&2
	exit 2
fi
printf '%s\n' "$VERSION"
