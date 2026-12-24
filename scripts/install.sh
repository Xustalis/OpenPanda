#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
# OpenPanda one-click installer (macOS + Linux).
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.sh | sh
#   sh install.sh --version 0.2.0             # pin a release (default: newest stable)
#   sh install.sh --prefix /opt/openpanda    # custom install dir
#   sh install.sh --lite                     # lite build (no web console/TUI; Pi & CLI nodes)
#   sh install.sh --yes                      # also register auto-start (no prompt)
#   sh install.sh --no-service               # never touch auto-start
#   sh install.sh --force                    # install even if the release is older-schema than the local DB
#
# Env:
#   GITHUB_TOKEN      optional; sent as `Authorization: Bearer` on GitHub API /
#                     release-download requests (avoids the 60 req/h anonymous limit)
#   OPENPANDA_VERSION      default version when --version is not given
#   OPENPANDA_PREFIX       default install dir when --prefix is not given
#   OPENPANDA_REPO_URL     override the source repository
#   OPENPANDA_RELEASE_API  override the "latest release" API endpoint
#   OPENPANDA_RELEASE_BASE override the release download base URL
#   OPENPANDA_FORCE        "1" behaves like --force
#   OPENPANDA_REQUIRE_SIG  "1" makes an unverifiable release signature fatal
#   OPENPANDA_SKIP_SIG     "1" skips the signature check entirely
#
# Installs the `panda` binary and its agent adapters (adapters/*.py) into
#   $OPENPANDA_PREFIX  (default: ${XDG_DATA_HOME:-~/.local/share}/openpanda)
# and symlinks the binary onto PATH at ~/.local/bin/panda. When run in a
# terminal it interactively asks whether to register an auto-start service
# (macOS LaunchAgent / Linux systemd --user) that runs `panda daemon` at login.
#
# See docs/install.md for the full guide and the Windows equivalent.

set -eu

# ── Render helpers ──────────────────────────────────────────────────────────
if [ -t 1 ]; then
    C_DIM="\033[2m"; C_GREEN="\033[32m"; C_YELLOW="\033[33m"; C_RED="\033[31m"; C_RESET="\033[0m"
else
    C_DIM=""; C_GREEN=""; C_YELLOW=""; C_RED=""; C_RESET=""
fi

info()  { printf '%b' "${C_DIM}[openpanda]${C_RESET} $1\n"; }
ok()    { printf '%b' "${C_GREEN}✓${C_RESET} $1\n"; }
warn()  { printf '%b' "${C_YELLOW}⚠${C_RESET} $1\n"; }
die()   { printf '%b' "${C_RED}✗${C_RESET} $1\n" >&2; exit 1; }

# ── Language ────────────────────────────────────────────────────────────────
# The installer is the first contact for users of every README locale, so its
# messages are bilingual: English is the fallback, a zh locale (LANG/LC_*)
# selects the Chinese text. Call sites pass both: T "中文" "English".
LANG_IS_ZH=0
case "${LC_ALL:-${LC_MESSAGES:-${LANG:-}}}" in
    zh*|ZH*) LANG_IS_ZH=1 ;;
esac
T() { if [ "$LANG_IS_ZH" = 1 ]; then printf '%s' "$1"; else printf '%s' "$2"; fi; }

usage() {
    sed -n 's/^# \{0,1\}//p' "$0" | sed -n '/^Usage:/,/^$/p' | sed 's/^/  /'
    exit 0
}

# ── Args ────────────────────────────────────────────────────────────────────
VERSION="${OPENPANDA_VERSION:-latest}"
PREFIX="${OPENPANDA_PREFIX:-}"
SERVICE_MODE="ask"
LITE=""
FORCE="${OPENPANDA_FORCE:-0}"

# Fail here, not three functions later: without a downloader the version
# lookup below simply returns nothing and the user sees "cannot resolve the
# latest version (network problem?)", which sends them debugging the wrong
# thing.
if ! command -v curl >/dev/null 2>&1 && ! command -v wget >/dev/null 2>&1; then
    die "$(T "需要 curl 或 wget 才能下载安装包" "curl or wget is required to download the package")"
fi
if ! command -v tar >/dev/null 2>&1; then
    die "$(T "需要 tar 才能解包" "tar is required to unpack the archive")"
fi

while [ $# -gt 0 ]; do
    case "$1" in
        --version|-v) [ $# -gt 1 ] || die "$(T "--version 需要一个值" "--version needs a value")"; VERSION="$2"; shift 2 ;;
        --prefix|-p)  [ $# -gt 1 ] || die "$(T "--prefix 需要一个值" "--prefix needs a value")"; PREFIX="$2"; shift 2 ;;
        --lite)       LITE=1; shift ;;
        --yes|-y)     SERVICE_MODE="yes"; shift ;;
        --no-service) SERVICE_MODE="no"; shift  ;;
        --force|-f)   FORCE=1; shift ;;
        --help|-h)    usage ;;
        *) die "$(T "未知参数: $1（用 --help 查看）" "unknown argument: $1 (see --help)")" ;;
    esac
