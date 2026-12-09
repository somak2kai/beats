#!/bin/sh
# Tags and pushes the next beats release, e.g. v1.0.4 -> v1.0.5.
# Pushing the tag triggers .github/workflows/release.yml.
#
# usage: scripts/release.sh [patch|minor|major]   (default: patch)
set -eu

part=${1:-patch}

git fetch --tags --quiet origin
last=$(git tag --list 'v*' --sort=-v:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | head -n 1)
[ -n "$last" ] || { echo "no vX.Y.Z tag found" >&2; exit 1; }

ver=${last#v}
major=${ver%%.*}
rest=${ver#*.}
minor=${rest%%.*}
patch=${rest#*.}
case $part in
patch) patch=$((patch + 1)) ;;
minor) minor=$((minor + 1)); patch=0 ;;
major) major=$((major + 1)); minor=0; patch=0 ;;
*) echo "usage: $0 [patch|minor|major]" >&2; exit 1 ;;
esac
next="v$major.$minor.$patch"

branch=$(git rev-parse --abbrev-ref HEAD)
[ "$branch" = main ] || { echo "not on main (on $branch)" >&2; exit 1; }
if ! git diff --quiet || ! git diff --cached --quiet; then
	echo "uncommitted changes; commit or stash them first" >&2
	exit 1
fi

printf 'Release %s -> %s at %s? [y/N] ' "$last" "$next" "$(git rev-parse --short HEAD)"
read -r answer
[ "$answer" = y ] || { echo "aborted"; exit 1; }

git tag -a "$next" -m "beats $next"
git push origin main "$next"
