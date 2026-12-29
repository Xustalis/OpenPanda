# SPDX-License-Identifier: AGPL-3.0-or-later

GO ?= go
BIN := bin/panda
# VERSION is read from internal/version/version.go by default. Set explicitly
# for release packaging, e.g. `make release VERSION=0.0.7`. Never bump the
# ?= default here: the version.go file is the single source of truth, and
# writing a stale number here is exactly how built binaries show the wrong
# version when built via the default `make build`.
VERSION ?= $(shell sed -n 's/^var Version = "\(.*\)"/\1/p' internal/version/version.go)
# RELEASE_LDFLAGS is the full ldflags bundle used for release targets
# (cross-compiled binaries shipped to users). Development builds use
# LDFLAGS_DEV below: stripped symbols, no version override — they keep the
# version.Version source value (including the -beta / -rc suffixes that a
# VERSION override here would strip).
RELEASE_LDFLAGS := -s -w -X github.com/Xustalis/OpenPanda/internal/version.Version=$(VERSION) -X github.com/Xustalis/OpenPanda/internal/version.Provenance=release
# A pinned release key bakes its public half into release binaries so the
# self-update path verifies checksums.txt.sig by default. Same knob as
# scripts/package.sh (which additionally signs checksums.txt itself).
ifneq ($(OPENPANDA_RELEASE_PUBKEY),)
RELEASE_LDFLAGS += -X github.com/Xustalis/OpenPanda/internal/version.ReleasePubKey=$(OPENPANDA_RELEASE_PUBKEY)
endif
LDFLAGS_DEV := -s -w

# Static binaries by default (no cgo). A small minority of users with
# CGO-only dependencies can override via `make build CGO_ENABLED=1`.
CGO_ENABLED ?= 0
export CGO_ENABLED

# Web dependency install for the gate targets. `npm ci` against the committed
# package-lock.json, not `npm install`: the gate is supposed to answer "does
# this tree build", and `npm install` is free to resolve — and rewrite — a
# different dependency tree than the lockfile every other run and the CI cache
# are pinned to. A dependency change is a deliberate `npm install` plus a
# lockfile commit.
#
# `npm ci` always wipes node_modules and re-downloads, so the gate targets need
# a reachable registry. For offline or metered local work, override it:
#   make web NPM_INSTALL="npm install --no-fund --no-audit"
NPM_INSTALL ?= npm ci --no-fund --no-audit

.PHONY: all build web web-test web-gate build-webui build-darwin-amd64 build-darwin-arm64 build-linux-arm64 build-linux-amd64 build-windows-amd64 build-windows-arm64 \
        release-darwin-amd64 release-darwin-arm64 release-linux-arm64 release-linux-amd64 release-windows-amd64 release-windows-arm64 \
        dev test test-go test-python adapter-test eval-assistant vet staticcheck fmt fmt-check repo-checks site-check test-installers race race-focused race-dirsync build-variants gate gate-all run run-local measure clean icons winres release package release-local install-local package-macos-app notarize-macos package-windows-installer

all: build

# Default: native platform binary (stripped symbols, version from source).
# Run `make web` BEFORE `make build` for a binary that embeds the real web
# console; without it the binary embeds the committed placeholder dist.
# The fmt-check + vet gate prevents "but it compiles on my machine" drift
# where a PR lands with a broken vet warning or unformatted code.
build: fmt-check vet
	$(GO) build -ldflags "$(LDFLAGS_DEV)" -o $(BIN) ./cmd/panda
	@# Sign with the stable local identity when it is present in the keychain:
	@# an ad-hoc signature embeds a fresh cdhash on every rebuild, and macOS
	@# treats each one as a new TCC Local Network identity, so a launchd
	@# daemon silently loses its grant after every build. Fall back to ad-hoc
	@# (`-`) so a machine without the certificate — every CI runner — still
	@# produces a signed binary.
	@if [ "$$(uname -s)" = "Darwin" ]; then \
		codesign --force --deep --identifier com.openpanda.node --sign "OpenPanda Local Development" $(BIN) 2>/dev/null \
		|| codesign --force --deep --sign - $(BIN) 2>/dev/null || true; \
	fi