done

# ── Download helpers (curl preferred, wget fallback) ─────────────────────────
# GITHUB_TOKEN (optional) authenticates GitHub requests: the releases API and
# release-asset downloads. curl drops the Authorization header when a redirect
# crosses hosts (github.com → objects.githubusercontent.com), so the token
# never reaches the presigned asset URL; wget forwards headers blindly, so
# with wget the header is attached to API calls only.
AUTH_HEADER=""
if [ -n "${GITHUB_TOKEN:-}" ]; then
    AUTH_HEADER="Authorization: Bearer ${GITHUB_TOKEN}"
fi

curl_asset() {
    if [ -n "$AUTH_HEADER" ]; then
        set -- -H "$AUTH_HEADER" "$@"
    fi
    curl -fL --retry 3 --progress-bar "$@"
}

download() { # <url> <dest> — retried, resumable asset download
    if command -v curl >/dev/null 2>&1; then
        curl_asset -C - -o "$2" "$1" && return 0
        case $? in
            16|18|56|92) # Broken stream: resume the partial file over HTTP/1.1.
                curl_asset --http1.1 -C - -o "$2" "$1" && return 0
                case $? in 33) ;; *) return 1 ;; esac ;;
            33) ;; # Server does not support Range.
            *) return 1 ;;
        esac
        curl_asset --http1.1 -o "$2" "$1"
    elif command -v wget >/dev/null 2>&1; then
        wget -c -q -O "$2" "$1"
    else
        die "$(T "需要 curl 或 wget 才能下载安装包" "curl or wget is required to download the package")"
    fi
}

fetch_stdout() { # <url> → stdout — API metadata (where the 60 req/h limit bites)
    if command -v curl >/dev/null 2>&1; then
        if [ -n "$AUTH_HEADER" ]; then
            curl -fsSL -H "$AUTH_HEADER" "$1"
        else
            curl -fsSL "$1"
        fi
    elif command -v wget >/dev/null 2>&1; then
        if [ -n "$AUTH_HEADER" ]; then
            wget -q --header="$AUTH_HEADER" -O - "$1"
        else
            wget -q -O - "$1"
        fi
    fi
}

fetch_stdout_headers() { # <url> → first-response headers (the 302 itself) on
    # stdout, so the caller can read the Location header; used as the
    # rate-limit-free "latest tag" lookup.
    if command -v curl >/dev/null 2>&1; then
        curl -fsSI --connect-timeout 15 "$1"
    elif command -v wget >/dev/null 2>&1; then
        wget -q -S --spider --max-redirect=0 "$1" 2>&1
    fi
}

# ── SHA-256 across macOS (shasum) and Linux (sha256sum) ─────────────────────
sha256() { # <file> → lowercase hex
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" | awk '{print $1}'
    elif command -v openssl >/dev/null 2>&1; then
        openssl dgst -sha256 "$1" | awk '{print $NF}'
    else
        die "$(T "未找到 SHA-256 校验工具（sha256sum / shasum / openssl）" "no SHA-256 tool found (sha256sum / shasum / openssl)")"
    fi
}

# ── Platform / arch detection ───────────────────────────────────────────────
OS="$(uname -s)"
ARCH="$(uname -m)"
case "$OS" in
    Darwin) OS=darwin ;;
    Linux)  OS=linux ;;
    *) die "$(T "不支持的系统: $OS（仅支持 macOS 与 Linux；Windows 请用 scripts/install.ps1）" "unsupported OS: $OS (macOS and Linux only; on Windows use scripts/install.ps1)")" ;;
esac
case "$ARCH" in
    x86_64|amd64) ARCH=amd64 ;;
    aarch64|arm64) ARCH=arm64 ;;
    armv7l|armv6l|armhf)
        # 32-bit ARM is served by the lite build only (Pi OS on older Pi).
        [ -n "$LITE" ] || die "$(T "检测到 32 位 ARM：请加 --lite（lite 构建提供 linux-armv7 目标）" "32-bit ARM detected: pass --lite (the lite build ships the linux-armv7 target)")"
        ARCH=armv7 ;;
    *) die "$(T "不支持的架构: $ARCH（仅提供 amd64、arm64，32 位 ARM 请用 --lite）" "unsupported architecture: $ARCH (amd64 and arm64 only; 32-bit ARM needs --lite)")" ;;
