#!/usr/bin/env bash
# Mirror of CI: clone pinned upstream, apply racefix.patch, docker build.
set -euo pipefail
TAG="${GO2RTC_BASE:-v1.10.0}"
IMAGE="${IMAGE:-ghcr.io/zavaruev/go2rtc:${TAG#v}-patched.1}"
HERE="$(cd "$(dirname "$0")" && pwd)"
WORK="$(mktemp -d)"; trap 'rm -rf "$WORK"' EXIT
git clone --depth 1 --branch "$TAG" https://github.com/AlexxIT/go2rtc "$WORK/tree"
git -C "$WORK/tree" apply "$HERE/racefix.patch"
REV="$(git -C "$WORK/tree" rev-parse HEAD)"
DOCKER_BUILDKIT=1 docker buildx build --load -f "$HERE/Dockerfile" -t "$IMAGE" --build-arg G2R_REVISION="$REV" "$WORK/tree"
echo "built $IMAGE"