# Build the web console (webui/app) into webui/panel/dist/app, where go:embed
# folds it into the panel binary. Requires node/npm. The committed
# dist/index.html placeholder is never touched (vite empties only dist/app).
web:
	cd webui/app && $(NPM_INSTALL) && npm run typecheck && npm run build
	@if [ ! -f webui/panel/dist/app/index.html ]; then \
		echo "make web: dist/app/index.html missing — the build did not land"; exit 1; fi

# Console typecheck + unit tests (node's own runner — no test framework is
# installed). Separate from `make test` because it needs node, which the Go
# gate does not: CI runs it wherever `make web` runs.
web-test:
	cd webui/app && $(NPM_INSTALL) && npm run typecheck && npm test

# The web leg exactly as the CI gate runs it: one install, then typecheck,
# unit tests and the production build. `web-test` and `web` remain available on
# their own, but running those two back to back installs twice and typechecks
# twice for the same answer.
web-gate:
	cd webui/app && $(NPM_INSTALL) && npm run typecheck && npm test && npm run build
	@if [ ! -f webui/panel/dist/app/index.html ]; then \
		echo "web-gate: dist/app/index.html missing — the build did not land"; exit 1; fi

# Web panel sidecar with the embedded console. `make web` first for a real UI;
# without it the binary embeds the committed placeholder.
build-webui: web fmt-check vet
	$(GO) build -ldflags "$(LDFLAGS_DEV)" -o $(BIN)-webui ./webui/cmd/panel

# Cross-compile targets
build-darwin-amd64: fmt-check vet
	GOOS=darwin GOARCH=amd64 $(GO) build -ldflags "-s -w" -o $(BIN)-darwin-amd64 ./cmd/panda

build-darwin-arm64: fmt-check vet
	GOOS=darwin GOARCH=arm64 $(GO) build -ldflags "-s -w" -o $(BIN)-darwin-arm64 ./cmd/panda

build-linux-arm64: fmt-check vet
	GOOS=linux GOARCH=arm64 $(GO) build -ldflags "-s -w" -o $(BIN)-linux-arm64 ./cmd/panda

build-linux-amd64: fmt-check vet
	GOOS=linux GOARCH=amd64 $(GO) build -ldflags "-s -w" -o $(BIN)-linux-amd64 ./cmd/panda

build-windows-amd64: fmt-check vet
	GOOS=windows GOARCH=amd64 $(GO) build -ldflags "-s -w" -o $(BIN)-windows-amd64.exe ./cmd/panda

build-windows-arm64: fmt-check vet
	GOOS=windows GOARCH=arm64 $(GO) build -ldflags "-s -w" -o $(BIN)-windows-arm64.exe ./cmd/panda

# Lite build (farsky): no embedded web console, no Bubble Tea TUI — the
# smallest resident footprint for Raspberry Pi, embedded Linux, and pure
# CLI nodes. Everything else is identical: daemon, mesh, DTN, queue, ask.
build-lite: fmt-check vet
	$(GO) build -tags lite -ldflags "$(LDFLAGS_DEV)" -o $(BIN)-lite ./cmd/panda

# Check the lite graph and its 32-bit release target before merging. A host
# build cannot catch untyped constants that overflow int on ARMv7.
build-variants:
	$(GO) build -tags lite ./...
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 $(GO) build -tags lite ./...

# Cross-compiled lite variants for the devices lite exists for. linux-armv7
# targets 32-bit Pi OS; the 64-bit pair covers Pi 4/5 64-bit and SBCs.
build-lite-linux-amd64: fmt-check vet
	GOOS=linux GOARCH=amd64 $(GO) build -tags lite -ldflags "-s -w" -o $(BIN)-lite-linux-amd64 ./cmd/panda

