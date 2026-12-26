// SPDX-License-Identifier: AGPL-3.0-or-later

package main

// Command web boots the embedded web console with zero ceremony — the
// one-command path for "I just want the panel": defaults to loopback,
// generates an ephemeral token when none is configured, and opens the
// browser already logged in (the URL carries the token; the app consumes it
// once and strips it from the address bar). It shares the handler with the
// REPL's /web and the webui sidecar, reading the same SQLite store the
// daemon writes, and never starts the daemon loop itself.
//
//	panda web                     # http://127.0.0.1:7840, ephemeral token
//	panda web --config config.yaml --card capabilities.yaml

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	stdlog "log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Xustalis/OpenPanda/internal/artifact"
	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/commander"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/devserver"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/guard"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/log"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	projectstore "github.com/Xustalis/OpenPanda/internal/projects"
	"github.com/Xustalis/OpenPanda/internal/reminders"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/skills"
	"github.com/Xustalis/OpenPanda/internal/storage"
	"github.com/Xustalis/OpenPanda/internal/todos"
	"github.com/Xustalis/OpenPanda/internal/trust"
	"github.com/Xustalis/OpenPanda/internal/updater"
	versionpkg "github.com/Xustalis/OpenPanda/internal/version"
	"github.com/Xustalis/OpenPanda/internal/work"
	"github.com/Xustalis/OpenPanda/webui/panel"
	"github.com/Xustalis/OpenPanda/webui/push"
)

type dynamicAutonomySubmitter struct {
	resolve func() *core.Core
	scratch string
}

func (s dynamicAutonomySubmitter) EnforcesIsolation() bool {
	return autonomySubmitter{scratch: s.scratch}.EnforcesIsolation()
}

func (s dynamicAutonomySubmitter) SubmitAutonomous(ctx context.Context, spec proactive.TaskSpec) (string, error) {
	c := s.resolve()
	if c == nil {
		return "", errors.New("core engine unavailable")
	}
	return autonomySubmitter{core: c, scratch: s.scratch}.SubmitAutonomous(ctx, spec)
}

