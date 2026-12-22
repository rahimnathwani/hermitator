#!/bin/sh
# Copies Coral Bricks' pi provider extension, at one commit, into the files
# every sandbox gets (internal/guestfiles). pi loads it for agents on Coral
# Bricks. Its own catalogue refreshes from the gateway at run time, so a
# new commit is only worth taking for changes to the code.
#
#   deploy/vendor-pi-coralbricks.sh <commit>
set -eu

commit=${1:?usage: $0 <commit sha of github.com/Coral-Bricks-AI/pi-coralbricks-provider>}
repo=Coral-Bricks-AI/pi-coralbricks-provider
dest=$(cd "$(dirname "$0")/.." && pwd)/internal/guestfiles/pi-coralbricks-provider
# The files pi loads: index.ts and what it imports, and the licence.
files="index.ts auth.ts guard.ts park.ts settings.ts sync-policy.ts
models.json custom-models.json patch.json deprecated-models.json package.json LICENSE"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL "https://codeload.github.com/$repo/tar.gz/$commit" | tar -xz -C "$tmp" --strip-components=1

rm -rf "$dest"
mkdir -p "$dest"
for f in $files; do
	cp "$tmp/$f" "$dest/$f"
done
printf 'https://github.com/%s/tree/%s\n' "$repo" "$commit" > "$dest/SOURCE"
echo "vendored $repo at $commit ($(sed -n 's/.*"version": "\(.*\)".*/\1/p' "$dest/package.json"))"