esac

if [ -n "$LITE" ] && [ "$OS" != "linux" ]; then
    die "$(T "lite 构建目前只发布 Linux 目标（amd64/arm64/armv7）" "the lite build currently ships Linux targets only (amd64/arm64/armv7)")"
fi

REPO="${OPENPANDA_REPO_URL:-https://github.com/Xustalis/OpenPanda}"
# The API endpoint has to follow OPENPANDA_REPO_URL: overriding the repository
# to a fork or a mirror while the version lookup still queried upstream would
# resolve a tag that the download base does not serve.
REPO_SLUG="${REPO#https://github.com/}"
REPO_SLUG="${REPO_SLUG%/}"
API="${OPENPANDA_RELEASE_API:-https://api.github.com/repos/${REPO_SLUG}/releases/latest}"

# ── Resolve version ─────────────────────────────────────────────────────────
if [ "$VERSION" = "latest" ]; then
    info "$(T "查询最新发行版…" "resolving the latest release…")"
    tag="$(fetch_stdout "$API" \
        | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -n1)"
    if [ -z "$tag" ]; then
        # api.github.com rate-limits (60 req/h/IP); the releases/latest 302
        # redirect resolves the tag under a different limit.
        tag="$(fetch_stdout_headers "$REPO/releases/latest" \
            | sed -n 's/^[Ll]ocation:.*\/tag\/\([^\/[:space:]]*\).*/\1/p' | head -n1)"
        [ -n "$tag" ] && info "$(T "（API 限流，已通过重定向解析）" "(API rate-limited; resolved via redirect)")"
    fi
    [ -n "$tag" ] || die "$(T "无法解析最新版本号（网络/API 问题？也可用 --version 直接指定）" "cannot resolve the latest version (network/API problem? you can also pin one with --version)")"
    VERSION="${tag#v}"
    info "$(T "最新版本: v$VERSION" "latest version: v$VERSION")"
else
    VERSION="${VERSION#v}"
fi

if [ -n "$LITE" ]; then
    ARCHIVE="panda-$VERSION-lite-$OS-$ARCH.tar.gz"
else
    ARCHIVE="panda-$VERSION-$OS-$ARCH.tar.gz"
fi
BASE="${OPENPANDA_RELEASE_BASE:-$REPO/releases/download/v$VERSION}"

# ── Install prefix (aligns with Go os.UserConfigDir / XDG) ───────────────────
if [ -z "$PREFIX" ]; then
    PREFIX="${XDG_DATA_HOME:-$HOME/.local/share}/openpanda"
fi
BINDIR="$PREFIX/bin"

info "$(T "安装 $ARCHIVE 到 $PREFIX …" "installing $ARCHIVE into $PREFIX …")"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

download "$BASE/$ARCHIVE" "$WORK/$ARCHIVE" || die "$(T "下载失败: $BASE/$ARCHIVE" "download failed: $BASE/$ARCHIVE")"
download "$BASE/checksums.txt" "$WORK/checksums.txt" 2>/dev/null \
    || die "$(T "下载 checksums.txt 失败，拒绝在无法校验的情况下安装" "checksums.txt download failed — refusing to install unverified")"
# The detached signature is optional at the transport level (older releases
# shipped none); whether it is *required* is decided below.
download "$BASE/checksums.txt.sig" "$WORK/checksums.txt.sig" 2>/dev/null || true

if [ -f "$WORK/checksums.txt" ]; then
    want="$(awk -v f="$ARCHIVE" '$2==f {print $1; exit}' "$WORK/checksums.txt")"
    [ -n "$want" ] || die "$(T "checksums.txt 缺少 $ARCHIVE 条目" "checksums.txt has no entry for $ARCHIVE")"
    got="$(sha256 "$WORK/$ARCHIVE")"
    if [ "$got" != "$want" ]; then
        die "$(T "SHA-256 校验失败（期望 $want，得到 $got）" "SHA-256 mismatch (expected $want, got $got)")"
    fi
    ok "$(T "SHA-256 校验通过" "SHA-256 verified")"
fi

# ── Release signature ──────────────────────────────────────────────────────
# checksums.txt.sig is the artifact the self-updater actually trusts: without a
# valid Ed25519 signature `panda update apply` refuses to swap a binary. The
# installer checks the same signature whenever the local OpenSSL can do
# Ed25519 (`pkeyutl -rawin`), which turns a substituted checksums.txt into a
# hard failure instead of a lucky guess. Stock macOS ships LibreSSL 3.3, whose
# pkeyutl cannot even load an Ed25519 key — there the check degrades to a
# warning, and OPENPANDA_REQUIRE_SIG=1 turns that degradation into a failure
# for hosts that need the guarantee. OPENPANDA_SKIP_SIG=1 opts out entirely.
#
# The key below must stay identical to internal/version.ReleasePubKey
# (hex a84a556b…128560). scripts/package.sh bakes that value into release
# binaries; rotating it means updating this constant too, otherwise every
# install starts reporting a signature that does not verify.
RELEASE_PUBKEY_PEM='-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEAqEpVa9Re53Q0N9e5sMT24N80xJb2ObWgRdXeSE8ShWA=
-----END PUBLIC KEY-----'

