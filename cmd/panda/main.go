// SPDX-License-Identifier: AGPL-3.0-or-later

// Command panda is the OpenPanda CLI. With no subcommand it drops into the
// interactive REPL (the operator's seat); `panda daemon` runs the headless
// kernel that registers this node's capabilities and delegates/executes
// tasks over WebSocket. Other subcommands: ask (unified entry model), web
// (embedded console), status/queue/task/approve/reject/cancel/logs (one-shot
// panel), version.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Xustalis/OpenPanda/internal/artifact"
	"github.com/Xustalis/OpenPanda/internal/channel"
	"github.com/Xustalis/OpenPanda/internal/commander"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/configsync"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/executil"
	"github.com/Xustalis/OpenPanda/internal/guard"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/log"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/nodecli"
	"github.com/Xustalis/OpenPanda/internal/nodeidentity"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	projectstore "github.com/Xustalis/OpenPanda/internal/projects"
	"github.com/Xustalis/OpenPanda/internal/reminders"
	"github.com/Xustalis/OpenPanda/internal/scheduler"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/self"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/skills"
	"github.com/Xustalis/OpenPanda/internal/storage"
	"github.com/Xustalis/OpenPanda/internal/taskflow"
	"github.com/Xustalis/OpenPanda/internal/trust"
	"github.com/Xustalis/OpenPanda/internal/updater"
	versionpkg "github.com/Xustalis/OpenPanda/internal/version"
	"github.com/Xustalis/OpenPanda/internal/work"
)

var version = versionpkg.Version

// websocketBindGrace is how long the daemon tolerates a WebSocket bind failure
// before giving up. The tolerance exists for one real case: a same-identity
// engine that claimed the node row while this daemon was down still holds the
// socket and will release it when it exits. Beyond that window the address
// belongs to something that is not going away, and a daemon that cannot accept
// peers must exit non-zero rather than sit in a warning loop that a supervisor
// reads as healthy.
const websocketBindGrace = 60 * time.Second

func main() {
	// A Windows self-update renames the running image to <exe>.old because the
	// locked file cannot be replaced in place; the fresh process sweeps that
	// sidecar here. No-op on unix (the atomic rename-over leaves nothing).
	updater.SweepResidue()
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-v") {
		fmt.Printf("panda %s\n", versionpkg.Display())
		return
	}
	// `panda --help` / `panda -h` must show the main help, not be swallowed
	// by parseSubcommand's "leading dash = flag" skip and fall into the REPL.
	if len(os.Args) > 1 && (os.Args[1] == "--help" || os.Args[1] == "-h") {
		printUsage(os.Stdout)
		return
	}
	// macOS Finder launches .app bundles with a synthetic `-psn_*` argument and
	// without a controlling TTY. Route directly into `panda tray --with-web`
	// (starting the embedded console + browser) instead of crashing into TUI REPL.
	rawArgs := os.Args[1:]
	launchedFromMacApp := false
	cleanedArgs := make([]string, 0, len(rawArgs))
	for _, a := range rawArgs {
		if strings.HasPrefix(a, "-psn_") {
			launchedFromMacApp = true
			continue
		}
		cleanedArgs = append(cleanedArgs, a)
	}
	if !launchedFromMacApp && runtime.GOOS == "darwin" && len(cleanedArgs) == 0 {
		if exe, err := os.Executable(); err == nil && strings.Contains(exe, ".app/Contents/MacOS/") {
			if fi, serr := os.Stdin.Stat(); serr == nil && (fi.Mode()&os.ModeCharDevice) == 0 {
				launchedFromMacApp = true
			}
		}
	}
	args := extractGlobalFlags(cleanedArgs)
	sub, args := parseSubcommand(args)
	if launchedFromMacApp && sub == "" {
		sub = "tray"
		args = []string{"start", "--with-web", "--open-browser"}
	}
	// An explicit --config pointing at a file that isn't there is a usage
	// error, not a warning. It used to warn and continue with defaults, which
	// produced the worst possible failure: reads came from the DEFAULT config
	// while writes went to the typo'd path (configWritePath honors the flag),
	// so `panda nodes add --config node-b.yaml` with a typo listed node A's
	// peers and then wrote node B's edit into a brand-new file next to nothing.
	// Stopping here keeps one config in play. init is exempt: its --config is
	// the write target and must NOT exist yet.
	if cliConfigPath != "" && sub != "init" {
		if _, err := os.Stat(cliConfigPath); err != nil {
			loc := i18n.Detect()
			fatalMsg(i18n.Tf(loc, "cli.configMissing",
				"path", cliConfigPath, "err", err.Error(), "usual", config.ResolvePath("")))
		}
	}
	// Before any subcommand can look for an agent CLI: a launchd / systemd /
	// task-scheduler / shortcut launch inherits a minimal PATH, and the CLIs
	// live in per-user dirs it never contains. Augmenting only in the daemon
	// left `panda web` — the process that answers GET /api/agents for the
	// employee panel — probing the launcher's PATH, so an agent installed
	// after the shell was opened read as "not installed" everywhere. The call
	// is idempotent (executil guards against duplicates), so every entry point
	// can share it.
	executil.AugmentProcessPath()
	// A proxy exported by whatever launched this process outlives the client
	// that owned it: a desktop tunnel restarted on a new port, or a sandbox
	// sidecar whose session ended, leaves a loopback address nothing answers.
	// net/http caches that value for the process lifetime, so every model call
	// then dies in the proxy handshake ("connection refused") while the
	// endpoint itself is perfectly reachable — and editing config inside the
	// running process cannot fix it. Drop those values before any HTTP client
	// is built; daemon mode re-execs itself, so the child inherits the cleaned
	// environment and the fix survives a restart.
	if drops := security.SanitizeLocalProxyEnv(); len(drops) > 0 {
		for _, d := range drops {
			fmt.Fprintf(os.Stderr, "panda: dropped stale local proxy %s; continuing without it\n", d)
		}
		fmt.Fprintf(os.Stderr,
			"panda: the configured proxy was unreachable on loopback; set %s=1 to keep it anyway\n",
			security.KeepProxyEnv)
	}
	if sub != "" {
		dispatchSub(sub, args)
		return
	}
	// No subcommand: the interactive REPL is the product's front door;
	// the kernel is an explicit `panda daemon` away.
	runRepl(args)
}

// subcommandNames lists every accepted subcommand for typo suggestions and
// shell completion. The vocabulary itself lives in internal/nodecli — the one
// registry shared with the agent-facing command reference and with
// `panda help` — so a new subcommand is named once, not once per consumer.
// dispatch.go's switch stays the dispatcher (aliases share a case); a test
// parses it and fails a case the catalog does not cover.
func subcommandNames() []string {
	return nodecli.Names()
}

// looksLikeSubcommand reports whether a bare argv word could plausibly be a
// mistyped subcommand name: all-lowercase ASCII letters, digits, '-' and '_'.
// A token carrying anything else — CJK, uppercase, punctuation — can never be
// a typo of an all-lowercase command, so routing it to the error path would
// only ever insult a prompt.
func looksLikeSubcommand(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// bareInputIsAsk decides the default branch's fate for an unrecognized first
// word. Two or more real positional words read as a sentence (`fix the bug`)
// and go to ask; so does a single token that cannot spell a command (`你好`,
// `Deploy`, `don't`). A lone lowercase-ASCII word stays an error — typo
// country. Flag tokens and the values of ask's known value-flags don't count
// as words: `panda fix --project x` is a one-word line, not a phrase.
func bareInputIsAsk(sub string, rest []string) bool {
	if !looksLikeSubcommand(sub) {
		return true
	}
	skipNext := false
	for _, a := range rest {
		if skipNext {
			skipNext = false
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") && askValueFlags[name] {
				skipNext = true
			}
			continue
		}
		return true // a second bare word makes it a phrase
	}
	return false
}

