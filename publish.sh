#!/bin/sh
# Tests the bots, then builds their image for both platforms and pushes it.
# Run it on a clean checkout of main, after "docker login" to the registry.
#
#	./publish.sh [image]
set -eu
cd "$(dirname "$0")"
die() { echo "$*" >&2; exit 1; }

image=${1:-ghcr.io/ack-bar/bots}
[ -z "$(git status --porcelain)" ] || die "Commit or remove your changes first, so that the image holds what's committed."
git fetch -q origin main
sha=$(git rev-parse HEAD)
[ "$sha" = "$(git rev-parse origin/main)" ] || die "This isn't the latest main. Run: git checkout main && git pull"
go test ./...
# Docker's default builder can't always make both platforms, so this has its own.
# One builder for all projects on the machine, so one capped cache.
docker buildx inspect multiarch >/dev/null 2>&1 || docker buildx create --name multiarch >/dev/null
docker buildx build --builder multiarch --platform linux/amd64,linux/arm64 --push \
	-t "$image:latest" -t "$image:$sha" \
	--label org.opencontainers.image.source=https://github.com/ack-bar/bots .
echo "Pushed $image at $sha"