verify_release_sig() { # <sums> <sig> → 0 verified, 1 bad signature, 2 no verifier
    command -v openssl >/dev/null 2>&1 || return 2
    # sign-release emits a single base64 line; a leading comment line (the
    # minisign-style shape) is tolerated — the last field is the signature.
    sig_text="$(awk 'NF { f = $NF } END { print f }' "$2" 2>/dev/null)"
    [ -n "$sig_text" ] || return 1
    printf '%s' "$sig_text" | openssl base64 -d -A -out "$WORK/sig.bin" 2>/dev/null || return 1
    [ "$(wc -c < "$WORK/sig.bin" | tr -d ' ')" = "64" ] || return 1
    printf '%s\n' "$RELEASE_PUBKEY_PEM" > "$WORK/release.pem"
    if openssl pkeyutl -verify -pubin -inkey "$WORK/release.pem" -rawin \
            -in "$1" -sigfile "$WORK/sig.bin" >/dev/null 2>"$WORK/sig.err"; then
        return 0
    fi
    # Tell "this OpenSSL has no Ed25519" apart from "the signature is wrong":
    # LibreSSL reports an unsupported algorithm, pre-1.1.1 OpenSSL an unknown
    # flag. Anything else is a real mismatch.
    if grep -qiE 'unsupported|unknown option|illegal option|usage:|unable to load' "$WORK/sig.err" 2>/dev/null; then
        return 2
    fi
    return 1
}

if [ -n "${OPENPANDA_SKIP_SIG:-}" ]; then
    warn "$(T "已按 OPENPANDA_SKIP_SIG 跳过发布签名校验" "release signature check skipped (OPENPANDA_SKIP_SIG)")"
elif [ ! -s "$WORK/checksums.txt.sig" ]; then
    # -s, not -f: a failed wget leaves a zero-byte file behind, and treating
    # that as "a signature that does not verify" would abort an install that
    # merely lacks the signature.
    if [ -n "${OPENPANDA_REQUIRE_SIG:-}" ]; then
        die "$(T "该发布没有 checksums.txt.sig，且已要求强制验签" "the release ships no checksums.txt.sig and OPENPANDA_REQUIRE_SIG is set")"
    fi
    warn "$(T "该发布未附带 checksums.txt.sig（仅做了 SHA-256 校验）" "the release ships no checksums.txt.sig (SHA-256 only)")"
else
    rc=0
    verify_release_sig "$WORK/checksums.txt" "$WORK/checksums.txt.sig" || rc=$?
    case "$rc" in
        0) ok "$(T "发布签名校验通过" "release signature verified")" ;;
        1) die "$(T "发布签名校验失败：checksums.txt 已被篡改" "release signature does not verify — checksums.txt has been tampered with")" ;;
        *)
            if [ -n "${OPENPANDA_REQUIRE_SIG:-}" ]; then
                die "$(T "本机 openssl 不支持 Ed25519，无法验签（OPENPANDA_REQUIRE_SIG 已设置）" "this host's openssl cannot verify Ed25519 and OPENPANDA_REQUIRE_SIG is set")"
            fi
            warn "$(T "本机 openssl 不支持 Ed25519（macOS 自带 LibreSSL 即如此）：跳过签名校验，SHA-256 已通过" "this host's openssl cannot verify Ed25519 (stock macOS LibreSSL) — signature not checked; SHA-256 passed")"
            ;;
    esac
fi

# Unpack into the work dir first so the new binary can be probed before the
# prefix is touched. The archive is a single top-level `openpanda/` directory
# holding bin/panda + adapters/*.py + extensions/voice/*.py + example configs.
mkdir -p "$WORK/pkg"
tar -xzf "$WORK/$ARCHIVE" -C "$WORK/pkg" --strip-components=1
NEWBIN="$WORK/pkg/bin/panda"
[ -x "$NEWBIN" ] || die "$(T "安装包缺少可执行的 bin/panda" "the archive lacks an executable bin/panda")"

