// SPDX-License-Identifier: AGPL-3.0-or-later

// Command panel runs the web control panel as a sidecar, reading the same
// SQLite store the kernel daemon writes (see webui/README.md). Besides the
// read-only queue it serves the panel's write paths: POST /api/ask (the
// unified entry, shared with `panda ask`), project create, cancel, and node
// listing. --card wires the ask engine's task execution (same flag as
// `panda ask`); without it /api/ask answers questions but refuses tasks.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Xustalis/OpenPanda/internal/artifact"
	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/guard"
	"github.com/Xustalis/OpenPanda/internal/log"
	"github.com/Xustalis/OpenPanda/internal/memory"
	projectstore "github.com/Xustalis/OpenPanda/internal/projects"
	"github.com/Xustalis/OpenPanda/internal/reminders"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/skills"
	"github.com/Xustalis/OpenPanda/internal/storage"
	"github.com/Xustalis/OpenPanda/internal/todos"
	"github.com/Xustalis/OpenPanda/webui/panel"
	"github.com/Xustalis/OpenPanda/webui/push"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "panda-webui: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		configPath = flag.String("config", "", fmt.Sprintf("path to config.yaml (default %s)", config.SystemConfigPath()))
		staticDir  = flag.String("static", "", "serve a directory instead of the embedded web app (dev override)")
		cardPath   = flag.String("card", "", "path to capabilities.yaml (enables task execution in /api/ask)")
		mcpCommand = flag.String("mcp", "", "space-separated stdio MCP server command whose tools /api/ask may call")
	)
	flag.Parse()

	// Same guard as the panda CLI entry point: a loopback proxy exported by the
	// launching shell (desktop tunnel, sandbox sidecar) can outlive the client
	// that owned it. net/http caches the value for the process lifetime, so the
	// sidecar would answer every model call with a proxy handshake failure
	// against a port nobody listens on. Drop it before the first client exists.
	if drops := security.SanitizeLocalProxyEnv(); len(drops) > 0 {
		for _, d := range drops {
			fmt.Fprintf(os.Stderr, "panda-webui: dropped stale local proxy %s; continuing without it\n", d)
		}
		fmt.Fprintf(os.Stderr,
			"panda-webui: set %s=1 to keep the configured proxy\n", security.KeepProxyEnv)
	}

	// An explicit -config pointing nowhere used to fall back to defaults
	// silently, surfacing later as a misleading missing-field error.
	if *configPath != "" {
		if _, err := os.Stat(*configPath); err != nil {
			fmt.Fprintf(os.Stderr, "panda-webui: warning: -config %s: %v — continuing with defaults\n", *configPath, err)
		}
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if mig, merr := config.MigrateAutonomy(config.ResolvePath(*configPath)); merr == nil && mig.Changed {
		fmt.Fprintf(os.Stderr, "panda-webui: merged legacy autonomy model settings into one source; backup saved to %s\n", mig.BackupPath)
		if reloaded, lerr := config.Load(*configPath); lerr == nil {
			cfg = reloaded
		}
	}
	// Zero-config convenience: default to loopback, and generate an
	// ephemeral token when none is configured (printed below). A
	// non-loopback bind gets the same ephemeral token — /api/* still never
	// runs open, and the printed LAN URL carries the credential. Set
	// network.panel_token for a stable credential.
	if cfg.Network.PanelAddr == "" {
		cfg.Network.PanelAddr = "127.0.0.1:7840"
	}
	if cfg.Network.PanelToken == "" {
		cfg.Network.PanelToken = panel.NewToken()
		if !panel.IsLoopbackAddr(cfg.Network.PanelAddr) {
			fmt.Fprintln(os.Stderr, "panda-webui: non-loopback bind with no panel_token — generated an ephemeral one for this session; set OPENPANDA_PANEL_TOKEN for a stable credential")
		} else {
			fmt.Fprintln(os.Stderr, "panda-webui: no panel_token configured — generated an ephemeral one for this session")
		}
	}

	log.Setup(cfg.Log.Level, nil)
	logger := log.From(context.Background())

	// The panel speaks plain HTTP: a non-loopback bind exposes the Bearer
	// token and task contents to anyone on the path (P1-24). Warn loudly;
	// the fix is a TLS reverse proxy, not a wider bind.
	if !panel.IsLoopbackAddr(cfg.Network.PanelAddr) {
		logger.Warn("panel bound to a non-loopback address over plain HTTP — bearer token and task contents are sniffable; use 127.0.0.1 or a TLS reverse proxy",
			"addr", cfg.Network.PanelAddr)
	}

	db, err := storage.Open(cfg.Storage.DBPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()
	if err := storage.Migrate(db); err != nil {
		return fmt.Errorf("migrate database: %w", err)
	}
	entry.SetDefaultEgressPolicy(security.NewEgressPolicy(db, security.NewAudit(db)))

	store := core.NewSigningTaskStore(db, logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Keep the model-free task/queue surface alive on worker-only nodes behind
	// a reloadable EngineHolder so runtime model saves hot-reload without restart.
	engines, err := panel.NewEngineHolder(cfg, askengine.Options{
		CardPath: *cardPath, MCPCommand: *mcpCommand, QueueTasks: true,
		// MeshNode + HoldIdentityLock: the sidecar serves the node for as long
		// as it runs, so it must own the identity lock — that is the signal
		// `panda status` reads to call this node up. A daemon that started
		// first keeps the lock and the sidecar borrows the row instead.
		MeshNode: true, HoldIdentityLock: true, ConfigPath: *configPath, Logger: logger,
	})
	if err != nil {
		return fmt.Errorf("init ask engine: %w", err)
	}
	defer engines.Close()

	// Mirror daemon/web primary-brain fence so replicas never mutate curated
	// memory silently through the sidecar HTTP surface.
	var panelPrimary atomic.Bool
	panelPrimary.Store(true)
	memory.SetDefaultPrimaryFunc(panelPrimary.Load)
	{
		brainMgr := core.NewBrainLeaseManager(db)
		refreshPrimary := func() {
			lease, found, berr := brainMgr.Status(ctx)
			if berr == nil {
				panelPrimary.Store(!found || lease.OwnerNode == "" || lease.OwnerNode == cfg.Node.Name)
			}
		}
		refreshPrimary()
		guard.Go(logger, "panel: brain role watcher", nil, func() {
			t := time.NewTicker(10 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					refreshPrimary()
				}
			}
		})
	}

	var pushSvc *push.Service
	if cfg.Push.Enabled {
		keys, err := push.LoadOrCreateVAPIDKeys(cfg.Push.VAPIDKeyPath, cfg.Push.VAPIDSubject)
		if err != nil {
			return fmt.Errorf("load vapid keys: %w", err)
		}
		pushSvc = push.NewService(keys, push.NewStore(db), logger)
		notifyReview := func(t core.Task) {
			nctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := pushSvc.Notify(nctx, push.Notification{
				Title: "OpenPanda · 任务需要审批",
				Body:  t.Title,
				ID:    t.TaskID,
				Icon:  "/icons/icon-192.png",
				Badge: "/icons/badge-72.png",
			}); err != nil {
				logger.Warn("notify review", "task", t.TaskID, "err", err)
			}
		}
		// The hook has to sit on the store the review transition actually
		// happens on. This process holds two: its own handle (used by the
		// panel's direct writes) and the one inside the engine's scheduler
		// core, where a parked task is normally written. Installing on only
		// the former is why the notification never fired — a task could wait
		// for approval with nobody told. Both are wired now.
		store.SetOnReview(notifyReview)
		engines.SetOnReview(notifyReview)
	}

	// Reminders (P1-28): the sidecar is long-lived, so it runs the scanner —
	// Web Push when configured, SSE change signal to open consoles otherwise.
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
	guard.Go(logger, "panel: reminder scan", nil, func() { reminderScan.Run(ctx) })

	sessionStore := sessions.NewStore(filepath.Join(filepath.Dir(cfg.Storage.DBPath), "sessions"))
	engines.SetPartnerReadHook(func(_ context.Context, keys []string) {
		if err := sessionStore.MarkPartnerKeysRead(keys); err != nil {
			logger.Warn("apply partner read receipt", "err", err)
		}
	})

	srv := &http.Server{
		Addr:              cfg.Network.PanelAddr,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		Handler: panel.New(panel.Deps{
			RequireDeviceAuth: !panel.IsLoopbackAddr(cfg.Network.PanelAddr),
			Store:             store,
			Artifacts:         artifact.NewStore(cfg.Storage.ArtifactPath, cfg.Storage.ArtifactExtraPaths...),
			EngineHolder:      engines,
			DB:                db,
			Projects: memory.NewProjectsWithLimits(cfg.Storage.ProjectsPath, memory.Limits{
				User:    cfg.Memory.Limits.User,
				Memory:  cfg.Memory.Limits.Memory,
				Project: cfg.Memory.Limits.Project,
			}),
			ProjectStore: projectstore.NewStore(db),
			// The console's thread page, worktree isolation and skills page
			// are first-class views; without these the standalone sidecar
			// (what `make run-local` launches) served their API routes as
			// 404 and every thread click landed on a blank error.
			Sessions:  sessionStore,
			Worktrees: openWorktreesBestEffort(cfg.Storage.WorkPath),
			SkillStore: func() *skills.Store {
				st := skills.NewStore(cfg.Storage.SkillsPath)
				_ = st.EnsureBuiltins()
				return st
			}(),
			Push:       pushSvc,
			Reminders:  reminderStore,
			Todos:      todos.NewStore(db),
			Cfg:        cfg,
			ConfigPath: configPathOrDefault(*configPath),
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
			CardPath:  *cardPath,
			StaticDir: *staticDir,
			Token:     cfg.Network.PanelToken,
			// This process's executable is panda-webui, not the panda install
			// target a self-merge swap replaces. Refuse those approvals here.
			Sidecar: true,
		}),
	}
	errCh := make(chan error, 1)
	guard.Go(logger, "panel: http serve", nil, func() { errCh <- srv.ListenAndServe() })

	logger.Info("openpanda webui sidecar listening", "addr", cfg.Network.PanelAddr, "static", *staticDir)
	// The ready URL carries the token so the console logs in without a
	// manual paste (the app strips it from the address bar on load).
	fmt.Println("open:", panel.AppendToken(panelURL(cfg.Network.PanelAddr), cfg.Network.PanelToken))
	for _, lanURL := range panel.LANURLs(cfg.Network.PanelAddr) {
		fmt.Println("lan: ", panel.AppendToken(lanURL, cfg.Network.PanelToken))
	}

	select {
	case <-ctx.Done():
		logger.Info("openpanda webui sidecar shutting down")
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		if err := srv.Shutdown(sctx); err != nil {
			logger.Warn("panel: HTTP shutdown incomplete", "err", err)
		}
		cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer ccancel()
		if err := storage.Checkpoint(cctx, db, "TRUNCATE"); err != nil {
			logger.Warn("panel: WAL checkpoint incomplete", "err", err)
		}
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			return fmt.Errorf("panel server: %w", err)
		}
	}
	return nil
}

// openWorktreesBestEffort mirrors `panda web`: worktree isolation is an
// optional capability of a git-backed work path, and a non-repo work path
// simply leaves it off rather than failing the console.
func openWorktreesBestEffort(workPath string) *sessions.Worktrees {
	wt, err := sessions.OpenWorktrees(workPath)
	if err != nil {
		return nil
	}
	return wt
}

// configPathOrDefault mirrors config.Load's path resolution so the settings
// APIs persist into the file the sidecar loaded.
func configPathOrDefault(flagPath string) string {
	return config.ResolvePath(flagPath)
}

// panelURL turns a listen address into the URL a browser can open (a bare
// or wildcard host becomes localhost).
func panelURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://" + addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, port)
}
