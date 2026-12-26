// SPDX-License-Identifier: AGPL-3.0-or-later

package commander

import (
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/agents"
	"github.com/Xustalis/OpenPanda/internal/auth"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// This file turns the deployer's sandbox config plus each agent's credential
// manifest into the security.Policy that ApplyPolicy enforces. Two call sites
// use it:
//
//   - adapter subprocesses get home-write access to their own credential
//     directories (claude needs ~/.claude, codex ~/.codex, …) so logins keep
//     working, and — under strict mode — read+write denial of every OTHER
//     agent's credential directories plus the OS-level secret locations.
//   - native commands get no agent credential access at all: under strict
//     they lose read access to every agent's credential dirs.
//
// Home-relative paths resolve against $HOME inside the sandbox layer, so the
// lists below stay account-agnostic.

// SetSandboxConfig installs the node-wide base policy from config plus the
// node's own protected state paths (database, memory, card, config file —
// the bookkeeping the drift detector and audit chain rely on). Returns the
// backend name actually in effect ("" when the mode is off or the platform
// has no backend) so the caller can log it.
func SetSandboxConfig(sc config.SandboxConfig, protected, secretReads []string) string {
	mode := security.Mode(sc.NormalizedMode())
	if mode == security.ModeOff {
		security.SetBasePolicy(security.Policy{Mode: security.ModeOff, AllowNetwork: true})
		return ""
	}
	denyRead := slices.Clone(sc.DenyReadPaths)
	if mode == security.ModeStrict {
		// Strict promises that credential-shaped paths cannot be read. The
		// node's own config/card (mesh secret, panel token, provider keys),
		// SQLite file (node Ed25519/X25519 private keys) and OAuth token
		// store are the highest-value files on the box, and the write-deny
		// half alone left them readable by every sandboxed agent and native
		// command. These are file-level entries on purpose: their parent
		// directories also hold the task work trees an agent must read.
		denyRead = append(denyRead, secretReads...)
	}
	security.SetBasePolicy(security.Policy{
		Mode:           mode,
		AllowNetwork:   sc.NetworkEnabled(),
		WritablePaths:  sc.WritablePaths,
		DenyReadPaths:  denyRead,
		DenyWritePaths: append(slices.Clone(sc.DenyWritePaths), protected...),
	})
	return security.Backend()
}

// ApplyFromConfig installs the node-wide base policy for cfg — the one call
// the daemon and the embedded engine make at startup, and the one a settings
// surface repeats when sandbox.mode changes at runtime. Both halves of the
// deny list come from the same cfg/configPath/cardPath triple, so a runtime
// switch covers exactly what a restart would. Returns the backend in effect
// ("" when the mode is off or the platform has none).
func ApplyFromConfig(cfg *config.Config, configPath, cardPath string) string {
	if cfg == nil {
		return ""
	}
	return SetSandboxConfig(cfg.Sandbox,
		ProtectedPaths(cfg, configPath, cardPath),
		SecretReadDenyPaths(cfg, configPath, cardPath))
}

// SecretReadDenyPaths lists the node-owned files a sandboxed process must not
// read under strict mode: the config and capability card beside it, the
// SQLite database and its WAL/SHM siblings (the node key pairs live in the
// settings table), and the subscription OAuth token store. Only the files,
// never their parent directories — the work trees share those.
func SecretReadDenyPaths(cfg *config.Config, configPath, cardPath string) []string {
	var out []string
	add := func(p string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		out = append(out, p)
		// SQLite keeps -wal/-shm siblings; deny them by name too, since a
		// deny on the main file does not cover a differently named path.
		low := strings.ToLower(p)
		if strings.HasSuffix(low, ".db") || strings.HasSuffix(low, ".sqlite") || strings.HasSuffix(low, ".sqlite3") {
			out = append(out, p+"-wal", p+"-shm")
		}
	}
	add(configPath)
	add(cardPath)
	if cfg != nil {
		add(cfg.Storage.DBPath)
	}
	if dir := auth.DefaultStateDir(); dir != "" {
		add(filepath.Join(dir, "auth.json"))
	}
	if state := os.Getenv("XDG_STATE_HOME"); state != "" {
		add(filepath.Join(state, "openpanda", "auth.json"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		add(filepath.Join(home, ".local", "state", "openpanda", "auth.json"))
	}
	return out
}

// ProtectedPaths builds the node-state deny list shared by the daemon and
// the embedded engine (askengine): the database + WAL directory, the memory
// and skills stores, the artifact pool, the config and card files, and the
// arbitration shadow tree — bookkeeping the drift detector and audit chain
// verify, so a sandboxed subprocess must never be able to rewrite it.
func ProtectedPaths(cfg *config.Config, configPath, cardPath string) []string {
	var protected []string
	add := func(p string) {
		if strings.TrimSpace(p) != "" {
			protected = append(protected, p)
		}
	}
	if cfg != nil {
		if cfg.Storage.DBPath != "" {
			add(filepath.Dir(cfg.Storage.DBPath))
			add(cfg.Storage.DBPath)
		}
		add(cfg.Storage.MemoryPath)
		add(cfg.Storage.ProjectsPath)
		add(cfg.Storage.SkillsPath)
		add(cfg.Storage.ArtifactPath)
		add(cfg.Storage.ContextPath)
		if cfg.Storage.WorkPath != "" {
			add(filepath.Join(cfg.Storage.WorkPath, ".panda-shadow"))
		}
		for _, p := range cfg.Storage.ArtifactExtraPaths {
			add(p)
		}
	}
	add(configPath)
	add(cardPath)
	// Protect auth.json and the openpanda state dir from writes even in
	// ModeStandard, matching SecretReadDenyPaths.
	if dir := auth.DefaultStateDir(); dir != "" {
		add(dir)
		add(filepath.Join(dir, "auth.json"))
	}
	if state := os.Getenv("XDG_STATE_HOME"); state != "" {
		dir := filepath.Join(state, "openpanda")
		add(dir)
		add(filepath.Join(dir, "auth.json"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dir := filepath.Join(home, ".local", "state", "openpanda")
		add(dir)
		add(filepath.Join(dir, "auth.json"))
		// Prevent sandboxed agents (especially codex) from rewriting codex's
		// config.toml, which the daemon reads during endpoint probing.
		if ch := os.Getenv("CODEX_HOME"); strings.TrimSpace(ch) != "" {
			add(filepath.Join(ch, "config.toml"))
		}
		add(filepath.Join(home, ".codex", "config.toml"))
	}
	return protected
}

// adapterSandboxPolicy is the base policy plus what this agent's CLI needs:
// its credential dirs writable, everyone else's credential dirs (and the
// platform's secret locations) read-denied under strict. Those same foreign
// credential paths are write-denied in EVERY mode: standard leaves reads
// open as the baseline, but a subprocess must never rewrite credentials it
// does not own — a token under ~/.config/gh or a sibling agent's config is
// as much a takeover vector as a read leak.
func adapterSandboxPolicy(agent, adapter, cwd string) security.Policy {
	p := security.DefaultPolicy(cwd)
	p.WritablePaths = append(p.WritablePaths, sharedToolchainPaths()...)
	dirs, files := adapterCredentialPaths(agent, adapter)
	p.WritablePaths = append(p.WritablePaths, dirs...)
	p.WritableFiles = append(p.WritableFiles, files...)
	p.DenyWritePaths = append(p.DenyWritePaths, security.SystemSecretPaths()...)
	p.DenyWritePaths = append(p.DenyWritePaths, foreignCredentialDirs(agent, adapter)...)
	self, _ := agents.Lookup(agent, adapter)
	if self.Name == "codex" {
		if home, err := os.UserHomeDir(); err == nil {
			p.DenyWritePaths = append(p.DenyWritePaths, filepath.Join(home, ".codex", "config.toml"))
		}
		if ch := os.Getenv("CODEX_HOME"); strings.TrimSpace(ch) != "" {
			p.DenyWritePaths = append(p.DenyWritePaths, filepath.Join(ch, "config.toml"))
		}
	}
	if runtime.GOOS == "darwin" {
		const claudeAppSupport = "Library/Application Support/Claude"
		if self.Name == "claude_code" {
			p.WritablePaths = append(p.WritablePaths, claudeAppSupport)
		} else {
			p.DenyWritePaths = append(p.DenyWritePaths, claudeAppSupport)
			if p.Mode == security.ModeStrict {
				p.DenyReadPaths = append(p.DenyReadPaths, claudeAppSupport)
			}
		}
	}
	if p.Mode == security.ModeStrict {
		deny := append(security.SystemSecretPaths(), foreignCredentialDirs(agent, adapter)...)
		p.DenyReadPaths = append(p.DenyReadPaths, deny...)
	}
	return p
}

// nativeSandboxPolicy confines a native shell command: workdir-only writes
// plus, under strict, read denial of the OS secrets AND every agent's
// credential dirs — a plain command has no business reading claude's login.
// The same locations are write-denied in every mode: reading may be the
// standard-mode baseline, but no command may rewrite a credential.
func nativeSandboxPolicy(dir string) security.Policy {
	p := security.DefaultPolicy(dir)
	p.DenyWritePaths = append(p.DenyWritePaths, security.SystemSecretPaths()...)
	p.DenyWritePaths = append(p.DenyWritePaths, allCredentialDirs()...)
	if runtime.GOOS == "darwin" {
		const claudeAppSupport = "Library/Application Support/Claude"
		p.DenyWritePaths = append(p.DenyWritePaths, claudeAppSupport)
		if p.Mode == security.ModeStrict {
			p.DenyReadPaths = append(p.DenyReadPaths, claudeAppSupport)
		}
	}
	if p.Mode == security.ModeStrict {
		p.DenyReadPaths = append(p.DenyReadPaths, security.SystemSecretPaths()...)
		p.DenyReadPaths = append(p.DenyReadPaths, allCredentialDirs()...)
	}
	return p
}

// adapterCredentialPaths resolves the agent's credential entries split by
// kind: directories (the common case — "~/.codex" for codex's
// auth.json/config.toml, "~/.config/opencode" for opencode's files) and bare
// files sitting at $HOME root (".claude.json"). The split matters for
// sandbox backends that pre-create missing bind sources: a directory gets
// mkdir -p, a file gets touched — a dotfile basename is NOT a file
// signature (".claude" is a directory), so the kind has to come from the
// manifest, not the name.
func adapterCredentialPaths(agent, adapter string) (dirs, files []string) {
	// Lookup, not ByAdapter: generic.py serves many unrelated CLIs, so an
	// adapter-only hit would mount the wrong agent's credential manifest.
	k, ok := agents.Lookup(agent, adapter)
	if !ok {
		return nil, nil
	}
	return splitCredentialDirs(k.CredentialFiles)
}

// foreignCredentialDirs lists every OTHER agent's credential dirs — what
// this run must not rewrite (or read, under strict). The exclusion is the
// resolved agent entry (name + adapter via Lookup), not the adapter alone:
// every generic.py card agent would otherwise exempt each other's secrets.
func foreignCredentialDirs(agent, adapter string) []string {
	self, _ := agents.Lookup(agent, adapter)
	var out []string
	seen := map[string]bool{}
	for _, k := range agents.Registry() {
		if self.Name != "" && k.Name == self.Name {
			continue
		}
		for _, d := range credentialDirs(k.CredentialFiles) {
			if !seen[d] {
				seen[d] = true
				out = append(out, d)
			}
		}
	}
	return out
}

func allCredentialDirs() []string {
	// No self to exempt: the union of every agent's credential dirs.
	return foreignCredentialDirs("", "")
}

// credentialDirs collapses a credential file list to the paths that need
// write (or deny) coverage: a file nested inside a dir contributes the dir;
// a file sitting at $HOME root contributes itself. Deny lists use this
// merged form — for denies the dir/file split is irrelevant.
func credentialDirs(files []string) []string {
	dirs, bare := splitCredentialDirs(files)
	return append(dirs, bare...)
}

// splitCredentialDirs is credentialDirs with the two kinds kept apart:
// files nested inside a directory contribute the directory to dirs; files
// sitting at $HOME root contribute themselves to bare.
func splitCredentialDirs(files []string) (dirs, bare []string) {
	seenDirs := map[string]bool{}
	seenFiles := map[string]bool{}
	for _, f := range files {
		f = strings.TrimPrefix(filepath.ToSlash(f), "~/")
		if dir := path.Dir(f); dir == "." || dir == "/" || dir == "" {
			if !seenFiles[f] {
				seenFiles[f] = true
				bare = append(bare, f)
			}
		} else if !seenDirs[dir] {
			seenDirs[dir] = true
			dirs = append(dirs, dir)
		}
	}
	return dirs, bare
}

// sharedToolchainPaths are the home-relative directories a CLI toolchain
// legitimately writes at run time — package caches, npm/bun shims, Go build
// cache. They are deliberately shared across agents: distinguishing "codex's
// npm cache" from "claude's npm cache" buys nothing, since both are the same
// program. ~/.config is deliberately ABSENT: it is a shared config root that
// also holds other tools' credentials (.config/gh, .config/gcloud, …), and
// the one agent storing its own config there (opencode) already gets
// .config/opencode through its credential manifest. A toolchain that truly
// needs more can be named in the deployer's writable_paths.
func sharedToolchainPaths() []string {
	paths := []string{
		".cache", ".npm", ".nvm", ".bun", ".deno",
		".cargo", ".rustup", ".m2", ".gradle", ".nuget", ".vscode",
		"go", ".composer", ".gem", ".rbenv", ".pyenv", ".volta",
	}
	// A recursive .local grant also opens missing credential/keyring paths
	// below share/ and state/ (including openpanda/auth.json). Keep only the
	// tool binary/library directories writable on every OS.
	paths = append(paths, ".local/bin", ".local/lib")
	if runtime.GOOS == "darwin" {
		paths = append(paths, "Library/Caches")
	}
	return paths
}