// parseSubcommand returns the first bare word (the subcommand) plus the rest
// of argv. Global flags are already gone — extractGlobalFlags lifted them —
// so any leading dash tokens belong to the subcommand (`panda --watch
// queue`) and forward to its FlagSet, which either accepts them or errors,
// instead of being silently dropped here. A value flag before the subcommand
// cannot generally be resolved (its table belongs to the subcommand), so the
// REPL's own table is consulted — one definition, shared with runRepl.
func parseSubcommand(args []string) (string, []string) {
	var valueFlags map[string]bool
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") && a != "-" {
			if valueFlags == nil {
				// Built on first use: constructing the REPL flag set evaluates
				// its defaults (card discovery), which a flagless command need
				// not pay for.
				valueFlags = replValueFlagNames()
			}
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") && valueFlags[name] && i+1 < len(args) {
				i++ // the next token is this flag's value, not a subcommand
			}
			continue // flag token: belongs to the subcommand (or "--")
		}
		rest := append(append([]string{}, args[:i]...), args[i+1:]...)
		return a, rest
	}
	return "", args
}

func runDaemon(args []string) {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, fmt.Sprintf("path to config.yaml (default %s)", config.SystemConfigPath()))
	cardPath := fs.String("card", cardFlagDefault(), fmt.Sprintf("path to capabilities.yaml (default: discovered — ./capabilities.yaml, next to the resolved config, or %s)", systemCardPath()))
	debugAddr := fs.String("debug-addr", "", "serve net/http/pprof on this loopback address (e.g. 127.0.0.1:6060); empty disables it")
	fs.Parse(reorderFlags(fs, args))
	rejectExtraArgs(fs, "usage: panda daemon [--config F] [--card F] [--debug-addr HOST:PORT]")

	// Resolve the config path once, before anything persists through it. The
	// daemon is normally started without --config (that is how the auto-start
	// service runs it), and Load only resolves the path internally: the
	// shared-secret writer below still saw "", wrote its temp file into the
	// process working directory and failed the rename. The secret then lived
	// in memory only and changed on every restart.
	resolvedConfigPath := config.ResolvePath(*configPath)
	*configPath = resolvedConfigPath
	cfg, err := config.Load(resolvedConfigPath)
	if err != nil {
		fatal("load config", err)
	}
	if mig, merr := config.MigrateAutonomy(resolvedConfigPath); merr == nil && mig.Changed {
		fmt.Fprintf(os.Stderr, "panda: merged legacy autonomy model settings into one source; backup saved to %s\n", mig.BackupPath)
		if reloaded, lerr := config.Load(resolvedConfigPath); lerr == nil {
			cfg = reloaded
		}
	}
	effectiveIdentity := cfg.Node.EffectiveIdentity()
	identityLock, err := nodeidentity.Acquire(cfg.Node.Kind, effectiveIdentity)
	if err != nil {
		fatal("start node", err)
	}
	defer identityLock.Release()

	// PID file next to the database: `panda card` write commands read it to
	// SIGHUP this process into hot-reloading the card (see notifyDaemonReload
	// in cmd/panda/hotreload_unix.go). Written best-effort — without it the
	// CLI falls back to the restart hint, which is the pre-existing behavior.
	pidPath := filepath.Join(filepath.Dir(cfg.Storage.DBPath), "daemon.pid")
	if err := os.MkdirAll(filepath.Dir(pidPath), 0o700); err == nil {
		if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o600); err == nil {
			defer os.Remove(pidPath)
		}
	}

	// A foreground daemon's stdout is its operator's console: JSON lines are
	// the right shape for journald and wrong shape for eyes.
	log.SetupTTY(cfg.Log.Level, nil, stdoutIsTTY())
	logger := log.From(context.Background())

	// The pprof listener exists so a stalled node can report itself: heap,
	// goroutine and CPU profiles straight off the running daemon. Loopback
	// only, off unless asked — see debug.go.
	if *debugAddr != "" {
		if err := startDebugServer(*debugAddr); err != nil {
			fatal("daemon --debug-addr", err)
		}
	}

	db, err := openStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()

	// Load the capability card if configured. A node without a card is
	// still a valid participant for heartbeat testing, but Phase 0
	// requires one to route work.
	var card ledger.Card
	if *cardPath != "" {
		card, err = ledger.LoadCard(*cardPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				fatal("load capabilities", fmt.Errorf("%w — run `panda init` to create %s", err, *cardPath))
			}
			fatal("load capabilities", err)
		}
		// A card copied from another machine can declare commands this host
		// does not have (the shipped examples are POSIX-only). Advertising them
		// would win the native plan and fail at exec, so they go before the
		// card is ever registered or sent in a hello.
		if dropped := card.PruneUnavailableNative(); len(dropped) > 0 {
			logger.Warn("native abilities dropped: command not found on this host",
				"ids", strings.Join(dropped, ","))
		}
		// Same phantom-ability rule for docs/design/execution-and-defense.md actuators: a declared driver
		// that does not resolve would win the plan and fail at exec, so it
		// leaves the card before peers ever see it.
		if dropped := card.PruneUnavailableActuators(); len(dropped) > 0 {
			logger.Warn("actuators dropped: command not found on this host",
				"ids", strings.Join(dropped, ","))
		}
	}
	card.NodeKind = cfg.Node.Kind
	card.NodeIdentity = effectiveIdentity

	runtimeNodeID := core.RuntimeNodeID(cfg.Node.Name, cfg.Node.Kind, effectiveIdentity)
	// A stable id must not look ephemeral: scheduler.EphemeralBase strips ANY
	// trailing "-"+8hex, so a node named e.g. "build-deadbeef" would register
	// its row under the full name yet be recognized by peers as "build" —
	// IsSelfRow/SameRuntimeIdentity then alias it onto a different node.
	// Rejecting at startup beats aliasing silently at route time (D-collision).
	if base, ok := scheduler.EphemeralBase(runtimeNodeID); ok {
		fatal("node id", fmt.Errorf("%q ends in an ephemeral-style -8hex suffix; it would alias onto %q — rename the node", runtimeNodeID, base))
	}
	coreNode := core.NewCore(db, runtimeNodeID, card, schedulerTier(cfg.Node.ResourceClass), logger, cfg.Model)
	// This process holds the identity lock for its lifetime — the hello it
	// sends may claim edge authority so a borrowed sibling session holding
	// a peer conn yields when the real daemon redials.
	coreNode.SetEdgeAuthority(true)
	coreNode.SetRouterPolicy(cfg.Injection, cfg.Routing)
	// Sub-agent orchestration bounds (delegation: section): how wide a task
	// fans out, how many children run at once, how deep the tree grows.
	coreNode.SetDelegationLimits(cfg.Delegation)
	// The operator's own commands, bound to task lifecycle edges. Inert unless
	// hooks.enabled is set.
	coreNode.SetHooks(cfg.Hooks)
	// Extended-policy agent runs expose the node's MCP server to the
	// delegated agent CLI (work-dir .mcp.json); minimal policy ignores it.
	coreNode.SetAgentMCPPassthrough(cfg.MCP.Command)
	// The self-tools MCP server spawned from .mcp.json inherits the daemon's
	// --config choice; empty means its own default discovery.
	coreNode.SetSelfConfigPath(*configPath)
	// Self-evolution (opt-in): wire the patch-set manager so self-merge
	// review approvals run the pipeline in this process. The daemon is NOT
	// a one-shot — a merge apply re-execs it onto the new binary.
	if cfg.SelfEvolution.Enabled {
		coreNode.SetSelfEvolution(self.New(cfg.SelfEvolutionDir(), cfg.SelfEvolution.Repo, logger), false, cfg.SelfEvolution.Producers)
	}
	// Startup self-check: a self-built binary with no release
	// fallback on disk has no signed escape hatch — say so loudly once per
	// boot instead of letting the operator discover it mid-incident.
	if versionpkg.ProvenanceClass() == versionpkg.ProvenanceSelf {
		if fb := updater.ReleaseFallbackPath(); fb != "" {
			if _, err := os.Stat(fb); err != nil {
				logger.Warn("self-built binary with no release fallback",
					"want", fb, "fix", "apply any official release once, or run `panda update`")
			}
		}
	}
	// Supervision (上级完成度判定): judge agent results against the task's
	// success criteria and re-delegate work that isn't complete. A model-less
	// node skips this — agent tasks finish in one shot as before.
	coreNode.AttachSupervisor(cfg.Model)
	// "在哪里启动哪里就是项目空间" — a daemon launched inside a workspace
	// directory (a VCS root or a manifest-bearing dir) adopts it as the
	// project space: WorkPath becomes the launch dir, a project row is bound
	// to it, and every harness the daemon schedules runs inside the project.
	// An explicit operator choice always wins — OPENPANDA_WORK_PATH or a
	// configured storage.work_path outranks the launch directory.
	workPathExplicit := os.Getenv("OPENPANDA_WORK_PATH") != ""
	if !workPathExplicit && cfg.Storage.WorkPath != "" {
		// A configured path is explicit — unless it is exactly the default
		// UserDataDir (what config.Load materializes when the file never set
		// one). On a UserDataDir failure err on the explicit side: a
		// configured path must never be overridden by the launch directory.
		ud, uerr := config.UserDataDir()
		workPathExplicit = uerr != nil ||
			filepath.Clean(cfg.Storage.WorkPath) != filepath.Clean(ud)
	}
	if !workPathExplicit {
		// Only the unambiguous marker set may drive an unattended daemon's
		// adoption: a Makefile/requirements.txt in a stray directory means
		// "project" at a prompt, not a reason to relocate the node's work
		// space. Interactive entry points (ask, repl) keep the wider set via
		// ambientProject → looksLikeWorkspace.
		//
		// The breadth rule gates the relocation itself, not just the project
		// row: $HOME carries ~/.claude on most developer machines, so it looks
		// like a workspace and would otherwise become the node's work path —
		// scratch under ~/.openpanda and a sandbox writable root the executor
		// refuses for a pinned task. Refusing here keeps the configured
		// data-dir layout, which is the state before adoption existed.
		if cwd, err := os.Getwd(); err == nil && cwd != "" && looksLikeWorkspaceStrong(cwd) {
			if abs, aerr := filepath.Abs(cwd); aerr == nil {
				if verr := projectstore.ValidateWorkDir(abs); verr != nil {
					logger.Warn("not adopting the launch directory as the work path",
						"dir", abs, "reason", verr)
				} else {
					cfg.Storage.WorkPath = abs
					if adopted := adoptWorkspaceProject(projectstore.NewStore(db), abs); adopted != "" {
						logger.Info("workspace adopted", "dir", abs, "project", adopted)
					}
				}
			}
		}
	}
	// The work dir travels to adapter subprocesses as their cwd (via the
	// sandbox and the adapter request's CWD field), so it must be absolute —
	// a relative path would resolve against the TASK dir inside the adapter
	// and make python's subprocess.run fail instantly.
	if absWork, err := filepath.Abs(cfg.Storage.WorkPath); err == nil {
		coreNode.SetWorkDir(absWork)
		// A work root that is not the node's own data dir is a user-visible
		// workspace (an adopted launch dir, or an explicit work_path): keep
		// panda's runtime scratch — per-task dirs, plan stages, landed remote
		// project copies — inside one hidden .openpanda directory there, the
		// same convention session worktrees already use, rather than tasks/,
		// plans/ and projects/ appearing in the user's tree. Under the
		// default data dir they stay at the top level beside the database.
		if sr := cfg.ScratchRoot(); sr != "" {
			coreNode.SetScratchRoot(sr)
			// The workspace will host .openpanda scratch — keep it out of
			// `git status` via .git/info/exclude so the daemon never dirties
			// the user's checkout nor edits their .gitignore. A non-repo
			// work_path skips silently.
			excludePandaDir(absWork)
		}
	} else {
		coreNode.SetWorkDir(cfg.Storage.WorkPath)
	}
	coreNode.SetHostStatePaths(cfg.HostStatePaths())
	// The node's own config and card are never artifact content: a tree that
	// happens to contain them (a project rooted at the daemon dir, a dev node
	// running work_path="." in its checkout) must not ship the mesh secret
	// or the card to whoever asked for the pack. Config snapshots sit beside
	// the file and carry the same secrets; the glob covers the ones written
	// after this call.
	coreNode.SetPackProtectedPaths([]string{
		*configPath,
		*configPath + config.ConfigSnapshotMark + "*",
		*cardPath,
	})
	// OS sandbox (sandbox.*): the environment filter always applies; when a
	// mode is configured, every spawned native command and adapter runs under
	// the platform's deny-default confinement on top. The node's own
	// bookkeeping — database dir, memory stores, artifact pool, the config
	// and card files — is write-protected at the sandbox layer too, so a
	// confused task cannot corrupt the very state the drift detector and
	// audit chain verify. cfg.HostStatePaths is NOT reused verbatim: it also
	// lists workPath/.claude, the agent's own project config, and denying
	// that would break the CLI's settings writes mid-run. The deny list is
	// shared with the embedded engine via commander.ProtectedPaths.
	if mode := cfg.Sandbox.NormalizedMode(); mode != "off" {
		protected := commander.ProtectedPaths(cfg, *configPath, *cardPath)
		secrets := commander.SecretReadDenyPaths(cfg, *configPath, *cardPath)
		if backend := commander.SetSandboxConfig(cfg.Sandbox, protected, secrets); backend == "" {
			logger.Warn("sandbox mode configured but no backend on this platform",
				"mode", mode)
		} else {
			logger.Info("subprocess sandbox enabled", "mode", mode, "backend", backend)
		}
	}
	// Whichever process owns the node row needs a mesh secret; the bootstrap
	// (and its lost-credential guard) is shared with `panda web`.
	ensureSharedSecret(cfg, db, runtimeNodeID, *configPath, logger)
	coreNode.SetSharedSecret(cfg.Network.SharedSecret)
	coreNode.SetAllowCleartext(cfg.Network.AllowCleartext)
	coreNode.SetCleartextAllowlist(cfg.Network.AllowCleartextFor)
	coreNode.SetTrustConfig(cfg.Network.Trust)
	coreNode.SetPeerTrustHints(cfg.Network.PeerTrustHints())
	coreNode.SetReputationEnabled(cfg.Routing.Reputation)
	// Cross-network policy (network.bootstrap_edges / auto_punch / transit /
	// rendezvous + the trust.relay tables): installed here so a node started
	// without it runs the documented defaults rather than an unconfigured
	// zero policy.
	coreNode.SetNetworkPolicy(cfg.Network)
	// The artifact pool is the data plane: a stage's packed output, named by its
	// hash, that a later stage on another node pulls over the bus. Without it a
	// delegated task can only carry a path, which means nothing on the node that
	// receives it.
	artifactStore := artifact.NewStore(cfg.Storage.ArtifactPath, cfg.Storage.ArtifactExtraPaths...)
	artifactStore.SetMaxBytes(cfg.Storage.ArtifactMaxBytes)
	artifactStore.SetMinFreeBytes(cfg.Storage.ArtifactMinFreeBytes)
	coreNode.SetArtifactStore(artifactStore)
	coreNode.SetLimits(cfg.Network.MaxConnections, cfg.Network.MaxConnectionsPerIP)
	coreNode.SetRetentionDays(cfg.Storage.EffectiveTaskRetentionDays())
	// DTN contact plan (network.contacts): the scheduled windows custody
	// routing plans around. A malformed window fails startup outright —
	// silently dropping it would strand bundles the operator scheduled.
	if len(cfg.Network.Contacts) > 0 {
		plan := make([]ledger.Contact, 0, len(cfg.Network.Contacts))
		for i, cc := range cfg.Network.Contacts {
			e, err := cc.Resolve()
			if err != nil {
				fatal("network.contacts", fmt.Errorf("entry %d: %w", i, err))
			}
			plan = append(plan, ledger.Contact{
				Peer: e.Peer, Start: e.Start, End: e.End, Period: e.Period, RateBps: e.RateBps,
			})
		}
		coreNode.SetContacts(plan)
	}
	// Execution timeouts (timeouts.*): the agent budget and the task lease. A
	// deep-learning stage runs far longer than a code edit, so both are operator
	// knobs; SetTimeouts also keeps the lease above the agent's hard limit.
	coreNode.SetTimeouts(cfg.Timeouts)
	coreNode.SetAcceptanceConfig(cfg.Execution.Acceptance)
	coreNode.SetMessageBudget(cfg.Messages.Budget)

	// Attach the memory layer (docs/memory-lifecycle.md): daily logging and
	// Vault/Consolidator wiring, plus skill progressive loading. Project memory
	// is no longer injected into agent prompts (A1); the injector instead
	// supplies the A3 project manifest for selective loading. Character caps
	// come from config memory.limits. Load failures degrade gracefully and are
	// logged by the core, not fatal here.
	limits := memoryLimits(cfg)
	hermes := memory.NewHermesWithLimits(cfg.Storage.MemoryPath, limits)
	projects := memory.NewProjectsWithLimits(cfg.Storage.ProjectsPath, limits)
	daily := memory.NewDaily(hermes.WarmDir())
	skillStore := skills.NewStore(skillsPathFor(cfg))
	_ = skillStore.EnsureBuiltins()
	coreNode.SetMemoryStores(
		memory.NewInjector(hermes, projects),
		daily,
		skillStore,
	)
	// The project plane: the daemon is the node that receives delegations, so it
	// needs both halves — the table (to find a project's tree) and the memory root
	// (to land a delegated project's memory in).
	coreNode.SetProjectStores(projectstore.NewStore(db), cfg.Storage.ProjectsPath)

	// Web Push lives in the webui sidecar (webui/cmd/panel), not the kernel;
	// the kernel stays headless. See webui/README.md.

	ctx, cancel := shutdownContext()
	defer cancel()

	// Hot reload (阶段 3): SIGHUP re-reads the capability card and rebroadcasts
	// it — the signal `panda card` write commands send after touching the file.
	// The same signal re-reads config.yaml's mutable network half (peers,
	// secret, cleartext policy): `nodes add`/`disconnect`/`pair` signal the
	// daemon after writing, so a peer change is live without a restart. A
	// separate channel, deliberately: folding SIGHUP into the NotifyContext
	// above would make it shut the daemon down, the exact opposite of intent.
	// On Windows the notification simply never fires (the OS does not deliver
	// the signal), so the CLI prints its restart hint instead.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	guard.Go(logger, "daemon: SIGHUP hot reload", cancel, func() {
		for range hup {
			if err := coreNode.ReloadCard(context.Background(), *cardPath); err != nil {
				logger.Warn("reload card on SIGHUP", "err", err)
			}
			reloaded, err := config.Load(*configPath)
			if err != nil {
				logger.Warn("reload config on SIGHUP", "err", err)
				continue
			}
			if err := coreNode.ApplyRuntimeConfig(reloaded.RuntimeConfig()); err != nil {
				logger.Warn("reload model on SIGHUP", "code", "apply_failed")
			}
			coreNode.ApplyNetworkConfig(ctx, reloaded.Network)
		}
	})

	// File observation is the cross-platform path (including Windows) and
	// acknowledges the revision in the shared store for settings diagnostics.
	modelWatcher := configsync.NewRuntime(db, *configPath, "daemon", coreNode.RuntimeConfig, coreNode.ApplyRuntimeConfig)
	coreNode.SetModelRefresh(modelWatcher.Sync)
	guard.Go(logger, "daemon: model config sync", cancel, func() { modelWatcher.Run(ctx) })

	// The same file-observation duty for network.peers. SIGHUP covers
	// `nodes add`, but the web console has no PID to signal: it writes the
	// file and applies the change to its own process only. Without this the
	// daemon — the process that actually runs dispatch and the outbox flush —
	// keeps the peer list it booted with, and a task pinned to a peer added
	// later parks with no track to reach it.
	guard.Go(logger, "daemon: network config sync", cancel, func() {
		runNetworkSync(ctx, logger, *configPath, coreNode, cfg.Network)
	})

	// Task recovery FIRST, then the queue scheduler: the order is
	// load-bearing (see recoverThenStartQueue).
	flow := taskflow.New(db, cfg.Storage.DBPath)
	flow.ConfigureExecution(coreNode, taskflow.AutomationOptions{
		Model: func() taskflow.AuxiliaryModel {
			if client := coreNode.BusinessModel(); client != nil {
				return client
			}
			return nil
		},
		PrivateMemory: func() ([]string, error) { m, err := hermes.LoadMemory(); return m.Entries, err },
		ProjectMemory: func(name string) ([]string, error) { m, err := projects.Load(name); return m.Entries, err },
	})
	if err := recoverThenStartQueue(ctx, logger, coreNode, flow.Start); err != nil {
		fatal("recover business runtime", err)
	}
	defer func() { cancel(); _ = flow.Wait(context.Background()) }()

	// Inbound events (intake.*): the webhook listener starts after the queue,
	// because an admitted event is immediately queued and must not wait for a
	// scheduler that is still recovering. Inert unless enabled.
	startIntake(ctx, logger, coreNode, cfg.Intake)
	if chGW := startChannels(ctx, logger, coreNode, db, cfg); chGW != nil {
		coreNode.TaskStore().SetOnReview(func(tk core.Task) {
			nctx, ncancel := context.WithTimeout(ctx, 15*time.Second)
			defer ncancel()
			_ = chGW.PushApproval(nctx, channel.ApprovalRequest{
				TaskID:   tk.TaskID,
				Title:    tk.Title,
				Summary:  tk.Intent,
				NodeName: cfg.Node.Name,
			})
		})
	}

	// Dream consolidation (docs/memory-lifecycle.md): Consolidator.Sweep promotes
	// eligible episodic events into curated Vault entries in the background —
	// only while the node is idle, at most once per day.
	// The same tick also enforces the daily-log retention windows (A4: the
	// production wiring of daily.Prune, once per day, independently of the
	// consolidation cadence). Promotions land in the audit log (EvMemoryPromotion)
	// so the Web console can show — and correct or delete — what was memorized.
	vaultRoot := filepath.Join(filepath.Dir(cfg.Storage.MemoryPath), "vault")
	vault := memory.NewVault(vaultRoot)
	autonomy := newAutonomyRuntime(cfg, db, coreNode, resolvedConfigPath)
	coreNode.SetPostTaskDistillAllowed(func() bool { return autonomy.gate.Allow("dream") })
	consolidator := memory.NewConsolidator(db, vault, memory.NewLazyCompleter(func() memory.PromptCompleter { return autonomy.router().PurposeClient("dream") }), "consolidator")
	embEP, embMod := strings.TrimSpace(cfg.Assistant.EmbeddingEndpoint), strings.TrimSpace(cfg.Assistant.EmbeddingModel)
	if poolEP, poolMod := cfg.Assistant.Autonomy.ResolveEmbeddingPool(cfg.Models); poolEP != "" && poolMod != "" {
		embEP, embMod = poolEP, poolMod
	}
	if embEP != "" {
		if emb, err := memory.NewLocalHTTPEmbedder(embEP, embMod); err == nil {
			memory.SetDefaultEmbedder(emb)
			consolidator.WithEmbedder(emb)
		}
	}
	unresolved := memory.NewUnresolvedStore(cfg.Storage.MemoryPath).WithIndex(memory.NewLongTermStore(db))
	consolidator.WithUnresolved(unresolved)

	// Autonomous work: every model call it makes goes through the router, so
	// the schedule's hours, budgets and egress accounting cannot be bypassed.

	if cfg.Assistant.Autonomy.Enabled {
		for _, slot := range cfg.Assistant.Autonomy.Slots {
			if _, _, ok := autonomy.router().For(slot.Purpose); !ok {
				logger.Info("autonomous slot is not available right now", "purpose", slot.Purpose)
			}
		}
		logger.Info("autonomous work schedule loaded", "slots", len(cfg.Assistant.Autonomy.Slots))
	}
	audit := security.NewAudit(db)
	entry.SetDefaultEgressPolicy(security.NewEgressPolicy(db, audit))
	// P2-9: the consolidation audit records carry the same attestation as the
	// kernel's. Install the signer before the scheduler goroutine starts —
	// an unsigned row written between goroutine launch and signing would
	// fail VerifyChain's "no unsigned rows after signed" rule.
	if pub, priv, ok := core.LoadNodeKey(db); ok {
		audit.SetSigner(pub, priv)
	}
	journalRoot := filepath.Join(filepath.Dir(cfg.Storage.DBPath), "journal")
	consolidator.WithJournal(memory.NewJournalStore(journalRoot).WithRetention(cfg.Journal.Retention))
	dreamSched := memory.NewScheduler(
		consolidator,
		memory.NewDreamDiary(filepath.Join(vaultRoot, "DREAMS.md")),
		func() bool { return coreNode.Idle(ctx) },
		5*time.Minute,
	).WithDaily(daily).WithProjects(projects)
	dreamSched.OnError = func(err error) { logger.Warn("dreaming sweep", "err", err) }

	// Presence Collider & Single-Brain Lease Watchdog (v0.2.0):
	// continuous heartbeat + cross-subnet memory/vault sync loop (30s tick) + background
	// SensoryRunner (WorkspaceWatcher + WebWatcher + read-only IMAP + ICS + TTL GC).
	brainCfg := brainLoopConfigFor(cfg)
	coreNode.SetVaultSyncConfig(brainCfg.VaultRoot, brainCfg.VaultMounts)
	brainMgr := core.NewBrainLeaseManager(db)
	// The role decides who may write the event chain: the primary appends, a
	// replica queues its episodic writes in the outbox. Until a lease exists
	// this node is the primary of its own database.
	var primary atomic.Bool
	primary.Store(true)
	if lease, initialized, lerr := brainMgr.Status(ctx); lerr == nil && initialized {
		primary.Store(lease.OwnerNode == cfg.Node.Name)
	}
	memory.SetDefaultPrimaryFunc(primary.Load)
	brainCfg.OnRoleChange = func(isPrimary bool, epoch int64) {
		primary.Store(isPrimary)
		if isPrimary {
			logger.Info("brain lease active", "owner", cfg.Node.Name, "epoch", epoch)
		} else {
			logger.Warn("brain lease demoted to read-only replica", "node", cfg.Node.Name, "epoch", epoch)
		}
	}
	guard.Go(logger, "daemon: single-brain lease watchdog", nil, func() {
		brainMgr.RunLeaseLoop(ctx, brainCfg)
	})
	budgets := proactive.NewBudgetManager(db)
	var sensoryBrowser work.BrowserDriver
	if ego, err := work.NewEgoDriver(""); err == nil {
		sensoryBrowser = ego
	}
	tempoGate := autonomy.gate
	// The dream sweep is a model-backed background entry like any other: at
	// tempo=off it must not run at all, so the consolidator and the post-dream
	// collider make zero LLM calls. Retention pruning and pending-receipt
	// repair stay ungated — neither calls a model.
	dreamSched.WithTempoAllow(tempoGate.Allow)
	sensoryCfg := sensoryRunnerConfigFor(cfg, nil, sensoryBrowser)
	sensoryCfg.ExtraSource = tsyncSignalSource(db)
	sensoryCfg.ResolveRouter = autonomy.router
	sensoryCfg.Primary = primary.Load
	sensoryCfg.MinSweepInterval = 90 * time.Second
	sensoryCfg.ResolveSweepInterval = func() time.Duration { return autonomy.current().SweepInterval() }
	sensory := proactive.NewSensoryRunner(db, sensoryCfg).WithTempoGate(tempoGate)
	guard.Go(logger, "daemon: sensory proactive runner", cancel, func() { sensory.Run(ctx, 2*time.Minute) })

	daemonSessions := sessions.NewStore(filepath.Join(filepath.Dir(cfg.Storage.DBPath), "sessions"))
	// A reminder the user read on another device must stop showing as new
	// here, so the mesh receipt clears this node's partner badge too.
	coreNode.SetPartnerReadHook(func(_ context.Context, keys []string) {
		if err := daemonSessions.MarkPartnerKeysRead(keys); err != nil {
			logger.Warn("apply partner read receipt", "err", err)
		}
	})
	// Ensure a zero-token capability-derived bio is persisted on first run
	// (never overwriting user edits).
	coreNode.EnsureInitialBio(ctx)
	var innerEmbedder memory.Embedder
	if sensoryCfg.EmbeddingEndpoint != "" {
		if emb, eerr := memory.NewLocalHTTPEmbedder(sensoryCfg.EmbeddingEndpoint, sensoryCfg.EmbeddingModel); eerr == nil {
			innerEmbedder = emb
		}
	}
	innerMind := proactive.NewInnerMindRunner(db, proactive.InnerMindRunnerConfig{
		DraftExecutor: autonomy.executor, CuriosityFetcher: sensory.CuriosityNote,
		Locale: cfg.UI.Locale, Sessions: daemonSessions,
		NodeID:   runtimeNodeID,
		Primary:  primary.Load,
		Embedder: innerEmbedder,
		ExternalSignals: func(sctx context.Context, _ time.Time) []proactive.ExternalSignal {
			if sig, ok := proactive.FetchLocalWeather(sctx, nil, ""); ok {
				return []proactive.ExternalSignal{sig}
			}
			return nil
		},
		IsMeshPeer: func(sctx context.Context, peerID string) bool {
			return core.ResolvePeerTrust(sctx, db, peerID, cfg.Network.PeerTrustHints()) == trust.Mesh
		},
		JournalRoot:       journalRoot,
		JournalRetention:  cfg.Journal.Retention,
		ResolveAutonomy:   autonomy.current,
		ResolveRouter:     autonomy.router,
		LatestIMAPSignals: sensory.LatestIMAPSignals,
		OnProactiveTurn: func(_ context.Context, sess *sessions.Session, turn sessions.Turn) {
			logger.Info("daemon: proactive partner message sent", "key", turn.IdempotencyKey, "source", turn.SourceName)
			notifyProactiveTurn(sess, turn)
		},
	}).WithTempoGate(tempoGate)
	guard.Go(logger, "daemon: inner mind proactive runner", cancel, func() { innerMind.Run(ctx, 2*time.Minute) })

	// Drain P2P social/sync relay requests queued by borrowed `panda web` or
	// sidecar processes over this daemon's live AEAD mesh connections.
	guard.Go(logger, "daemon: mesh relay drain", cancel, func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				coreNode.DrainMeshRelayOnce(ctx)
			}
		}
	})

	colliderModel := memory.NewLLMColliderModel(func() memory.PromptCompleter { return autonomy.router().PurposeClient("collision") })
	collider := memory.NewCollider(db, unresolved, colliderModel, memory.ColliderOptions{})
	dreamSched.OnDream = func(rep memory.ConsolidationReport) {
		for _, key := range rep.Promoted {
			if err := audit.Record(ctx, security.Entry{
				Who:    cfg.Node.Name,
				What:   core.EvMemoryPromotion,
				Target: key,
				Result: "ok",
				Detail: "consolidation",
			}); err != nil {
				logger.Warn("record memory promotion", "err", err)
			}
		}
		if !tempoGate.Allow("collision") {
			logger.Info("collider skipped by tempo gate", "tempo", autonomy.current().EffectiveTempo())
			return
		}
		if err := budgets.CanSpend(ctx, proactive.BucketOrganize, 600); err != nil {
			logger.Info("collider skipped by organize budget/429 guard", "reason", err)
			return
		}
		// Wire IdeaQualityGate feedback threshold back into Collider.
		if thr := proactive.NewIdeaQualityGate(db).CurrentExpressionThreshold(ctx); thr > 0 {
			collider.SetMinConfidence(thr)
		}
		frags := memory.RecentEventFragments(db, time.Now(), 3, 24)
		// Feed autonomous curiosity thread notes into the cross-domain collider.
		if cNotes, cerr := proactive.NewCuriosityStore(db).ListActive(ctx); cerr == nil {
			if len(cNotes) > 6 {
				cNotes = cNotes[:6]
			}
			for _, cn := range cNotes {
				if strings.TrimSpace(cn.Notes) != "" {
					frags = append(frags, fmt.Sprintf("[curiosity:%s] %s", cn.Topic, cn.Notes))
				}
			}
		}
		if len(frags) == 0 {
			return
		}
		cctx, ccancel := context.WithTimeout(ctx, 45*time.Second)
		defer ccancel()
		prop, spoke, err := collider.RunWindow(cctx, frags)
		if err != nil {
			logger.Warn("collider window", "err", err)
			return
		}

		if spoke && prop != nil {
			logger.Info("collider proposal created", "id", prop.ProposalID, "confidence", prop.Confidence)
			// Surface spoken collider insights into the Proactive Inbox so the
			// IdeaQualityGate rating loop can evaluate them in the UI.
			_, _ = proactive.NewLoopStore(db).CreateCard(cctx, proactive.ProactiveCard{
				CardID:  "col-" + prop.ProposalID,
				Kind:    "collider",
				Title:   "Cross-domain insight",
				Summary: prop.InsightMD,
				WhyJSON: fmt.Sprintf(`{"source":"collider","proposal_id":%q,"unresolved_id":%q,"confidence":%.2f,"trigger":%q}`,
					prop.ProposalID, prop.UnresolvedID, prop.Confidence, prop.TriggerFragment),
			})
		}
	}
	guard.Go(logger, "daemon: dream scheduler", cancel, func() { dreamSched.Run(ctx) })
	discovery := proactive.DiscoveryRunner{DB: db, Unresolved: unresolved, Router: autonomy.router, Executor: autonomy.executor, Gate: tempoGate, Primary: primary.Load}
	guard.Go(logger, "daemon: autonomous planning", cancel, func() {
		ticker := time.NewTicker(2 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := discovery.RunOnce(ctx); err != nil && !errors.Is(err, proactive.ErrTempoOff) {
					logger.Warn("autonomous proposal", "err", err)
				}
			}
		}
	})

	// Reminders (design P1-28): claim due reminders in the background and
	// log them. The web panel runs its own scanner with Web Push + SSE
	// delivery; ClaimDue's atomic claim keeps the two from double-firing.
	reminderScan := reminders.NewScanner(
		reminders.NewStore(db),
		15*time.Second,
		func(r reminders.Reminder) {
			logger.Info("reminder due", "id", r.ID, "message", r.Message,
				"due", time.Unix(r.DueAt, 0).Format(time.RFC3339))
		},
		logger,
	)
	guard.Go(logger, "daemon: reminder scanner", cancel, func() { reminderScan.Run(ctx) })

	// Self-update notices (v0.0.4 follow-up #5): the headless daemon
	// cannot apply updates itself — there is no console to consent
	// from — but it still checks periodically and logs a notice, so an
	// operator reading the daemon log learns a release is waiting
	// instead of discovering it on the next web visit.
	updateNotice := updater.New(updateEnvOptions(updater.Options{
		Current:         version,
		CurrentCodename: versionpkg.Codename,
		Logger:          logger,
		Idle:            func(ctx context.Context) bool { return coreNode.Idle(ctx) },
		OnAvailable: func(v, codename string) {
			disp := "v" + v
			if codename != "" {
				disp += " " + codename
			}
			logger.Info("update available",
				"version", disp,
				"hint", "open the web console (System → Updates) to review the changelog and apply")
		},
	}))
	updateNotice.StartAutoCheck(ctx, 6*time.Hour)

	// Phase-4 coexistence (docs/design/self-evolution.md): after an official update landed and
	// the daemon restarted onto it, carry queued patch sets forward onto the
	// repo's new HEAD — a conflict marks the set and the release binary stays
	// in charge. Runs once per boot; a no-op when nothing is queued.
	if cfg.SelfEvolution.Enabled && cfg.SelfEvolution.RebaseOnUpdate {
		guard.Go(logger, "self: rebase sweep", nil, func() { coreNode.SelfRebaseSweep(ctx) })
	}

	if err := coreNode.Register(ctx); err != nil {
		fatal("register node", err)
	}
	// Materialize the Ed25519 identity now: a peerless node otherwise only
	// generates it on first hello, leaving its own `panda nodes` fingerprint
	// blank — the very value an operator compares a discovered peer against.
	coreNode.EnsureNodeKey()
	guard.Go(logger, "daemon: heartbeat", cancel, func() { coreNode.RunHeartbeat(ctx) })
	guard.Go(logger, "daemon: monitor", cancel, func() { coreNode.RunMonitor(ctx) })

	// Farsky datagram plane (UDP + NAT punching). "" follows listen_addr's
	// port but binds the wildcard interface: every datagram is AEAD-sealed or
	// HMAC-signed, so an any-interface bind exposes nothing the LAN could not
	// already see — and it is what makes a default loopback-WS node punchable
	// without extra config. "off" disables the socket outright. Started before
	// the peer loops so a "punch:<id>" entry finds the plane already up.
	if udpAddr := cfg.Network.UDPListen; udpAddr != "off" {
		if udpAddr == "" {
			if _, port, err := net.SplitHostPort(cfg.Network.ListenAddr); err == nil {
				udpAddr = ":" + port
			}
		}
		if udpAddr != "" {
			if err := coreNode.ListenUDP(ctx, udpAddr, cfg.Network.STUNServers); err != nil {
				logger.Warn("udp: datagram plane failed to start", "addr", udpAddr, "err", err)
			}
		}
	}

	// LAN discovery: unauthenticated broadcast beacons feeding a pending-join
	// list — the "see a device, then pair it" half of Track 1. Default binds
	// :7837; "off" silences both directions. Datagrams carry no credentials,
	// so the socket neither proves nor admits anything.
	if cfg.Network.DiscoveryAddr != "off" {
		guard.Go(logger, "daemon: discovery", cancel, func() {
			coreNode.RunDiscovery(ctx, cfg.Network.DiscoveryAddrOrDefault(), cfg.Network.ListenAddr, cfg.Network.DiscoveryAutoDial)
		})
	}

	// Configured peer edges: one keepalive goroutine per address, owned by
	// the core so a config reload (SIGHUP or `nodes add`) can re-sync the
	// set without a restart — ws:// / wss:// entries get the dial loop,
	// "punch:<id>" entries get the NAT-pinhole loop.
	// Pairing join hook: when an interactive pair_hello session is
	// confirmed, the initiator's address joins the dial list and applies
	// hot — persisting so the pairing survives restarts exactly like a
	// `nodes add` would have.
	coreNode.SetPairJoinHook(func(peerAddr string) error {
		fresh, err := config.Load(*configPath)
		if err != nil {
			return err
		}
		peers := fresh.Network.Peers
		if !slices.ContainsFunc(peers, func(p config.PeerEntry) bool { return p.Addr == peerAddr }) {
			peers = append(peers, config.PeerEntry{Addr: peerAddr})
		}
		// Secret deliberately omitted: when it arrives via
		// OPENPANDA_SHARED_SECRET, Load() injects it into the struct — and
		// writing the struct back to disk would leak the env-provided
		// material into config.yaml. The hook only needs to persist the
		// peer edge; the secret lives in memory for ApplyNetworkConfig.
		if err := config.UpdateNetworkSection(configWritePath(*configPath), config.NetworkConfig{
			Peers: peers,
		}); err != nil {
			return err
		}
		// Apply the WHOLE freshly-loaded network section, not a hand-built
		// literal: NetworkConfig's cross-net fields (bootstrap_edges,
		// auto_punch, transit, rendezvous) default to false/zero when
		// omitted, and SetNetworkPolicy would silently switch the mesh into
		// manual mode after every pairing. Only the peer list is new here.
		live := fresh.Network
		live.Peers = peers
		coreNode.ApplyNetworkConfig(ctx, live)
		return nil
	})

	coreNode.SyncPeers(ctx, cfg.Network.PeerAddrs())

	logger.Info("panda core started",
		"version", version,
		"node", cfg.Node.Name,
		"node_kind", cfg.Node.Kind,
		"resource_class", cfg.Node.ResourceClass,
		"card", *cardPath,
		"listen", cfg.Network.ListenAddr,
		"db", cfg.Storage.DBPath,
		// Compare with the peer's startup line when hellos are refused: an
		// unequal fingerprint is a shared_secret mismatch, not a network fault.
		"secret_fp", coreNode.SecretFingerprint(),
	)

	// The kernel runs headless: the legacy PWA panel is an optional sidecar
	// (webui/cmd/panel), never mounted here. See webui/README.md.

	serveErr := make(chan error, 1)
	// Fail-closed transport auth (docs/protocol.md): without a shared secret no
	// peer can authenticate, so the WebSocket listener is not started at all —
	// the node runs local-only rather than accepting unauthenticated peers.
	// Reached only when the generation+persist above also failed.
	if cfg.Network.SharedSecret == "" {
		logger.Warn("websocket disabled: network.shared_secret is not set and could not be generated (refusing to accept unauthenticated peers)")
	} else {
		guard.Go(logger, "daemon: websocket listener", cancel, func() {
			// A bind failure here is usually a custody dispute, not a dead end:
			// a same-identity engine that claimed the node row while this
			// daemon was down holds the socket until it exits or demotes
			// itself. Dying instantly would hand the box to the stray, so the
			// loop waits — but only for websocketBindGrace. After that the
			// address is not coming free (a different program owns it, or the
			// port is privileged), and a daemon that never binds must exit
			// non-zero instead of logging "core started" and retrying forever
			// while a supervisor reads it as healthy.
			deadline := time.Now().Add(websocketBindGrace)
			for attempt := 1; ; attempt++ {
				err := coreNode.Listen(ctx, cfg.Network.ListenAddr)
				if err == nil || ctx.Err() != nil {
					serveErr <- err
					return
				}
				if time.Now().After(deadline) {
					serveErr <- fmt.Errorf("listen %s after %d attempts over %s: %w",
						cfg.Network.ListenAddr, attempt, websocketBindGrace, err)
					return
				}
				logger.Warn("websocket listen failed, retrying",
					"err", err, "attempt", attempt, "give_up_in", time.Until(deadline).Round(time.Second).String())
				select {
				case <-ctx.Done():
					serveErr <- nil
					return
				case <-time.After(5 * time.Second):
				}
			}
		})
	}

	select {
	case <-ctx.Done():
		logger.Info("panda core shutting down")
		// ctx is already cancelled here, so Shutdown gets its own deadline:
		// draining in-flight work with a dead context would abort it instantly.
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
		coreNode.Shutdown(shutdownCtx)
		shutdownCancel()
	case err := <-serveErr:
		if err != nil {
			fatal("websocket server", err)
		}
	}
}