build-lite-linux-arm64: fmt-check vet
	GOOS=linux GOARCH=arm64 $(GO) build -tags lite -ldflags "-s -w" -o $(BIN)-lite-linux-arm64 ./cmd/panda

build-lite-linux-armv7: fmt-check vet
	GOOS=linux GOARCH=arm GOARM=7 $(GO) build -tags lite -ldflags "-s -w" -o $(BIN)-lite-linux-armv7 ./cmd/panda

# Release: version-tagged binaries for every target platform into dist/.
# One `make web` up front — the embedded console is platform-independent.
release: web fmt-check vet release-darwin-amd64 release-darwin-arm64 release-linux-arm64 release-linux-amd64 release-windows-amd64 release-windows-arm64

# release-local is the one-command "build the panel + cross-compile for the
# three desktop platforms and package everything" used by the maintainer
# before a ship. It differs from `release` only in running the packaging
# step (tar.gz/zip + checksums) as the final action.
release-local: release package

release-darwin-amd64:
	GOOS=darwin GOARCH=amd64 $(GO) build -ldflags "$(RELEASE_LDFLAGS)" -o dist/panda-$(VERSION)-darwin-amd64 ./cmd/panda

release-darwin-arm64:
	GOOS=darwin GOARCH=arm64 $(GO) build -ldflags "$(RELEASE_LDFLAGS)" -o dist/panda-$(VERSION)-darwin-arm64 ./cmd/panda

release-linux-arm64:
	GOOS=linux GOARCH=arm64 $(GO) build -ldflags "$(RELEASE_LDFLAGS)" -o dist/panda-$(VERSION)-linux-arm64 ./cmd/panda

release-linux-amd64:
	GOOS=linux GOARCH=amd64 $(GO) build -ldflags "$(RELEASE_LDFLAGS)" -o dist/panda-$(VERSION)-linux-amd64 ./cmd/panda

release-windows-amd64:
	GOOS=windows GOARCH=amd64 $(GO) build -ldflags "$(RELEASE_LDFLAGS)" -o dist/panda-$(VERSION)-windows-amd64.exe ./cmd/panda

release-windows-arm64:
	GOOS=windows GOARCH=arm64 $(GO) build -ldflags "$(RELEASE_LDFLAGS)" -o dist/panda-$(VERSION)-windows-arm64.exe ./cmd/panda

# One-command release packaging: cross-compiles every supported platform into
# dist/panda-<version>-<os>-<arch>.tar.gz (unix) / .zip (windows) plus a
# checksums.txt, for GitHub Releases. Run `make web` first so the embedded
# console is baked into every binary.
package:
	./scripts/package.sh $(VERSION)

# macOS desktop distribution: a thin .app shell around the same binary, a
# .dmg, and (with credentials in the environment) notarization. The scripts
# print what they skipped when OPENPANDA_CODESIGN_IDENTITY /
# OPENPANDA_NOTARY_PROFILE are not set; they never read a credential from the
# repository.
package-macos-app: fmt-check vet
	@if [ "$$(uname -s)" != "Darwin" ]; then \
		echo "package-macos-app: macOS only" >&2; exit 1; \
	fi; \
	bin="$${OPENPANDA_APP_BINARY:-}"; \
	if [ -z "$$bin" ]; then \
		case "$$(uname -m)" in \
			arm64) arch=arm64 ;; \
			x86_64) arch=amd64 ;; \
			*) echo "package-macos-app: unsupported architecture: $$(uname -m)" >&2; exit 1 ;; \
		esac; \
		ldflags="-s -w -X github.com/Xustalis/OpenPanda/internal/version.Version=$(VERSION) -X github.com/Xustalis/OpenPanda/internal/version.Provenance=release"; \
		pubkey=""; \
		if [ -n "$${OPENPANDA_RELEASE_KEY:-}" ]; then \
			pubkey=$$($(GO) run ./scripts/sign-release -pub) || exit 1; \
		elif [ -n "$${OPENPANDA_RELEASE_PUBKEY:-}" ]; then \
			pubkey="$$OPENPANDA_RELEASE_PUBKEY"; \
		fi; \
		if [ -n "$$pubkey" ]; then \
			ldflags="$$ldflags -X github.com/Xustalis/OpenPanda/internal/version.ReleasePubKey=$$pubkey"; \
		fi; \
		mkdir -p dist; \
		bin="dist/panda-$(VERSION)-darwin-$$arch"; \
		GOOS=darwin GOARCH="$$arch" $(GO) build -ldflags "$$ldflags" -o "$$bin" ./cmd/panda || exit 1; \
	fi; \
	OPENPANDA_APP_BINARY="$$bin" ./scripts/build-macos-app.sh $(VERSION)