# ── Schema-compatibility guard ──────────────────────────────────────────────
# A binary whose migration ceiling is below the database's user_version dies
# at startup ("schema version N is newer than this binary's highest
# migration") — installing it would strand the data directory. Newer binaries
# self-report via `panda version --json` (schema = ceiling, db_schema = the
# configured DB's user_version); a release too old to report cannot prove it
# can open an existing database and is refused. --force / OPENPANDA_FORCE=1
# overrides for deliberate downgrades.
json_field() { # <file-of->stdin field name → first integer value
    sed -n 's/.*"'"$1"'"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p' | head -1
}
floor=""
if newinfo="$("$NEWBIN" version --json 2>/dev/null)"; then
    floor="$(printf '%s' "$newinfo" | json_field db_schema)"
fi
if [ -z "$floor" ]; then
    for prev in "$BINDIR/panda" "$HOME/.local/bin/panda"; do
        [ -x "$prev" ] || continue
        previnfo="$("$prev" version --json 2>/dev/null)" || continue
        floor="$(printf '%s' "$previnfo" | json_field db_schema)"
        [ -n "$floor" ] || floor="$(printf '%s' "$previnfo" | json_field schema)"
        [ -n "$floor" ] && break
    done
fi
new_schema="$(printf '%s' "${newinfo:-}" | json_field schema)"
floor="${floor:-0}"
case "$floor" in (*[!0-9]*) floor=0 ;; esac
if [ "$FORCE" != "1" ] && [ "$floor" -gt 0 ]; then
    if [ -z "$new_schema" ]; then
        die "$(T "拒绝安装：该 release 过旧，无法上报 schema 上限，而数据目录已在 schema v$floor —— 装完会因版本过旧无法启动。用 --force 强制安装。" "refusing to install: this release is too old to report its schema ceiling while the data directory is already at schema v$floor — it would fail to start. Use --force to install anyway.")"
    elif [ "$new_schema" -lt "$floor" ]; then
        die "$(T "拒绝安装：该 release 最高支持 schema v$new_schema，但数据目录已在 v$floor —— 装完会因版本过旧无法启动。用 --force 强制安装。" "refusing to install: this release supports at most schema v$new_schema but the data directory is already at v$floor — it would fail to start. Use --force to install anyway.")"
    fi
fi

mkdir -p "$PREFIX"
tar -xzf "$WORK/$ARCHIVE" -C "$PREFIX" --strip-components=1
[ -x "$BINDIR/panda" ] || die "$(T "安装包缺少可执行的 $BINDIR/panda" "the archive lacks an executable $BINDIR/panda")"

# ── Symlink onto PATH ───────────────────────────────────────────────────────
LINK_DIR="$HOME/.local/bin"
mkdir -p "$LINK_DIR"
ln -sf "$BINDIR/panda" "$LINK_DIR/panda"
ok "$(T "已链接 $LINK_DIR/panda → $BINDIR/panda" "linked $LINK_DIR/panda → $BINDIR/panda")"

# PATH persistence: write the same marked block `panda install` writes
# (internal/install/path_unix.go) so the symlink survives new shells — and
# `panda uninstall` strips exactly this block again. Mirrors AddToPATH:
# every existing rc file gets the block; ~/.profile is created when none
# exists at all.
PATH_MARKER_BEGIN='# >>> openpanda path >>>'
PATH_MARKER_END='# <<< openpanda path <<<'

persist_path() { # <dir>
    dir="$1"
    block="$(printf '%s\nexport PATH="%s":$PATH\n%s\n' "$PATH_MARKER_BEGIN" "$dir" "$PATH_MARKER_END")"
    zshrc="${ZDOTDIR:-$HOME}/.zshrc"
    wrote=""
    already=0
    for rc in "$zshrc" "$HOME/.bashrc" "$HOME/.bash_profile" "$HOME/.profile"; do
        [ -f "$rc" ] || continue
        if grep -qF "$PATH_MARKER_BEGIN" "$rc" 2>/dev/null; then
            already=1
            continue
        fi
        if printf '\n%s\n' "$block" >> "$rc" 2>/dev/null; then
            wrote="${wrote}${wrote:+ }$rc"
        fi
    done
    if [ -n "$wrote" ]; then
        ok "$(T "已写入 PATH（新开终端生效）: $wrote" "PATH written (takes effect in new terminals): $wrote")"
    elif [ "$already" = 1 ]; then
        ok "$(T "PATH 已注册在 shell 配置中（$PATH_MARKER_BEGIN 标记块）" "PATH already registered in the shell config ($PATH_MARKER_BEGIN block)")"
    elif printf '\n%s\n' "$block" >> "$HOME/.profile" 2>/dev/null; then
        ok "$(T "未发现 shell 配置文件；已创建 $HOME/.profile 并写入 PATH" "no shell config found; created $HOME/.profile with the PATH entry")"
    else
        warn "$(T "无法写入 shell 配置；请手动加入:\n     export PATH=\"$dir:\$PATH\"" "could not write the shell config; add it manually:\n     export PATH=\"$dir:\$PATH\"")"
    fi
}