// hasMeshHistory reports whether this node's directory ever held a remote
// node — the signal that an empty shared_secret is a lost credential, not a
// first run. The self row is excluded because Register writes it on every
// boot regardless of mesh membership.
func hasMeshHistory(db *sql.DB, selfID string) bool {
	var n int
	if err := db.QueryRow(
		`SELECT COUNT(1) FROM employee_cache WHERE id != ?`, selfID).Scan(&n); err != nil {
		return false // can't prove history — stay on the first-run path
	}
	return n > 0
}

// schedulerTier maps a resource class to the DCPS-style scheduler tier used
// in priority scoring. Root scheduler = 10, sub-scheduler = 5, worker = 1.
func schedulerTier(resourceClass string) int {
	switch resourceClass {
	case "Full":
		return 10
	case "Standard":
		return 5
	default:
		return 1
	}
}

// memoryLimits maps the configured memory caps (config memory.limits) into
// the memory package's Limits, so the daemon, the REPL and `panda web` all
// enforce the same values; zero fields fall back inside the memory package.
func memoryLimits(cfg *config.Config) memory.Limits {
	return memory.Limits{
		User:    cfg.Memory.Limits.User,
		Memory:  cfg.Memory.Limits.Memory,
		Project: cfg.Memory.Limits.Project,
	}
}

