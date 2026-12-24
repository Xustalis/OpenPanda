#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
# Package the native panda binary as a macOS .app bundle and a .dmg.
#
# The bundle is a thin shell around the same binary: Contents/MacOS/panda is
# bin/panda, the adapters, drivers and voice scripts ride in Contents/Resources
# (with links at Contents/ where the runtime looks for them), and Info.plist
# marks the app as a tray agent (LSUIElement) so it shows no Dock icon.
# Open it with `open -a OpenPanda --args tray` to start the tray.
#
# Usage: scripts/build-macos-app.sh [version]   (default: $VERSION or source version)
# Env:
#   OPENPANDA_APP_BINARY        binary to bundle (default: bin/panda; run `make build` first)
#   OPENPANDA_CODESIGN_IDENTITY Developer ID Application name or SHA-1. Without
#                               it the bundle is ad-hoc signed and is printed
#                               as not distributable; no credential is ever
#                               read from the repository.
#
# Notarization is a separate step: `make notarize-macos`.

set -eu

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

[ "$(uname -s)" = "Darwin" ] || { echo "build-macos-app: macOS only" >&2; exit 1; }

SOURCE_VERSION="$(sed -n 's/^var Version = "\(.*\)"/\1/p' internal/version/version.go)"
VERSION="${1:-${VERSION:-$SOURCE_VERSION}}"
VERSION="${VERSION#v}"
[ -n "$VERSION" ] || { echo "cannot determine source version" >&2; exit 1; }

BIN="${OPENPANDA_APP_BINARY:-bin/panda}"
[ -x "$BIN" ] || { echo "missing $BIN — run \`make build\` first" >&2; exit 1; }

case "$(uname -m)" in
  arm64) ARCH=arm64 ;;
  x86_64) ARCH=amd64 ;;
  *) echo "unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac

APP="dist/OpenPanda.app"
DMG="dist/panda-${VERSION}-darwin-${ARCH}.dmg"

rm -rf "$APP"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
cp "$BIN" "$APP/Contents/MacOS/panda"
chmod 755 "$APP/Contents/MacOS/panda"

for dir in adapters drivers extensions; do
  [ -d "$dir" ] || continue
  cp -R "$dir" "$APP/Contents/Resources/$dir"
  find "$APP/Contents/Resources/$dir" -type d -name '__pycache__' -exec rm -rf {} +
  find "$APP/Contents/Resources/$dir" -type f \( -name '*.pyc' -o -name '*.pyo' \) -delete
  # The runtime looks for these next to the binary and one level above it.
  ln -s "Resources/$dir" "$APP/Contents/$dir"
done

for legal in LICENSE NOTICE THIRD_PARTY_NOTICES.md COMMERCIAL.md LICENSING.md; do
  cp "$legal" "$APP/Contents/Resources/$legal"
done

sed "s/__VERSION__/$VERSION/g" desktop/macos/Info.plist > "$APP/Contents/Info.plist"

if [ -n "${OPENPANDA_CODESIGN_IDENTITY:-}" ]; then
  codesign --force --options runtime --timestamp --sign "$OPENPANDA_CODESIGN_IDENTITY" "$APP/Contents/MacOS/panda"
  codesign --force --options runtime --timestamp --sign "$OPENPANDA_CODESIGN_IDENTITY" "$APP"
  echo "signed with identity: $OPENPANDA_CODESIGN_IDENTITY"
else
  echo "未配置签名身份（OPENPANDA_CODESIGN_IDENTITY），产物不能分发；已做 ad-hoc 签名，仅本机可用" >&2
  codesign --force --sign - "$APP" >/dev/null 2>&1 || echo "ad-hoc signing failed; the bundle is unsigned" >&2
fi

rm -f "$DMG"
STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT
cp -R "$APP" "$STAGE/OpenPanda.app"
ln -s /Applications "$STAGE/Applications"
hdiutil create -volname "OpenPanda ${VERSION}" -srcfolder "$STAGE" -ov -format UDZO "$DMG" >/dev/null

echo "built $APP"
echo "built $DMG"