case ":$PATH:" in
    *":$LINK_DIR:"*) ok "$(T "$LINK_DIR 已在 PATH 中" "$LINK_DIR is already on PATH")" ;;
    *) persist_path "$LINK_DIR" ;;
esac

# ── Self-verify ─────────────────────────────────────────────────────────────
if "$LINK_DIR/panda" version >/dev/null 2>&1; then
    ok "$(T "自检通过: $("$LINK_DIR/panda" version)" "self-check passed: $("$LINK_DIR/panda" version)")"
else
    die "$(T "自检失败：请运行 '$LINK_DIR/panda version' 查看原因" "self-check failed — run '$LINK_DIR/panda version' for the reason")"
fi

# ── Shell completion (best effort, never fatal) ──────────────────────────────
# The binary prints static scripts (`panda completion bash|zsh|fish|powershell`);
# we drop the one matching the login shell into its conventional directory.
install_completion() {
    sh_name="$(basename "${SHELL:-}")"
    case "$sh_name" in
        zsh)
            dir="${ZDOTDIR:-$HOME}/.zsh/completions"
            mkdir -p "$dir" 2>/dev/null || return 0
            if "$LINK_DIR/panda" completion zsh > "$dir/_panda" 2>/dev/null; then
                ok "$(T "zsh 补全 → $dir/_panda" "zsh completion → $dir/_panda")"
                info "$(T "若未生效：在 ~/.zshrc 加 'fpath=($dir \$fpath)' 后重开终端" "if it does not load: add 'fpath=($dir \$fpath)' to ~/.zshrc and reopen the terminal")"
            fi
            ;;
        bash)
            dir="$HOME/.local/share/bash-completion/completions"
            mkdir -p "$dir" 2>/dev/null || return 0
            if "$LINK_DIR/panda" completion bash > "$dir/panda" 2>/dev/null; then
                ok "$(T "bash 补全 → $dir/panda" "bash completion → $dir/panda")"
                info "$(T "若未生效：source ~/.bashrc 里的 bash-completion，或手动 'source $dir/panda'" "if it does not load: source bash-completion from ~/.bashrc, or 'source $dir/panda' manually")"
            fi
            ;;
        fish)
            dir="${XDG_CONFIG_HOME:-$HOME/.config}/fish/completions"
            mkdir -p "$dir" 2>/dev/null || return 0
            if "$LINK_DIR/panda" completion fish > "$dir/panda.fish" 2>/dev/null; then
                ok "$(T "fish 补全 → $dir/panda.fish（新开终端生效）" "fish completion → $dir/panda.fish (takes effect in new terminals)")"
            fi
            ;;
        *)
            info "$(T "未识别的 shell（${SHELL:-?}）：跳过补全安装，可手动 'panda completion bash|zsh|fish|powershell'" "unrecognized shell (${SHELL:-?}) — skipping completion install; run 'panda completion bash|zsh|fish|powershell' manually")"
            ;;
    esac
}
install_completion

# ── Auto-start (LaunchAgent / systemd --user) ───────────────────────────────
# The generated service files pass NO --config/--card flags: the daemon then
# auto-discovers them exactly like an interactive `panda daemon`
# (config.ResolvePath → config.UserConfigPath), so a config written by
# `panda init` is picked up no matter which prefix the binary lives in.
# HAVE_CONFIG mirrors that discovery order to warn accurately:
# OPENPANDA_CONFIG_PATH → per-OS user config dir → /etc/openpanda/config.yaml.
user_config_path() {
    if [ -n "${OPENPANDA_CONFIG_PATH:-}" ]; then
        printf '%s\n' "$OPENPANDA_CONFIG_PATH"
    elif [ "$OS" = darwin ]; then
        printf '%s\n' "$HOME/Library/Application Support/openpanda/config.yaml"
    else
        printf '%s\n' "${XDG_CONFIG_HOME:-$HOME/.config}/openpanda/config.yaml"
    fi
}
HAVE_CONFIG=0
for cfg in "$(user_config_path)" "/etc/openpanda/config.yaml"; do
    if [ -f "$cfg" ]; then
        HAVE_CONFIG=1
        break
    fi
done