// autonomyRuntime is what the daemon builds for autonomous work: the router
// every autonomous model call goes through, and the executor that carries a
// proposal out at the level it is allowed.
type autonomyRuntime struct {
	router   func() *proactive.ModelRouter
	current  func() config.AutonomyConfig
	gate     *proactive.TempoGate
	executor *proactive.Executor
}

// The execution watcher only reloads foreground settings. Resolve autonomy
// independently at sweep and model-call boundaries, including atomic YAML
// replacements by the web process. An unreadable schedule disables spending.
func newAutonomyRuntime(cfg *config.Config, db *sql.DB, coreNode *core.Core, path string) autonomyRuntime {
	// Stat-cache config.Load by file mtime+size so repeated gate.Allow() checks
	// do not re-parse config.yaml dozens of times per sweep while still picking
	// up atomic YAML writes from `panda web` immediately.
	var mu sync.Mutex
	var cached *config.Config
	var cachedMod time.Time
	var cachedSize int64
	var cachedOK bool
	load := func() *config.Config {
		mu.Lock()
		defer mu.Unlock()
		info, serr := os.Stat(path)
		if serr == nil && cachedOK && info.ModTime().Equal(cachedMod) && info.Size() == cachedSize {
			return cached
		}
		fresh, err := config.Load(path)
		if err != nil {
			// Fail closed: an unreadable config must not inherit the new light
			// default and keep spending. An explicit TempoOff keeps the gate
			// shut until the file is fixed.
			cachedOK = false
			return &config.Config{Assistant: config.AssistantConfig{Autonomy: config.AutonomyConfig{Tempo: config.TempoOff}}}
		}
		cached = fresh
		if serr == nil {
			cachedMod = info.ModTime()
			cachedSize = info.Size()
			cachedOK = true
		}
		return fresh
	}
	current := func() config.AutonomyConfig { return load().Assistant.Autonomy }
	gate := proactive.NewLiveTempoGate(current)
	return autonomyRuntime{
		current: current, gate: gate,
		router: func() *proactive.ModelRouter { return newAutonomyModelRouter(load(), db, coreNode).WithTempoGate(gate) },
		executor: proactive.NewExecutor(db, proactive.NewLoopStore(db),
			autonomySubmitter{core: coreNode, scratch: cfg.ScratchRoot()}, time.Now).
			WithSpeculativeRoot(filepath.Join(filepath.Dir(cfg.Storage.DBPath), "speculative")).
			WithLocale(cfg.UI.Locale).
			WithTempoGate(gate),
	}
}