func runWeb(args []string) {
	fs := flag.NewFlagSet("web", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	cardPath := fs.String("card", cardFlagDefault(), "path to capabilities.yaml (default: discovered; enables task execution in /api/ask)")
	mcpCmd := fs.String("mcp", cliMCP, "MCP server command (space-separated)")
	noBrowser := fs.Bool("no-browser", false, "print the URL instead of opening a browser")
	daemon := fs.Bool("daemon", false, "run web console quietly in the background")
	fs.BoolVar(daemon, "d", false, "alias for -daemon")
	lan := fs.Bool("lan", false, "bind all interfaces so the console is reachable from the LAN (auto-generates a token when none is configured)")
	fs.Parse(reorderFlags(fs, args))
	rejectExtraArgs(fs, "usage: panda web [--daemon] [--lan] [--no-browser]")

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	if mig, merr := config.MigrateAutonomy(config.ResolvePath(*configPath)); merr == nil && mig.Changed {
		fmt.Fprintf(os.Stderr, "panda web: merged legacy autonomy model settings into one source; backup saved to %s\n", mig.BackupPath)
		if reloaded, lerr := config.Load(*configPath); lerr == nil {
			cfg = reloaded
		}
	}
	loc := i18n.Detect()

	// Ensure background log directory and file
	logDir := filepath.Join(cliStateDir(), "logs")
	_ = os.MkdirAll(logDir, 0o700)
	_ = os.Chmod(logDir, 0o700)
	logFile := filepath.Join(logDir, "web.log")

	// Daemon mode: spawn detached background process and return immediately
	if *daemon {
		exe, err := os.Executable()
		if err != nil {
			fatal("daemon start", err)
		}
		var childArgs []string
		for _, a := range args {
			if a == "-d" || a == "--daemon" || a == "-daemon" ||
				strings.HasPrefix(a, "-d=") || strings.HasPrefix(a, "--daemon=") || strings.HasPrefix(a, "-daemon=") {
				continue
			}
			childArgs = append(childArgs, a)
		}
		if cliConfigPath != "" {
			childArgs = append(childArgs, "--config", cliConfigPath)
		}
		if cliCardPath != "" {
			childArgs = append(childArgs, "--card", cliCardPath)
		}
		if cliMCP != "" {
			childArgs = append(childArgs, "--mcp", cliMCP)
		}
		subArgs := append([]string{"web"}, childArgs...)
		// 0o600, not 0o644: the daemon child's stdout lands here, and it prints
		// the LAN console URLs with the bearer token appended — a 0644 log
		// hands every local account the panel. Tighten an existing file too:
		// a web.log first written under the old mode keeps leaking otherwise.
		lf, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			fatal("open web log", err)
		}
		_ = os.Chmod(logFile, 0o600)
		cmd := exec.Command(exe, subArgs...)
		cmd.Stdout = lf
		cmd.Stderr = lf
		cmd.Stdin = nil
		detachCommand(cmd)
		if err := cmd.Start(); err != nil {
			_ = lf.Close()
			fatal("start background web", err)
		}
		targetAddr := cfg.Network.PanelAddr
		if targetAddr == "" {
			targetAddr = "127.0.0.1:7840"
		}
		if *lan {
			_, port, err := net.SplitHostPort(targetAddr)
			if err != nil || port == "" {
				port = "7840"
			}
			targetAddr = net.JoinHostPort("0.0.0.0", port)
		}
		fmt.Println(i18n.Tf(loc, "web.background",
			"pid", strconv.Itoa(cmd.Process.Pid),
			"url", panelURL(targetAddr),
			"log", logFile))
		return
	}

	// The shutdown context is created up front (not at the end of the
	// function) so the background reminder scanner and the updater's
	// auto-check are wired to the same ctx that ends the process — they
	// stop with the server instead of holding background.Context.
	ctx, cancel := shutdownContext()
	defer cancel()

	// Zero-config on loopback. --lan (or a non-loopback panel_addr) widens the
	// bind to every interface; an unconfigured token then gets an ephemeral
	// one — the API never runs open — and the LAN URLs carry it so the link is
	// usable from another device on the network. Plain HTTP: prefer a stable
	// network.panel_token (or a TLS reverse proxy) for anything long-lived.
	addr := cfg.Network.PanelAddr
	if addr == "" {
		addr = "127.0.0.1:7840"
	}
	if *lan {
		_, port, err := net.SplitHostPort(addr)
		if err != nil || port == "" {
			port = "7840"
		}
		addr = net.JoinHostPort("0.0.0.0", port)
	}
	token := cfg.Network.PanelToken
	ephemeral := false
	if token == "" {
		token = panel.NewToken()
		ephemeral = true
		// Persist the minted token: a restart (self-update, service bounce,
		// reboot) would otherwise mint a new one and strand every open tab at
		// the gate. The config file is owner-only and UpdateSectionField
		// round-trips the document, so nothing else moves.
		if path := resolvedConfigPath(*configPath); path != "" {
			if err := config.UpdateSectionField(path, []string{"network"}, "panel_token", token); err == nil {
				ephemeral = false
			}
		}
		// A self-update replaces this process image via exec, which re-reads
		// config — exporting the token through env (config.applyEnv maps
		// OPENPANDA_PANEL_TOKEN back onto panel_token) keeps it across the
		// restart even when the file could not be written.
		_ = os.Setenv("OPENPANDA_PANEL_TOKEN", token)
		if ephemeral {
			if !panel.IsLoopbackAddr(addr) {
				fmt.Println(i18n.T(loc, "web.lan.ephemeral"))
			} else {
				fmt.Println(i18n.T(loc, "repl.web.ephemeral"))
			}
		}
	}

	db, store, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()
	entry.SetDefaultEgressPolicy(security.NewEgressPolicy(db, security.NewAudit(db)))

	// Redirect logger to file to prevent console spam — owner-only like the
	// daemon path above: this log catches everything slog emits.
	var logWriter io.Writer = io.Discard
	if lf, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		_ = os.Chmod(lf.Name(), 0o600)
		defer lf.Close()
		logWriter = lf
	}
	log.Setup(cfg.Log.Level, logWriter)
	logger := slog.New(slog.NewJSONHandler(logWriter, &slog.HandlerOptions{Level: log.ParseLevel(cfg.Log.Level)}))

	// The console can own the node row (MeshNode below), so it performs the
	// same mesh-secret bootstrap the daemon does. Without it a web-only node
	// starts with an empty secret, the WS listener refuses every peer, and
	// the node looks healthy while being permanently unreachable.
	selfID := core.RuntimeNodeID(cfg.Node.Name, cfg.Node.Kind, cfg.Node.EffectiveIdentity())
	ensureSharedSecret(cfg, db, selfID, resolvedConfigPath(*configPath), logger)
	// Publish the same mesh-secret evidence runDaemon does. A standalone
	// console IS the mesh endpoint; without this line an operator comparing
	// two startup logs sees a fingerprint on one side and nothing on the
	// other, and mistakes an auth refusal for a network fault.
	logger.Info("web mesh endpoint started",
		"node", selfID, "secret_fp", core.MeshSecretFingerprint(cfg.Network.SharedSecret),
		"listen", cfg.Network.ListenAddr, "exposure", cfg.Network.Exposure())

	// Optional ask engine behind a reloadable holder — same contract as the
	// REPL: without a model endpoint the console still serves
	// queue/projects/nodes; /api/ask reports it is not configured. The
	// holder lets the settings page build the engine at runtime once a
	// model is saved (zero-config start → first save), no restart needed.
	// QueueTasks is not optional for the embedded console: without it the
	// board's "new task" and every chat-classified task land in queued with
	// no scheduler to claim them — a silent stall unless a daemon happens to
	// run alongside. The standalone sidecar sets the same flag.
	engines, err := panel.NewEngineHolder(cfg, askengine.Options{
		CardPath:   *cardPath,
		MCPCommand: *mcpCmd,
		QueueTasks: true,
		// A web console that owns the node row is the node's mesh endpoint:
		// it listens for inbound peers, holds outbound keepalives and answers
		// LAN beacons — otherwise the console is an island that can drain the
		// queue but never be reached.
		MeshNode: true,
		// The console outlives every request and is the node's row owner while
		// it serves; holding the identity lock is what `panda status` and the
		// panel's own node list read to call this node up. A daemon that got
		// there first keeps the lock, and the console borrows the row.
		HoldIdentityLock: true,
		ConfigPath:       *configPath,
		Logger:           logger,
	})
	if err != nil {
		fatal("init ask engine", err)
	}
	defer engines.Close()

	// The console writes network.peers itself (nodes add / pair), but another
	// surface — `panda nodes add`, a hand-edited config.yaml, or a daemon that
	// joined later — only changes the file. A standalone console is the row
	// owner and therefore the process that must reconcile the dial set, so it
	// needs the same file observer runDaemon has. Without it a peer added out
	// of process shows up in the directory while the scheduler holds no track
	// to it, and every task pinned there parks in task_outbox forever.
	guard.Go(logger, "web: network config sync", cancel, func() {
		runNetworkSync(ctx, logger, *configPath,
			engineNetworkApplier{holder: engines}, cfg.Network)
	})

	// Web Push (optional): reminder notifications go straight to the browser
	// when a subscription exists.
	var pushSvc *push.Service
	if cfg.Push.Enabled {
		keys, err := push.LoadOrCreateVAPIDKeys(cfg.Push.VAPIDKeyPath, cfg.Push.VAPIDSubject)
		if err != nil {
			logger.Warn("push disabled: load vapid keys failed", "err", err)
		} else {
			pushSvc = push.NewService(keys, push.NewStore(db), logger)
		}
	}

	// A task that parks in review is waiting on the user, so the console must
	// say so rather than let it sit in the queue unnoticed: the open console
	// picks it up through the SSE change feed, and Web Push reaches a closed
	// one. The hook is installed on the engine (not on this process's separate
	// TaskStore handle), because the review transition happens inside the
	// engine's scheduler core — a callback on any other handle never fires.
	// It only announces the approval; the decision stays with the user.
	var notifyChannelReview atomic.Pointer[func(core.Task)]
	var notifyChannelProactive atomic.Pointer[func(context.Context, *sessions.Session, sessions.Turn, bool) int]
	engines.SetOnReview(func(t core.Task) {
		logger.Info("task waiting for user approval", "task", t.TaskID, "title", t.Title)
		if fn := notifyChannelReview.Load(); fn != nil && *fn != nil {
			(*fn)(t)
		}
		if pushSvc == nil {
			return
		}
		nctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := pushSvc.Notify(nctx, push.Notification{
			Title: "OpenPanda · " + i18n.T(loc, "web.push.reviewTitle"),
			Body:  t.Title,
			ID:    t.TaskID,
			Icon:  "/icons/icon-192.png",
			Badge: "/icons/badge-72.png",
		}); err != nil {
			logger.Warn("notify review", "task", t.TaskID, "err", err)
		}
	})

	// Reminders (P1-28): the panel is a long-lived process, so it runs the
	// reminder scanner — Web Push when configured, and the SSE change feed
	// (the reminder fingerprint) refreshes any open console.
	reminderStore := reminders.NewStore(db)
	reminderScan := reminders.NewScanner(reminderStore, 15*time.Second, func(r reminders.Reminder) {
		if pushSvc != nil {
			nctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := pushSvc.Notify(nctx, push.Notification{
				Title: "OpenPanda · Reminder",
				Body:  r.Message,
				ID:    fmt.Sprintf("reminder-%d", r.ID),
				Icon:  "/icons/icon-192.png",
				Badge: "/icons/badge-72.png",
			}); err != nil {
				logger.Warn("reminder push", "err", err)
			}
		}
	}, logger)
	guard.Go(logger, "web: reminder scanner", cancel, func() { reminderScan.Run(ctx) })

	// Self-update: check the release channel in the background while the panel
	// runs, so a newer CLI is discovered during normal use rather than only on
	// demand. Apply gates on task-queue idle so an update never interrupts work.
	updateMgr := updater.New(updateEnvOptions(updater.Options{
		Current:         versionpkg.Version,
		CurrentCodename: versionpkg.Codename,
		Logger:          logger,
		Idle:            store.Idle,
		SchemaFloor:     schemaFloorFunc(db),
	}))
	// StartAutoCheck spawns its loop internally; it is wired to ctx here so it
	// stops with the process, but a panic inside it is not guard-wrapped
	// (internal/updater is outside the cmd/panda wiring scope).
	updateMgr.StartAutoCheck(ctx, 0)

	// The artifact pool is shared by the download endpoints and the preview
	// origin, and the preview follows the console's reach: a loopback console
	// gets a loopback preview, and a LAN console gets one the other devices can
	// frame.
	arts := artifact.NewStore(cfg.Storage.ArtifactPath, cfg.Storage.ArtifactExtraPaths...)
	previewHost := "127.0.0.1"
	if !panel.IsLoopbackAddr(addr) {
		previewHost = "0.0.0.0"
	}
	preview, perr := panel.StartPreview(panel.PreviewDeps{
		Artifacts: arts,
		Host:      previewHost,
		// Any console page may frame a preview. The boundary that matters is
		// the random path token and the sandboxed document, not who embeds it:
		// a LAN console is reached by an address this process cannot predict.
		Ancestors: "*",
	})
	if perr != nil {
		fmt.Fprintln(os.Stderr, i18n.Tf(loc, "web.preview.failed", "err", perr.Error()))
		preview = nil
	}
	if preview != nil {
		defer preview.Close()
	}

	// Live dev-server preview: the console can start a project's declared dev
	// command and frame it through a reverse proxy that speaks HTTP, cookies
	// and WebSockets. It follows the console's reach like the artifact origin.
	projectStore := projectstore.NewStore(db)
	devMgr := devserver.Start(devserver.Options{
		Host: previewHost,
		Resolve: func(name string) (string, bool) {
			p, err := projectStore.Get(name)
			if err != nil {
				return "", false
			}
			dir := p.UsableWorkDir()
			return dir, dir != ""
		},
		Logger: logger,
	})
	defer devMgr.Close()

	sessionStore := sessions.NewStore(filepath.Join(filepath.Dir(cfg.Storage.DBPath), "sessions"))
	engines.SetPartnerReadHook(func(_ context.Context, keys []string) {
		if err := sessionStore.MarkPartnerKeysRead(keys); err != nil {
			logger.Warn("apply partner read receipt", "err", err)
		}
	})

	srv := &http.Server{
		Addr:              addr,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		Handler: panel.New(panel.Deps{
			Store:        store,
			Artifacts:    arts,
			Preview:      preview,
			Dev:          devMgr,
			EngineHolder: engines,
			DB:           db,
			Projects:     memory.NewProjectsWithLimits(cfg.Storage.ProjectsPath, memoryLimits(cfg)),
			ProjectStore: projectStore,
			Sessions:     sessionStore,
			Worktrees:    openWorktreesBestEffort(cfg.Storage.WorkPath),
			SkillStore: func() *skills.Store {
				st := skills.NewStore(skillsPathFor(cfg))
				_ = st.EnsureBuiltins()
				return st
			}(),
			Reminders:  reminderStore,
			Todos:      todos.NewStore(db),
			Push:       pushSvc,
			Cfg:        cfg,
			ConfigPath: resolvedConfigPath(*configPath),
			OnChannelReviewReady: func(fn func(core.Task)) {
				notifyChannelReview.Store(&fn)
			},
			OnChannelProactiveReady: func(fn func(context.Context, *sessions.Session, sessions.Turn, bool) int) {
				notifyChannelProactive.Store(&fn)
			},
			OnMeshSync: func(sctx context.Context) int {
				if eng := engines.Engine(); eng != nil {
					if n := eng.SyncMemoryFromMesh(sctx); n > 0 {
						return n
					}
					if !eng.OwnsNodeRow() {
						if core.EnqueueMeshSyncRelay(sctx, db) == nil {
							return 1
						}
					}
				}
				return 0
			},
			OnPeerNoteSend: func(sctx context.Context, note bus.PeerNote, targetPeerID string) (int, error) {
				if eng := engines.Engine(); eng != nil {
					n, err := eng.BroadcastPeerNote(sctx, note, targetPeerID)
					if err == nil && n > 0 {
						return n, nil
					}
					if !eng.OwnsNodeRow() {
						if rerr := core.EnqueuePeerNoteRelay(sctx, db, note, targetPeerID); rerr == nil {
							return 0, core.ErrRelayQueued
						}
					}
					return n, err
				}
				return 0, nil
			},
			OnPeerGroupSend: func(sctx context.Context, event bus.PeerGroupEvent, targetPeerID string) (int, error) {
				if eng := engines.Engine(); eng != nil {
					n, err := eng.BroadcastPeerGroupEvent(sctx, event, targetPeerID)
					if err == nil && n > 0 {
						return n, nil
					}
					if !eng.OwnsNodeRow() {
						if rerr := core.EnqueuePeerGroupRelay(sctx, db, event, targetPeerID); rerr == nil {
							return 0, core.ErrRelayQueued
						}
					}
					return n, err
				}
				return 0, nil
			},
			CardPath:          *cardPath,
			Token:             token,
			Updater:           updateMgr,
			RequireDeviceAuth: !panel.IsLoopbackAddr(addr),
		}),
		ErrorLog: stdlog.New(logWriter, "", 0),
	}
	// Bind synchronously so a taken port surfaces as an error, not a
	// silent goroutine death. A taken port falls forward to a nearby one
	// (listenPanel) instead of failing — the user asked for the console,
	// not an error message.
	ln, bound, err := listenPanel(addr)
	if err != nil {
		fatal("listen", err)
	}
	if bound != addr {
		fmt.Println(i18n.Tf(loc, "web.portfallback", "orig", addr, "actual", bound))
	}
	guard.Go(nil, "web: panel serve", nil, func() { _ = srv.Serve(ln) })

	// Standalone v0.2.0 passive sensory & single-brain watchdog for `panda web`:
	// watches local workspace + Open Vault + configured WebWatcher URLs + read-only
	// IMAP + calendars/*.ics, advances TTL GC, maintains brain lease heartbeat,
	// and drafts isolated speculative artifacts even without `panda daemon`.
	webBrain := core.NewBrainLeaseManager(db)
	webBrainCfg := brainLoopConfigFor(cfg)
	var webPrimary atomic.Bool
	webPrimary.Store(false)
	if lease, initialized, lerr := webBrain.Status(ctx); lerr == nil {
		if initialized {
			webPrimary.Store(lease.OwnerNode == cfg.Node.Name)
		} else {
			webPrimary.Store(true)
		}
	} else {
		logger.Warn("web: brain lease status failed; starting read-only until lease loop confirms role", "err", lerr)
	}
	// Enforce single-brain write guard inside `panda web` just like `panda daemon`.
	memory.SetDefaultPrimaryFunc(webPrimary.Load)
	webBrainCfg.OnRoleChange = func(isPrimary bool, _ int64) {
		webPrimary.Store(isPrimary)
	}
	guard.Go(logger, "web: single-brain lease watchdog", nil, func() {
		webBrain.RunLeaseLoop(ctx, webBrainCfg)
	})
	var webBrowser work.BrowserDriver
	if ego, err := work.NewEgoDriver(""); err == nil {
		webBrowser = ego
	}
	resolveWebCompleter := func() memory.PromptCompleter {
		var mc config.ModelConfig
		engines.ReadConfig(func(c *config.Config) {
			if c != nil {
				mc = c.Model
			}
		})
		if mc.Model != "" {
			if c, err := entry.NewClient(mc); err == nil {
				return c
			}
		}
		return nil
	}
	currentAutonomy := func() config.AutonomyConfig {
		var ac config.AutonomyConfig
		engines.ReadConfig(func(c *config.Config) {
			if c != nil {
				ac = c.Assistant.Autonomy
			}
		})
		return ac
	}
	webGate := proactive.NewLiveTempoGate(currentAutonomy)
	resolveWebRouter := func() *proactive.ModelRouter {
		var router *proactive.ModelRouter
		engines.ReadConfig(func(c *config.Config) {
			if c != nil {
				mc := c.Model
				router = proactive.NewModelRouter(db, c.Assistant.Autonomy, autonomyModels(c.Models), resolveWebCompleter, time.Now).
					WithFallbackLocalCheck(func() bool { return loopbackEndpoint(commander.EffectiveBaseURL(mc)) }).
					WithTempoGate(webGate)
			}
		})
		return router
	}
	webSensoryCfg := sensoryRunnerConfigFor(cfg, nil, webBrowser)
	webSensoryCfg.ExtraSource = tsyncSignalSource(db)
	webSensoryCfg.ResolveRouter = resolveWebRouter
	webSensoryCfg.Primary = webPrimary.Load
	webSensoryCfg.MinSweepInterval = 90 * time.Second
	webSensoryCfg.ResolveSweepInterval = func() time.Duration { return currentAutonomy().SweepInterval() }
	webSensory := proactive.NewSensoryRunner(db, webSensoryCfg).WithTempoGate(webGate)
	guard.Go(logger, "web: sensory proactive runner", nil, func() {
		webSensory.Run(ctx, 45*time.Second)
	})

	var partnerPush func(context.Context, string) error
	if pushSvc != nil {
		partnerPush = func(ctx context.Context, key string) error {
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			pushLoc := i18n.Parse(cfg.UI.Locale)
			if pushLoc == "" {
				pushLoc = loc
			}
			return pushSvc.Notify(ctx, push.Notification{Title: "OpenPanda", Body: i18n.T(pushLoc, "partner.push"), ID: key, Icon: "/icons/icon-192.png", Badge: "/icons/badge-72.png"})
		}
	}
	webSubmitter := dynamicAutonomySubmitter{
		resolve: func() *core.Core {
			if eng := engines.Engine(); eng != nil {
				return eng.CoreNode()
			}
			return nil
		},
		scratch: cfg.ScratchRoot(),
	}
	webExecutor := proactive.NewExecutor(db, proactive.NewLoopStore(db), webSubmitter, time.Now).
		WithSpeculativeRoot(webSensoryCfg.SpeculativeRoot).
		WithLocale(cfg.UI.Locale).
		WithTempoGate(webGate)
	if eng := engines.Engine(); eng != nil && eng.CoreNode() != nil {
		eng.CoreNode().EnsureInitialBio(ctx)
	}
	var webInnerEmbedder memory.Embedder
	if webSensoryCfg.EmbeddingEndpoint != "" {
		if emb, eerr := memory.NewLocalHTTPEmbedder(webSensoryCfg.EmbeddingEndpoint, webSensoryCfg.EmbeddingModel); eerr == nil {
			memory.SetDefaultEmbedder(emb)
			webInnerEmbedder = emb
		}
	}
	webJournalRoot := filepath.Join(filepath.Dir(cfg.Storage.DBPath), "journal")
	webInnerMind := proactive.NewInnerMindRunner(db, proactive.InnerMindRunnerConfig{
		DraftExecutor: webExecutor, CuriosityFetcher: webSensory.CuriosityNote,
		Sessions:          sessionStore,
		NodeID:            selfID,
		Primary:           webPrimary.Load,
		LatestIMAPSignals: webSensory.LatestIMAPSignals,
		Embedder:          webInnerEmbedder,
		ExternalSignals: func(sctx context.Context, _ time.Time) []proactive.ExternalSignal {
			if sig, ok := proactive.FetchLocalWeather(sctx, nil, ""); ok {
				return []proactive.ExternalSignal{sig}
			}
			return nil
		},
		IsMeshPeer: func(sctx context.Context, peerID string) bool {
			var hints map[string]string
			engines.ReadConfig(func(c *config.Config) {
				if c != nil {
					hints = c.Network.PeerTrustHints()
				}
			})
			return core.ResolvePeerTrust(sctx, db, peerID, hints) == trust.Mesh
		},
		JournalRoot:      webJournalRoot,
		JournalRetention: cfg.Journal.Retention,
		ResolveAutonomy:  currentAutonomy,
		Locale:           cfg.UI.Locale, Push: partnerPush,
		ResolveRouter: resolveWebRouter,
		OnProactiveTurn: func(pctx context.Context, sess *sessions.Session, turn sessions.Turn) {
			logger.Info("web: proactive partner message sent", "key", turn.IdempotencyKey, "source", turn.SourceName, "urgency", turn.Urgency)
			notifyProactiveTurn(sess, turn)
			if fn := notifyChannelProactive.Load(); fn != nil && *fn != nil {
				_ = (*fn)(pctx, sess, turn, false)
			}
		},
	}).WithTempoGate(webGate)
	guard.Go(logger, "web: inner mind proactive runner", nil, func() {
		webInnerMind.Run(ctx, 60*time.Second)
	})

	// When `panda web` runs standalone (owns node identity without a separate
	// daemon), run Dream Consolidation, Collider, and DiscoveryRunner here so
	// standalone console deployments have full v0.2.0 parity with `panda daemon`.
	if eng := engines.Engine(); eng != nil && eng.OwnsNodeRow() {
		vaultRoot := filepath.Join(filepath.Dir(cfg.Storage.MemoryPath), "vault")
		webVault := memory.NewVault(vaultRoot)
		webUnresolved := memory.NewUnresolvedStore(cfg.Storage.MemoryPath).WithIndex(memory.NewLongTermStore(db))
		webConsolidator := memory.NewConsolidator(db, webVault, memory.NewLazyCompleter(func() memory.PromptCompleter {
			if r := resolveWebRouter(); r != nil {
				return r.PurposeClient("dream")
			}
			return nil
		}), "consolidator").WithUnresolved(webUnresolved).WithJournal(memory.NewJournalStore(webJournalRoot).WithRetention(cfg.Journal.Retention))
		if webInnerEmbedder != nil {
			webConsolidator.WithEmbedder(webInnerEmbedder)
		} else if webSensoryCfg.EmbeddingEndpoint != "" {
			if emb, eerr := memory.NewLocalHTTPEmbedder(webSensoryCfg.EmbeddingEndpoint, webSensoryCfg.EmbeddingModel); eerr == nil {
				memory.SetDefaultEmbedder(emb)
				webConsolidator.WithEmbedder(emb)
			}
		}
		webLimits := memoryLimits(cfg)
		webHermes := memory.NewHermesWithLimits(cfg.Storage.MemoryPath, webLimits)
		webDaily := memory.NewDaily(webHermes.WarmDir())
		webProjects := memory.NewProjectsWithLimits(cfg.Storage.ProjectsPath, webLimits)
		webAudit := security.NewAudit(db)
		if pub, priv, ok := core.LoadNodeKey(db); ok {
			webAudit.SetSigner(pub, priv)
		}
		webDreamSched := memory.NewScheduler(
			webConsolidator,
			memory.NewDreamDiary(filepath.Join(vaultRoot, "DREAMS.md")),
			func() bool { return store.Idle(ctx) },
			5*time.Minute,
		).WithDaily(webDaily).WithProjects(webProjects)
		webDreamSched.WithTempoAllow(webGate.Allow)
		webCollider := memory.NewCollider(db, webUnresolved, memory.NewLLMColliderModel(func() memory.PromptCompleter {
			if r := resolveWebRouter(); r != nil {
				return r.PurposeClient("collision")
			}
			return nil
		}), memory.ColliderOptions{})
		webDreamSched.OnDream = func(rep memory.ConsolidationReport) {
			for _, key := range rep.Promoted {
				if err := webAudit.Record(ctx, security.Entry{
					Who:    cfg.Node.Name,
					What:   core.EvMemoryPromotion,
					Target: key,
					Result: "ok",
					Detail: "consolidation",
				}); err != nil {
					logger.Warn("web: record memory promotion failed", "err", err)
				}
			}
			if !webGate.Allow("collision") {
				return
			}
			if proactive.NewBudgetManager(db).CanSpend(ctx, proactive.BucketOrganize, 600) != nil {
				return
			}
			if thr := proactive.NewIdeaQualityGate(db).CurrentExpressionThreshold(ctx); thr > 0 {
				webCollider.SetMinConfidence(thr)
			}
			frags := memory.RecentEventFragments(db, time.Now(), 3, 24)
			frags = append(frags, proactive.NewCuriosityStore(db).ObservationFragments(ctx)...)
			if len(frags) == 0 {
				return
			}
			cctx, ccancel := context.WithTimeout(ctx, 45*time.Second)
			defer ccancel()
			if prop, spoke, cerr := webCollider.RunWindow(cctx, frags); cerr == nil && spoke && prop != nil {
				whyBytes, merr := json.Marshal(map[string]any{
					"source":        "collider",
					"proposal_id":   prop.ProposalID,
					"unresolved_id": prop.UnresolvedID,
					"confidence":    prop.Confidence,
					"trigger":       prop.TriggerFragment,
				})
				if merr != nil {
					logger.Warn("web: marshal collider card why_json failed", "proposal_id", prop.ProposalID, "err", merr)
				}
				if _, cerr := proactive.NewLoopStore(db).CreateCard(cctx, proactive.ProactiveCard{
					CardID:  "col-" + prop.ProposalID,
					Kind:    "collider",
					Title:   "Cross-domain insight",
					Summary: prop.InsightMD,
					WhyJSON: string(whyBytes),
				}); cerr != nil {
					logger.Warn("web: create collider card failed", "proposal_id", prop.ProposalID, "err", cerr)
				}
			}
		}
		guard.Go(logger, "web: dream scheduler", nil, func() { webDreamSched.Run(ctx) })

		webDiscovery := proactive.DiscoveryRunner{
			DB: db, Unresolved: webUnresolved, Router: resolveWebRouter,
			Executor: webExecutor, Gate: webGate, Primary: webPrimary.Load,
		}
		guard.Go(logger, "web: autonomous planning", nil, func() {
			ticker := time.NewTicker(2 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if _, derr := webDiscovery.RunOnce(ctx); derr != nil && !errors.Is(derr, proactive.ErrTempoOff) {
						logger.Warn("web: discovery tick failed", "err", derr)
					}
				}
			}
		})
	}

	url := panelURL(ln.Addr().String())
	if *noBrowser {
		// Manual mode only: the user opens the browser themselves, so the
		// printed URL must carry the token. In the normal path the browser
		// is opened for them, already authenticated — the token never
		// needs to be seen or remembered.
		fmt.Println(i18n.Tf(loc, "web.started", "url", panel.AppendToken(url, token)))
		fmt.Println(i18n.T(loc, "web.nobrowser"))
	} else {
		fmt.Println(i18n.Tf(loc, "web.started", "url", url))
		openBrowser(panel.AppendToken(url, token))
	}
	for _, lanURL := range panel.LANURLs(ln.Addr().String()) {
		fmt.Println(i18n.Tf(loc, "web.lan.url", "url", panel.AppendToken(lanURL, token)))
	}
	if ephemeral && !panel.IsLoopbackAddr(addr) {
		fmt.Println(i18n.T(loc, "web.lan.hint"))
	}

	<-ctx.Done()
	fmt.Println(i18n.T(loc, "web.stopped"))
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	if err := srv.Shutdown(sctx); err != nil {
		logger.Warn("web: HTTP shutdown incomplete", "err", err)
	}
	if err := storage.Checkpoint(sctx, db, "TRUNCATE"); err != nil {
		logger.Warn("web: WAL checkpoint incomplete", "err", err)
	}
}