notarize-macos: package-macos-app
	@if [ -n "$$OPENPANDA_NOTARY_PROFILE" ]; then \
		dmg=$$(ls dist/panda-$(VERSION)-darwin-*.dmg | head -1); \
		xcrun notarytool submit "$$dmg" --keychain-profile "$$OPENPANDA_NOTARY_PROFILE" --wait && \
		xcrun stapler staple "$$dmg" && echo "notarized and stapled $$dmg"; \
	else \
		echo "未配置 OPENPANDA_NOTARY_PROFILE，跳过公证；产物未公证，Gatekeeper 会拦截下载的副本"; \
	fi

# Windows desktop distribution: an Inno Setup installer around the release
# .exe. It needs Windows (ISCC.exe, signtool.exe); anywhere else the target
# says so and does nothing.
package-windows-installer:
	@case "$$(uname -s 2>/dev/null || echo Windows)" in \
		MINGW*|MSYS*|CYGWIN*|Windows*) pwsh -File scripts/build-windows-installer.ps1 ;; \
		*) echo "package-windows-installer: 在 Windows 上运行（需要 Inno Setup 的 ISCC.exe）；当前平台跳过" ;; \
	esac

# The bundled Python adapters get a black-box leg of their own: fake CLIs on
# PATH assert the argv/env/progress/timeout contracts, so an adapter flag
# change has to be a deliberate contract edit (needs python3; CI runs it as
# its own gate leg).
adapter-test:
	python3 tests/adapter_contract_test.py

# v0.2.0 assistant security and quality eval gate: runs the red-team indirect
# prompt-injection corpus (0% bypass hard gate) and dual-domain taint invariants.
eval-assistant:
	$(GO) test -v ./internal/eval/...

# TUI mouse-ownership check. It needs its own leg because the regression it
# catches is invisible to unit tests: it is about the bytes the binary writes to
# the tty (whether it asks for cell-motion reporting, which is what silently
# kills drag-select / double-click / copy). Drives the real binary in a pty, so
# it is skipped where there is no pty — loud, not silent, and CI runs it for
# real on Linux.
tui-pty-test: build
	@if [ "$$(uname -s)" = "Darwin" ] || [ "$$(uname -s)" = "Linux" ]; then \
		PANDA_BIN=$(BIN) python3 scripts/tui-mouse-pty-check.py; \
	else \
		echo "tui-pty-test: skipped — this platform has no pty (run it on macOS/Linux)"; \
	fi

# TUI exit-visibility check: drives a real turn to failure in a pty and asserts
# the pair lands in the convo file, the "saved / resume" note prints on the
# restored normal screen, and the terminal is left clean. Same reason as the
# mouse leg: the ordering and the bytes only exist in a real terminal.
tui-pty-exit-test: build
	@if [ "$$(uname -s)" = "Darwin" ] || [ "$$(uname -s)" = "Linux" ]; then \
		PANDA_BIN=$(BIN) python3 scripts/tui-exit-pty-check.py; \
	else \
		echo "tui-pty-exit-test: skipped — this platform has no pty (run it on macOS/Linux)"; \
	fi