// newAutonomyModelRouter builds the router autonomous work calls models
// through: one completer factory per registry row (by alias or model id) and
// the primary model as the fallback for slots that name none.
func newAutonomyModelRouter(cfg *config.Config, db *sql.DB, coreNode *core.Core) *proactive.ModelRouter {
	return proactive.NewModelRouter(db, cfg.Assistant.Autonomy, autonomyModels(cfg.Models), func() memory.PromptCompleter {
		if client := coreNode.BusinessModel(); client != nil {
			return client
		}
		return nil
	}, time.Now).WithFallbackLocalCheck(func() bool {
		// The work brief goes to the planning model and nowhere else, so a
		// slot that names no model may fall back only to a model on this
		// machine.
		return loopbackEndpoint(commander.EffectiveBaseURL(coreNode.ModelConfig()))
	})
}

// loopbackEndpoint reports whether a model endpoint runs on this machine.
func loopbackEndpoint(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}

// autonomySubmitter queues autonomous work on the existing task pipeline. A
// clean task in a project runs in an isolated copy of the project tree. A
// tainted task, or one with no project, runs in a private directory of its own
// instead, so nothing it does can reach the user's tree. The task's token
// quota is the proposal's estimate; it never carries the user's tier-2
// consent.
type autonomySubmitter struct {
	core    *core.Core
	scratch string
}

