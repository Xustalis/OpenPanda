#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
# Verify the local release contract used by all three installers.
set -eu

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DIST="${OPENPANDA_DIST_DIR:-$ROOT/dist}"
SOURCE_VERSION="$(sed -n 's/^var Version = "\(.*\)"/\1/p' "$ROOT/internal/version/version.go")"
VERSION="${1:-${VERSION:-$SOURCE_VERSION}}"
VERSION="${VERSION#v}"
[ -n "$VERSION" ] || { echo "cannot determine source version" >&2; exit 1; }

set -- \
  "panda-$VERSION-darwin-amd64.tar.gz" \
  "panda-$VERSION-darwin-arm64.tar.gz" \
  "panda-$VERSION-linux-amd64.tar.gz" \
  "panda-$VERSION-linux-arm64.tar.gz" \
  "panda-$VERSION-windows-amd64.zip" \
  "panda-$VERSION-windows-arm64.zip" \
  "panda-$VERSION-lite-linux-amd64.tar.gz" \
  "panda-$VERSION-lite-linux-arm64.tar.gz" \
  "panda-$VERSION-lite-linux-armv7.tar.gz"

[ -f "$DIST/checksums.txt" ] || { echo "missing dist/checksums.txt" >&2; exit 1; }
for archive in "$@"; do
    [ -f "$DIST/$archive" ] || { echo "missing release asset: $archive" >&2; exit 1; }
    awk -v f="$archive" '$2==f { found=1 } END { exit(found ? 0 : 1) }' "$DIST/checksums.txt" \
      || { echo "missing checksum entry: $archive" >&2; exit 1; }
done
# Desktop installers are attached only when built by the release workflow;
# when present in dist/, they must also be covered by checksums.txt.
for installer in "$DIST"/panda-*.dmg "$DIST"/panda-*-setup.exe; do
    [ -f "$installer" ] || continue
    name="$(basename "$installer")"
    awk -v f="$name" '$2==f { found=1 } END { exit(found ? 0 : 1) }' "$DIST/checksums.txt" \
      || { echo "missing checksum entry: $name" >&2; exit 1; }
done
(cd "$DIST" && {
    if command -v sha256sum >/dev/null 2>&1; then sha256sum -c checksums.txt;
    else
        while read -r want name; do
            [ -n "$name" ] || continue
            got="$(shasum -a 256 "$name" | awk '{print $1}')"
            [ "$got" = "$want" ] || { echo "checksum mismatch: $name" >&2; exit 1; }
        done < checksums.txt
    fi
})
# The signature is mandatory whenever a release key is in play — a release
# that pinned the pubkey but ships no checksums.txt.sig would be refused by
# every node it reaches — and whenever the caller demands it (the release
# workflow sets OPENPANDA_REQUIRE_RELEASE_KEY so a missing secret cannot
# quietly ship an unsigned channel). A sig that is present is always
# verified; without key material in the environment there is nothing to
# verify it against, which is itself a failure.
if [ -n "${OPENPANDA_RELEASE_KEY:-}" ] || [ -n "${OPENPANDA_RELEASE_PUBKEY:-}" ] || [ -n "${OPENPANDA_REQUIRE_RELEASE_KEY:-}" ]; then
    [ -f "$DIST/checksums.txt.sig" ] || { echo "missing dist/checksums.txt.sig" >&2; exit 1; }
fi
if [ -f "$DIST/checksums.txt.sig" ]; then
    if [ -z "${OPENPANDA_RELEASE_KEY:-}" ] && [ -z "${OPENPANDA_RELEASE_PUBKEY:-}" ]; then
        echo "checksums.txt.sig is present but no OPENPANDA_RELEASE_KEY/_PUBKEY is available to verify it" >&2
        exit 1
    fi
    (cd "$ROOT" && go run ./scripts/sign-release -verify "$DIST/checksums.txt" "$DIST/checksums.txt.sig")
fi
echo "release contract verified for v$VERSION"