# TUI side-channel check: /side opens the channel frame, Esc gives the main
# frame back, reopening lands in the same channel, /side close discards it.
# These are facts about frames in a live terminal, not values a unit test can
# read.
tui-pty-side-test: build
	@if [ "$$(uname -s)" = "Darwin" ] || [ "$$(uname -s)" = "Linux" ]; then \
		PANDA_BIN=$(BIN) python3 scripts/tui-side-pty-check.py; \
	else \
		echo "tui-pty-side-test: skipped — this platform has no pty (run it on macOS/Linux)"; \
	fi

# TUI task-rail check: Ctrl+B opens a second column beside the transcript, the
# column lists the thread's unfinished work, and closing it gives the columns
# back. Layout splices are only observable in a real terminal.
tui-pty-sidebar-test: build
	@if [ "$$(uname -s)" = "Darwin" ] || [ "$$(uname -s)" = "Linux" ]; then \
		PANDA_BIN=$(BIN) python3 scripts/tui-sidebar-pty-check.py; \
	else \
		echo "tui-pty-sidebar-test: skipped — this platform has no pty (run it on macOS/Linux)"; \
	fi

# Use test-go for the local Go edit/test loop. test composes both language
# suites, and gate-all adds race, web and PTY checks for the final pass.
test: test-python test-go

test-python: adapter-test
	python3 tests/local_install_test.py
	python3 tests/execution_diagnostics_test.py
	python3 tests/live_dag_metrics_test.py

test-go:
	$(GO) test ./...

vet:
	$(GO) vet ./...

# staticcheck adds the checks go vet deliberately leaves out (SA*/S1*/QF* —
# dead writes, redundant branches, deprecated-API drift). Pinned like
# gotestsum in gate.yml so a linter release cannot surprise-fail an unchanged
# tree; 2026.2.x is the first line that understands Go 1.26 export data and
# syntax. `go run` resolves it through the module cache, so after the first
# download the leg works offline. Not a build prerequisite: it needs the
# network once, and `make build` must stay hermetic.
staticcheck:
	$(GO) run honnef.co/go/tools/cmd/staticcheck@2026.2.2 ./...

# vuln answers the question staticcheck cannot: is anything this tree reaches
# already known-bad? It scans the import graph against the Go vulnerability
# database and reports only vulnerabilities with a reachable call path, so a
# module that is merely present in go.sum does not fail the gate.
#
# This leg exists because the audit found GO-2026-6809 (crypto/x509 intermediate
# certificate handling) reachable through bus.Client.Dial on the pinned Go
# 1.26.9 toolchain — a stdlib CVE that no amount of vetting our own code would
# have surfaced, and that nothing in the gate was looking for. The `go` directive
# in go.mod also includes the GO-2026-6859 HTTP fix; this target is what keeps
# the next one from shipping silently.
#
# Like staticcheck it resolves through the module cache (`go run …@latest`), so
# it needs the network once and works offline afterwards. It exits non-zero on a
# finding, which is the point: a reachable CVE is a gate failure, not a warning.
VULNCHECK ?= golang.org/x/vuln/cmd/govulncheck@latest
vuln:
	$(GO) run $(VULNCHECK) ./...

# Formatting is part of the gate, not a reviewer's job: gofmt disagreements are
# the one class of diff noise that is entirely mechanical to prevent.
fmt:
	$(GO) fmt ./...

fmt-check:
	@git rev-parse --is-inside-work-tree >/dev/null 2>&1 || { echo "fmt-check: not a git worktree, so 'git ls-files' has nothing to check"; exit 1; }
	@unformatted=$$(git ls-files -z '*.go' | xargs -0 -n 32 gofmt -l) || { echo "gofmt check failed"; exit 1; }; \
	if [ -n "$$unformatted" ]; then \
		echo "gofmt needed:"; echo "$$unformatted"; exit 1; \
	fi

# Repository hygiene checks mirrored from gate.yml's lint job.
repo-checks:
	$(GO) mod tidy -diff
	sh scripts/check-docs.sh
	sh scripts/check-actions-pinned.sh

