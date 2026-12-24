#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
# Check a built OpenPanda.app bundle: the things a user, macOS and Gatekeeper
# each depend on.
#
# Usage: scripts/check-macos-app.sh <path/to/OpenPanda.app> [--allow-unsigned]
#
# Asserts:
#   - Contents/Info.plist exists and names CFBundleIdentifier com.openpanda.node,
#     CFBundleExecutable panda and LSUIElement true (the tray shows no Dock icon)
#   - Contents/MacOS/panda exists and is executable
#   - codesign can read a signature; with --allow-unsigned a missing or ad-hoc
#     signature is reported and the check still passes
#
# Exit status is non-zero on the first failed assertion.

set -eu

APP="${1:-}"
[ -n "$APP" ] || { echo "usage: $0 <app> [--allow-unsigned]" >&2; exit 2; }
shift
ALLOW_UNSIGNED=0
for arg in "$@"; do
  case "$arg" in
    --allow-unsigned) ALLOW_UNSIGNED=1 ;;
    *) echo "unknown option: $arg" >&2; exit 2 ;;
  esac
done

fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "ok: $*"; }

PLIST="$APP/Contents/Info.plist"
BIN="$APP/Contents/MacOS/panda"

[ -d "$APP" ] || fail "$APP is not a directory"
[ -f "$PLIST" ] || fail "$PLIST is missing"
[ -f "$BIN" ] || fail "$BIN is missing"
[ -x "$BIN" ] || fail "$BIN is not executable"
pass "Contents/MacOS/panda is executable"

plist_value() {
  if [ -x /usr/libexec/PlistBuddy ]; then
    /usr/libexec/PlistBuddy -c "Print :$1" "$PLIST" 2>/dev/null
  else
    # Fallback for a machine without PlistBuddy: the value that follows the key.
    sed -n "/<key>$1<\/key>/{n;s/.*<[^>]*>\(.*\)<\/[^>]*>.*/\1/p;}" "$PLIST"
  fi
}

id="$(plist_value CFBundleIdentifier || true)"
[ "$id" = "com.openpanda.node" ] || fail "CFBundleIdentifier = '${id}', want com.openpanda.node"
pass "CFBundleIdentifier = com.openpanda.node"

exe="$(plist_value CFBundleExecutable || true)"
[ "$exe" = "panda" ] || fail "CFBundleExecutable = '${exe}', want panda"
pass "CFBundleExecutable = panda"

ui="$(plist_value LSUIElement || true)"
[ "$ui" = "true" ] || fail "LSUIElement = '${ui}', want true"
pass "LSUIElement = true"

version="$(plist_value CFBundleShortVersionString || true)"
case "$version" in
  ""|__VERSION__*) fail "CFBundleShortVersionString = '${version}', want a substituted version" ;;
  *) pass "CFBundleShortVersionString = $version" ;;
esac

if ! command -v codesign >/dev/null 2>&1; then
  if [ "$ALLOW_UNSIGNED" -eq 1 ]; then
    echo "skip: codesign is not available; signature not checked (--allow-unsigned)"
    exit 0
  fi
  fail "codesign is not available"
fi

if info="$(codesign -dv "$APP" 2>&1)"; then
  if printf '%s\n' "$info" | grep -q 'Signature=adhoc'; then
    echo "note: the bundle is ad-hoc signed; it runs on this machine and cannot be distributed"
    [ "$ALLOW_UNSIGNED" -eq 1 ] || fail "ad-hoc signature (pass --allow-unsigned to accept it)"
  else
    pass "codesign reads a signature"
  fi
else
  [ "$ALLOW_UNSIGNED" -eq 1 ] || fail "codesign cannot read a signature: $info"
  echo "skip: unsigned bundle (--allow-unsigned)"
fi

echo "all checks passed: $APP"