// EnforcesIsolation reports whether a task this node queues is really
// confined. Tainted autonomous work has no boundary other than the node's
// sandbox: without it an agent CLI runs with the user's own access and
// network, and the executor must not call that sandboxed.
func (s autonomySubmitter) EnforcesIsolation() bool {
	p := security.BasePolicy()
	return (p.Mode == security.ModeStandard || p.Mode == security.ModeStrict) && !p.AllowNetwork
}

func (s autonomySubmitter) SubmitAutonomous(ctx context.Context, spec proactive.TaskSpec) (string, error) {
	policy := map[string]any{
		"autonomous":      true,
		"tainted":         spec.Tainted,
		"allowed_actions": append([]string(nil), spec.AllowedActions...),
	}
	if spec.Tainted {
		// Tainted autonomous work is read-only with respect to the host: its
		// agent may only touch the private work directory, never the shared
		// tree or an external system. The action list is kept for the record;
		// the runtime guard still enforces it.
		policy["permission_mode"] = defense.ModePlan
	}
	policyJSON, _ := json.Marshal(policy)
	in := core.TaskInput{Title: spec.Title, Intent: spec.Prompt, SpecJSON: string(policyJSON)}
	if spec.Tainted || strings.TrimSpace(spec.Project) == "" {
		dir := filepath.Join(s.scratch, "autonomy", spec.ProposalID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		in.WorkDir = dir
	} else {
		in.Project = spec.Project
		in.Isolate = true
	}
	task, err := s.core.Enqueue(ctx, in, core.DefaultQueueSpec())
	if err != nil {
		return "", err
	}
	if spec.BudgetTokens > 0 {
		if err := s.core.TaskStore().SetTokenBudget(ctx, task.TaskID, spec.BudgetTokens); err != nil {
			return "", err
		}
	}
	return task.TaskID, nil
}

func fatal(step string, err error) {
	if jsonOutput {
		failJSON(1, step, err.Error())
	}
	failf(1, "panda: %s: %v\n", step, err)
}

// recoverThenStartQueue runs the daemon's two queue-related startup steps in
// the one order that keeps a recovered task alive.
//
// Task recovery normalizes the rows the previous process left behind (running
// → resumed/failed, dispatched → queued, submitted → queued). The queue
// scheduler then adopts queued work in policy order (drag seq → priority →
// FIFO) and hands each claim to a runner.
//
// The order is load-bearing. The scheduler's first pass claims a queued row
// (queued → dispatched) and hands it to a runner; if recovery ran afterwards,
// its dispatched → queued branch would move that very row back under the
// runner. The runner used to refuse a row that is not in a runnable state
// ("cannot run task in state queued") and the task died as failed — which is
// exactly the task recovery exists to save.
//
// Two things prevent that now. This order is the first: recovering before
// the scheduler starts means every row recovery touches is still untouched by
// this process. And the runner reclaims its own claim if recovery lands
// inside the claim→run window anyway (internal/core's ReclaimClaimed), so
// the invariant holds even if the two steps are reordered.
func recoverThenStartQueue(ctx context.Context, logger *slog.Logger, c *core.Core, barriers ...func(context.Context) error) error {
	if n, err := c.Recover(ctx); err != nil {
		return fmt.Errorf("task recovery failed: %w", err)
	} else if n > 0 {
		logger.Info("recovered tasks from previous run", "count", n)
	}
	for _, barrier := range barriers {
		if err := barrier(ctx); err != nil {
			return err
		}
	}
	// StartQueueScheduler spawns its loop internally; a panic there still
	// crashes the process (internal/core is not wrapped here by design).
	c.StartQueueScheduler(ctx)
	return nil
}

// fatalMsg is fatal for a rejected argument rather than a failed operation:
// there is no wrapped error to print, only the sentence that tells the user what
// to type instead. Exit 2 is the usage code the flag parser and the unknown-
// subcommand path already use, so a script can tell "you asked wrong" (2) from
// "it went wrong" (1).
func fatalMsg(msg string) {
	fail(2, "panda: "+msg)
}

// printVersion implements `panda version [--json]`. The JSON form reports the
// schema ceiling (storage.LatestVersion) alongside the build version — the
// self-updater probes a staged binary with it before swapping, so a release
// that cannot open the current database is refused instead of installed.
// --json is a global flag (extractGlobalFlags strips it into jsonOutput
// before args reach here), so the check reads the global, not args.
func printVersion(_ []string) {
	if jsonOutput {
		info := map[string]any{
			"version":    versionpkg.Version,
			"codename":   versionpkg.Codename,
			"schema":     storage.LatestVersion(),
			"provenance": versionpkg.ProvenanceClass(),
		}
		// db_schema lets a probe (self-updater, install.sh) learn the data
		// directory's current schema from this binary alone — the value that
		// decides whether a staged downgrade would still open the store.
		// Best-effort: absent when the config/DB is unreadable or absent.
		if floor, err := currentSchemaFloor(); err == nil {
			info["db_schema"] = floor
		}
		emitJSON(info)
		return
	}
	line := versionpkg.Display()
	// A build from a channel other than release says so in the human line —
	// an operator must be able to tell a self-evolution binary apart at a
	// glance (release and unsigned dev need no mark: they are the ordinary
	// cases).
	if p := versionpkg.ProvenanceClass(); p != versionpkg.ProvenanceRelease && p != versionpkg.ProvenanceUnsigned {
		line += " (" + p + ")"
	}
	fmt.Printf("panda %s\n", line)
}

// printUsage lists the subcommands as a grouped command tree — `panda help`
// should orient a first-time user, not just enumerate words. Every line goes
// through styleHelpLine, which tints headings and the typeable part of each
// entry (see ui.go); on a non-colour stream it is the same plain text as before.
//
// Command spellings stay literal (they must be typed verbatim); descriptions
// come from i18n (internal/i18n/help.go). A "\n" inside a description is a
// hard wrap: each segment lands under the entry's own continuation indent, so
// a translation may wrap wherever its word lengths need rather than fitting
// the English hand-wrap.
func printUsage(w *os.File) {
	loc := i18n.Detect()
	p := palFor(w)
	line := func(s string) { fmt.Fprintln(w, styleHelpLine(p, s)) }
	t := func(key string) string { return i18n.T(loc, key) }
	// h prints one entry: cmd padded to the description column, followed by
	// the description's first segment; "\n" segments continue under the same
	// column. Commands are ASCII, so byte-width padding is display-correct —
	// and a command as long as the column still gets a one-space gap.
	h := func(cmd, key string, col int) {
		for i, seg := range strings.Split(t(key), "\n") {
			if i == 0 && cmd != "" {
				pad := max(col, len(cmd)+1)
				line(fmt.Sprintf("%-*s%s", pad, cmd, seg))
			} else {
				line(strings.Repeat(" ", col) + seg)
			}
		}
	}
	line(t("cli.help.title"))
	// The rows are data (internal/nodecli): the registry that feeds the agent
	// reference and shell completion also owns this page, so a command cannot
	// exist in one surface and be missing from another. This function keeps
	// only the two layout rules — the description column and the continuation
	// rows the page uses for long spellings.
	for _, sec := range nodecli.HelpPage() {
		line("")
		line(t(nodecli.GroupHeadingKey(sec.Group)))
		for _, row := range sec.Rows {
			switch {
			case row.Cmd == "":
				h("", row.HelpKey, sec.Col)
			case row.HelpKey == "":
				line("  " + row.Cmd)
			default:
				h("  "+row.Cmd, row.HelpKey, sec.Col)
			}
		}
	}
	line("")
	line(t("cli.help.globalflags"))
	line("              " + t("cli.help.globalflags2"))
}

func autonomyModels(rows []config.ModelConfig) map[string]func() memory.PromptCompleter {
	models := map[string]func() memory.PromptCompleter{}
	for _, m := range rows {
		m := m
		factory := func() memory.PromptCompleter {
			client, err := entry.NewClient(m)
			if err != nil {
				return nil
			}
			return client
		}
		name := strings.TrimSpace(m.Name)
		modelID := strings.TrimSpace(m.Model)
		if name != "" {
			models[name] = factory
		}
		if modelID != "" {
			if _, exists := models[modelID]; !exists {
				models[modelID] = factory
			}
		}
	}
	return models
}