# The marketing site has no build step: Pages publishes site/ verbatim. This is
# the publish gate in .github/workflows/pages.yml and the local equivalent. It
# stays out of `gate`, which is a Go-only pipeline by design.
site-check:
	python3 scripts/check-site.py

# The per-package test timeout is raised for the race legs. Under -race the
# e2e suite uses real loopback websockets and timers; shared CI runners can
# stall those even though application fixtures now clone a migrated schema.
# The CI job's own budget is 20 minutes, so 15m leaves room.
race:
	CGO_ENABLED=1 $(GO) test -race -timeout 15m ./...

# race-focused is the race detector scoped to the packages that actually share
# state across goroutines and connections — the CI gate's race leg. `race`
# (full suite) remains the pre-release check; the extra minutes it spends on
# goroutine-free packages buy no detections. CGO is forced on because -race
# requires it and some runners leave it disabled.
race-focused:
	CGO_ENABLED=1 $(GO) test -race -timeout 15m ./internal/core/... ./internal/commander/... ./internal/bus/... ./internal/storage/... ./internal/testdb/... ./internal/askengine/... ./internal/scheduler/... ./internal/intake/... ./internal/taskflow/... ./internal/taskhub/... ./internal/taskproviders/... ./webui/panel/...

# Stress the directory-sync readiness boundary first, then run the complete
# race-focused gate once. Vary scheduling without repeating unrelated suites.
# Explicit -count bypasses cached results; every failed iteration fails the run.
race-dirsync:
	CGO_ENABLED=1 $(GO) test -race -timeout 3m -count=20 -cpu=1,2,4,8 -run '^Test(SignedDirSnapshotSkipsIdentitySkeleton|DirSyncEndToEnd)$$' ./internal/core

# ============================================================================
# CI Gate 清单化 (§稳定性 P1)
#
# 执行顺序：按「成本从低到高」排列，越靠前的检查越快，失败时能快速
# 反馈，避免把机器时间浪费在明知会失败的昂贵步骤上。
#
# gate  — Go-only pipeline（后端特性分支使用）
#   1. fmt-check    (go fmt 格式校验，毫秒级，成本最低)
#   2. vet          (go vet 静态语义检查，秒级)
#   3. build        (实际编译 go build ./...，验证编译通过)
#      build-variants (native lite 与 Linux ARMv7 的编译检查)
#   4. adapter-test (Python adapter 黑盒契约，秒级)
#   5. test         (go test ./... 单元测试，十秒级)
#   6. race-focused (-race 竞态检测，只覆盖并发热点包，最昂贵，最后才跑)
#
# gate-all — 全栈 pipeline（前端改动 / 合并前自检）
#   在 gate 之上追加：
#   7. web-gate     (npm ci + typecheck + 前端单测 + vite 生产构建，验证 embed 产物)
#   8. tui-pty-test (真实 pty 下的鼠标所有权契约)
#   9. tui-pty-exit-test (真实 pty 下的退出提示与失败轮次持久化契约)
#  10. tui-pty-side-test (真实 pty 下的侧边对话进入/返回/重进/关闭契约)
#  11. tui-pty-sidebar-test (真实 pty 下的任务侧栏开/关与列宽归还契约)
#
# 与 CI 的对应关系：
#   gate.yml 的每个 job 都必须能在这里跑出来，否则一个只在 CI 里存在的
#   检查就成了本地不可复现的黑盒。race 腿两边都必须是 race-focused —
#   全量 `make race` 是发版前的超集检查，不是合并门禁（它把绝大部分时间
#   花在本来就不共享状态的包上，换不来任何额外检出）。
#
# 说明：
#   - fmt-check 在 build 目标中也被前置依赖，所以 `make build` 本身
#     就不会放过未格式化的代码；这里单独列出是为报告更清晰。
#   - CGO_ENABLED=0 默认静态化，避免发布二进制出现 libc 依赖。
#   - 版本号从 internal/version/version.go 提取，禁止在 Makefile 中
#     写死 VERSION 默认值，避免版本漂移。
# ============================================================================
gate: fmt-check vet staticcheck vuln build build-variants eval-assistant test race-focused