# The PATH the auto-start service runs with. launchd gives a job
# /usr/bin:/bin:/usr/sbin:/sbin and systemd --user little more, so every agent
# CLI (claude, codex, opencode, dsh, ...) and every runtime a capability card
# declares (node, python3, ...) resolves as "command not found" inside the
# daemon — which prunes abilities the host really has and drops the router down
# its fallback chain for no reason. A node started from a terminal works, the
# same node started at login does not; this is why.
#
# Deliberately not the installer's own $PATH: that is inherited from whatever
# shell launched the install and can carry tool-specific, version-pinned
# directories (a bundled runtime's 22.x/bin) that go stale on the next upgrade.
# These are the same directories internal/carddetect searches in
# fallbackBinDirs, so "the card admits it" and "the daemon can exec it" stay the
# same question. Keep the two lists in step.
service_path() {
    printf '%s' "$HOME/.local/bin:$HOME/.cargo/bin:$HOME/.grok/bin:/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
}

xml_escape() {
    printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g'
}

systemd_quote() {
    printf '"%s"' "$(printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' -e 's/%/%%/g')"
}

# WorkingDirectory= is not unquoted by systemd and rejects double quotes as a
# non-absolute path; only % specifiers need escaping.
systemd_escape_specifiers() {
    printf '%s' "$1" | sed -e 's/%/%%/g'
}

register_service() {
    if [ "$OS" = darwin ]; then
        launch_agent="$HOME/Library/LaunchAgents/com.openpanda.node.plist"
        mkdir -p "$HOME/Library/LaunchAgents"
        # Logs live under ~/Library/Logs like any macOS app: /tmp wiped the
        # evidence on every reboot, and a crash loop's log is exactly the one
        # you need after the fact. The daemon's own WARN throttling keeps the
        # files small; if they still grow, prune the directory by hand.
        mkdir -p "$HOME/Library/Logs/openpanda"
        cat > "$launch_agent" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key><string>com.openpanda.node</string>
    <key>ProgramArguments</key>
    <array>
        <string>$(xml_escape "$BINDIR/panda")</string>
        <string>daemon</string>
    </array>
    <key>WorkingDirectory</key><string>$(xml_escape "$PREFIX")</string>
    <key>EnvironmentVariables</key>
    <dict>
        <key>PATH</key>
        <string>$(xml_escape "$(service_path)")</string>
    </dict>
    <key>RunAtLoad</key><true/>
    <key>KeepAlive</key><true/>
    <key>ProcessType</key><string>Background</string>
    <key>StandardOutPath</key><string>$(xml_escape "$HOME/Library/Logs/openpanda/daemon.out.log")</string>
    <key>StandardErrorPath</key><string>$(xml_escape "$HOME/Library/Logs/openpanda/daemon.err.log")</string>
</dict>
</plist>
EOF
        # Activation is best effort. `launchctl load` legitimately fails on a
        # headless/CI host and inside some SSH sessions; the plist is written
        # either way, so aborting here (`set -e`) would report a failed install
        # for an install that actually succeeded — and would do it after the
        # binary, symlink and PATH block were already in place.
        launchctl unload "$launch_agent" 2>/dev/null || true
        if launchctl load "$launch_agent" 2>/dev/null; then
            ok "$(T "已注册登录自启（LaunchAgent）。手动控制：\n     launchctl unload ~/Library/LaunchAgents/com.openpanda.node.plist   # 停用\n     launchctl load   ~/Library/LaunchAgents/com.openpanda.node.plist   # 启用" "login auto-start registered (LaunchAgent). Manual control:\n     launchctl unload ~/Library/LaunchAgents/com.openpanda.node.plist   # stop\n     launchctl load   ~/Library/LaunchAgents/com.openpanda.node.plist   # start")"
        else
            warn "$(T "已写入 $launch_agent，但 launchctl 未能加载它（无图形会话或权限不足）。\n     手动启用： launchctl load ~/Library/LaunchAgents/com.openpanda.node.plist" "wrote $launch_agent, but launchctl could not load it (no GUI session or permission).\n     To enable manually: launchctl load ~/Library/LaunchAgents/com.openpanda.node.plist")"
        fi
    else
        unit_dir="$HOME/.config/systemd/user"
        mkdir -p "$unit_dir"
        cat > "$unit_dir/openpanda.service" <<EOF
[Unit]
Description=OpenPanda node daemon (user)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment=$(systemd_quote "PATH=$(service_path)")
ExecStart=$(systemd_quote "$BINDIR/panda") daemon
WorkingDirectory=$(systemd_escape_specifiers "$PREFIX")
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
EOF
        # Enabling is best effort. `systemctl --user` needs a user D-Bus
        # session, which a headless server (plain SSH, no lingering session)
        # does not have: it fails with "Failed to connect to bus". The unit
        # file is written regardless, so this must warn rather than abort —
        # otherwise `--yes` on exactly the machines this node is built for
        # ends in a non-zero exit and no "安装完成", right after a successful
        # install.
        if ! command -v systemctl >/dev/null 2>&1; then
            warn "$(T "未找到 systemctl，已写入 $unit_dir/openpanda.service（请手动启用）" "systemctl not found — wrote $unit_dir/openpanda.service (enable it manually)")"
        elif systemctl --user daemon-reload 2>/dev/null \
            && systemctl --user enable --now openpanda.service 2>/dev/null; then
            ok "$(T "已注册登录自启（systemd --user）。手动控制：\n     systemctl --user disable --now openpanda.service   # 停用\n     systemctl --user enable  --now openpanda.service   # 启用" "login auto-start registered (systemd --user). Manual control:\n     systemctl --user disable --now openpanda.service   # stop\n     systemctl --user enable  --now openpanda.service   # start")"
        else
            # $USER is not guaranteed to exist: a container, a CI runner and a
            # systemd unit can all run without it, and this script sets -u, so
            # a bare $USER aborted the install with "parameter not set" — on
            # exactly the branch that exists to warn and carry on. Derive the
            # name instead of trusting the environment to supply it.
            linger_user="${USER:-}"
            if [ -z "$linger_user" ]; then
                linger_user="$(id -un 2>/dev/null)"
            fi
            if [ -z "$linger_user" ]; then
                linger_user="<your-user>"
            fi
            warn "$(T "已写入 $unit_dir/openpanda.service，但 systemctl --user 无法启用它\n     （当前会话没有用户 D-Bus；无桌面/纯 SSH 服务器上属正常）。\n     手动启用： systemctl --user enable --now openpanda.service\n     免登录常驻： loginctl enable-linger $linger_user" "wrote $unit_dir/openpanda.service, but systemctl --user could not enable it\n     (no user D-Bus in this session — normal on headless/SSH-only servers).\n     To enable manually: systemctl --user enable --now openpanda.service\n     To survive logout: loginctl enable-linger $linger_user")"
        fi
    fi
    if [ "$HAVE_CONFIG" = 0 ]; then
        warn "$(T "尚未发现用户级配置：请先运行 '$LINK_DIR/panda init' 生成 config.yaml 与能力卡，\n     否则自启 daemon 会以默认配置运行（且无能力卡，无法执行任务）。" "no user config found — run '$LINK_DIR/panda init' first to generate config.yaml and the capability card,\n     otherwise the auto-start daemon runs on defaults (and with no card it cannot execute tasks).")"
    fi
}