// listenPanel binds the panel address, falling forward through a few nearby
// ports when the configured one is taken (typically another `panda web`
// already running). Failing with "address already in use" leaves the user
// with nothing actionable; serving on the next port with a notice keeps the
// one-command promise. Returns the listener and the address actually bound.
func listenPanel(addr string) (net.Listener, string, error) {
	ln, err := net.Listen("tcp", addr)
	if err == nil {
		return ln, addr, nil
	}
	host, portStr, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		return nil, "", err
	}
	port, convErr := strconv.Atoi(portStr)
	if convErr != nil {
		return nil, "", err
	}
	for i := 1; i <= 5; i++ {
		alt := net.JoinHostPort(host, strconv.Itoa(port+i))
		altLn, altErr := net.Listen("tcp", alt)
		if altErr == nil {
			return altLn, alt, nil
		}
	}
	return nil, "", err
}

// resolvedConfigPath mirrors config.Load's path resolution so the settings
// API persists into the same file the node loaded.
func resolvedConfigPath(flagPath string) string {
	return config.ResolvePath(flagPath)
}

// openWorktreesBestEffort returns a Worktrees for the work path, or nil when
// it is not a git repository (sessions then run without isolation).
func openWorktreesBestEffort(workPath string) *sessions.Worktrees {
	wt, err := sessions.OpenWorktrees(workPath)
	if err != nil {
		return nil
	}
	return wt
}
