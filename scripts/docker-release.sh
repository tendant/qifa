#!/usr/bin/env bash
# Push a published qifa release to Docker Hub as wang/qifa, from this
# machine (logged in to Docker Hub as wang). Manual on purpose: tag
# releases don't push images.
#
#   scripts/docker-release.sh v0.10.1          # build and push
#   scripts/docker-release.sh v0.10.1 --dry-run # build both platforms only
#
# The image holds the release's own binaries, downloaded and checked against
# its SHA256SUMS (not a rebuild), for linux/amd64 and linux/arm64. Tags:
# the version, its minor (v0.10) and latest; a prerelease (v0.11.0-rc1)
# gets only its own tag. The same as .github/workflows/docker.yml.
set -euo pipefail

tag=${1:-}
dry=${2:-}
case "$tag" in
  v[0-9]*.[0-9]*.[0-9]*) ;;
  -h|--help|"") sed -n '2,12p' "$0" | sed 's/^# \{0,1\}//'; [ -n "$tag" ]; exit ;;
  *) echo "usage: scripts/docker-release.sh vX.Y.Z [--dry-run]" >&2; exit 2 ;;
esac
case "$dry" in ""|--dry-run) ;; *) echo "unknown option $dry" >&2; exit 2 ;; esac

repo="$(cd "$(dirname "$0")/.." && pwd)"
ctx=$(mktemp -d)
trap 'rm -rf "$ctx"' EXIT

# A clean context: the Dockerfile and the release's binaries, nothing else.
mkdir "$ctx/dist"
gh release download "$tag" -R tendant/qifa -D "$ctx/dist" -p 'qifa-linux-*' -p SHA256SUMS
(cd "$ctx/dist" && grep ' qifa-linux-' SHA256SUMS | { command -v sha256sum >/dev/null && sha256sum -c - || shasum -a 256 -c -; })
cp "$repo/Dockerfile" "$repo/.dockerignore" "$ctx/"

tags=(-t "wang/qifa:$tag")
case "$tag" in
  *-*) ;;
  *) minor=${tag%.*}; tags+=(-t "wang/qifa:$minor" -t wang/qifa:latest) ;;
esac
push=--push
[ "$dry" = --dry-run ] && push=
echo "== wang/qifa: ${tags[*]//-t /}${push:+ (pushing)}"
docker buildx build --platform linux/amd64,linux/arm64 \
  --label org.opencontainers.image.source=https://github.com/tendant/qifa \
  --label org.opencontainers.image.version="$tag" \
  --label org.opencontainers.image.revision="$(git -C "$repo" rev-list -n1 "$tag")" \
  "${tags[@]}" $push "$ctx"
[ -z "$push" ] && { echo "dry run: built, nothing pushed"; exit 0; }
for p in linux/amd64 linux/arm64; do
  printf '%s: ' "$p"; docker run --rm --pull always -q --platform "$p" "wang/qifa:$tag" version
done