ask_service() {
    printf '%b' "${C_DIM}[openpanda]${C_RESET} $(T "是否注册开机自启服务（后台运行 panda daemon）？[y/N] " "Register a login auto-start service (runs panda daemon in the background)? [y/N] ")"
    read -r ans
    case "$ans" in
        [yY][eE][sS]|[yY]) register_service ;;
        *) info "$(T "跳过开机自启（可稍后手动注册，见 docs/install.md）" "skipping auto-start (you can register it later — see docs/install.md)")" ;;
    esac
}

case "$SERVICE_MODE" in
    yes) register_service ;;
    ask)
        if [ -t 0 ]; then ask_service; else info "$(T "非交互终端：跳过开机自启（可用 --yes 显式启用）" "non-interactive terminal: skipping auto-start (pass --yes to enable it)")"; fi
        ;;
    no) : ;;
esac

echo
ok "$(T "安装完成" "install complete")"
printf '%b' "${C_DIM}$(T "快速开始:" "quick start:")${C_RESET}\n"
printf '%b' "$(T "      panda init      # 交互式生成配置与能力卡\n" "      panda init      # interactively generate the config and capability card\n")"
printf '%b' "$(T "      panda repl      # 进入交互命令行\n" "      panda repl      # enter the interactive command line\n")"
printf '%b' "$(T "      panda web       # 打开内嵌 Web 控制台（自动登录）\n" "      panda web       # open the embedded web console (auto-login)\n")"
printf '%b' "$(T "自检：panda doctor\n" "self-check: panda doctor\n")"
printf '%b' "$(T "补全：panda completion bash|zsh|fish|powershell（打印到 stdout，source 或放入对应目录）\n" "completion: panda completion bash|zsh|fish|powershell (prints to stdout; source it or drop it into the matching dir)\n")"
printf '%b' "$(T "卸载：panda uninstall（白名单清理 + 自动备份；--purge 连用户数据一起删，--backup-only 仅备份）\n" "uninstall: panda uninstall (allowlist cleanup + automatic backup; --purge also removes user data, --backup-only only backs up)\n")"
printf '%b' "$(T "     开机自启的停用命令见上文；详见 docs/install.md\n" "     the auto-start stop commands are above; see docs/install.md for details\n")"