# gate-all is gate + repo-checks + the web pipeline (one install, then
# typecheck + ui build + web tests) + the site check + installer end-to-end +
# the TUI pty checks. CI runs these as separate jobs (see
# .github/workflows/gate.yml); gate-all is the local equivalent for a
# pre-merge pass.
gate-all: gate repo-checks web-gate site-check test-installers tui-pty-test tui-pty-exit-test tui-pty-side-test tui-pty-sidebar-test

# Same script as the required `installers (ubuntu-latest)` leg in gate.yml.
test-installers:
	sh scripts/test-installers.sh

# Regenerate the PWA icon set (webui/app/public/icons/) from the stdlib-only generator.
icons:
	$(GO) run ./scripts/genicons

# Windows resource objects. deploy/windows/panda.manifest declares per-monitor
# DPI awareness; without a manifest Windows classifies the process as
# DPI-unaware and paints every native window at 96 DPI before stretching the
# bitmap to the display scale, which is why the folder chooser came out blurry
# on a 150% desktop. `go build` links *.syso automatically and the generated
# objects are committed, so this target only needs re-running when the manifest
# changes — a plain build never needs rsrc or network access.
winres:
	$(GO) run github.com/akavel/rsrc@v0.10.2 -manifest deploy/windows/panda.manifest -arch amd64 -o cmd/panda/rsrc_windows_amd64.syso
	$(GO) run github.com/akavel/rsrc@v0.10.2 -manifest deploy/windows/panda.manifest -arch arm64 -o cmd/panda/rsrc_windows_arm64.syso
	$(GO) run github.com/akavel/rsrc@v0.10.2 -manifest deploy/windows/panda.manifest -arch amd64 -o webui/cmd/panel/rsrc_windows_amd64.syso
	$(GO) run github.com/akavel/rsrc@v0.10.2 -manifest deploy/windows/panda.manifest -arch arm64 -o webui/cmd/panel/rsrc_windows_arm64.syso

# Quick-start: build (if needed) and open the web console with config.yaml.
# One command to see everything — auto token, auto browser, loopback-only.
dev: build
	./bin/panda web --config config.yaml

run:
	OPENPANDA_DEV_ADAPTERS=1 $(GO) run ./cmd/panda daemon --config config.yaml

# Start the daemon + webui sidecar locally with one command (see scripts/run-local.sh).
run-local:
	exec ./scripts/run-local.sh

# install-local syncs a fresh build over every panda location a developer
# machine accumulates: the ~/.local/bin PATH entry and the install.sh release
# prefix (~/.local/share/openpanda/bin). A stale copy left behind still opens
# the shared data directory, and an older-schema binary dies at startup with
# "schema version newer than binary" — syncing both keeps one habit safe.
# Keep web generation and Go embedding ordered even under make -j.
install-local: web
	$(MAKE) build
	sh scripts/install-local.sh "$(CURDIR)" "$(HOME)"

# Measure steady-state RSS: start core, sample after 2s, stop.
measure:
	@$(MAKE) build
	@./bin/panda daemon --config testdata/node-a.yaml > /tmp/panda-measure.log 2>&1 & \
		echo $$! > /tmp/panda-measure.pid; \
		sleep 2; \
		ps -o rss= -p $$(cat /tmp/panda-measure.pid) | awk '{printf "RSS: %.2f MB\n", $$1/1024}'; \
		kill -TERM $$(cat /tmp/panda-measure.pid) 2>/dev/null

# Run the performance benchmarks with allocation reporting: routing match and
# decision, wire codec (control + 1 MiB data frames), dispatch dedup.
bench:
	go test -run '^$$' -bench . -benchmem ./internal/ledger/ ./internal/scheduler/ ./internal/bus/ ./internal/core/ ./internal/defense/

clean:
	rm -rf bin dist
