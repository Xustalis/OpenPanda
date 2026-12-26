// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/intake"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/storage"
	"github.com/Xustalis/OpenPanda/internal/work"
)

func openV020DB(configPath string) (*config.Config, *sql.DB, func()) {
	cfg, err := config.Load(configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, err := storage.Open(cfg.Storage.DBPath)
	if err != nil {
		fatal("open db", err)
	}
	if err := storage.Migrate(db); err != nil {
		_ = db.Close()
		fatal("migrate db", err)
	}
	return cfg, db, func() { _ = db.Close() }
}

func runIntent(args []string) {
	if len(args) == 0 {
		args = []string{"list"}
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "list", "ls":
		fs := flag.NewFlagSet("intent list", flag.ExitOnError)
		cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
		status := fs.String("status", "", "optional status filter")
		fs.Parse(reorderFlags(fs, rest))
		_, db, closeDB := openV020DB(*cfgPath)
		defer closeDB()
		items, err := intent.NewStore(db).List(context.Background(), *status, 50)
		if err != nil {
			fatal("list intents", err)
		}
		if jsonOutput {
			emitJSON(items)
			return
		}
		if len(items) == 0 {
			fmt.Println("no intents recorded")
			return
		}
		for _, it := range items {
			fmt.Printf("%s  [%s/%s/%s]  %s\n", it.ID, it.Kind, it.Horizon, it.Status, it.Title)
		}
	case "add":
		fs := flag.NewFlagSet("intent add", flag.ExitOnError)
		cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
		kind := fs.String("kind", intent.KindCampaign, "concern|campaign|task")
		horizon := fs.String("horizon", "year", "day|week|quarter|year|decade|lifetime")
		northStar := fs.String("north-star", "", "vision and non-negotiable baseline")
		done := fs.String("done", "", "completion criteria")
		patterns := fs.String("patterns", "", "comma-separated opportunity patterns")
		fs.Parse(reorderFlags(fs, rest))
		title := strings.TrimSpace(strings.Join(fs.Args(), " "))
		if title == "" {
			failUsage(2, "usage: panda intent add [--kind campaign] [--horizon year] [--patterns a,b] <title>", intentUsage)
		}
		var pats []string
		for _, p := range strings.Split(*patterns, ",") {
			if s := strings.TrimSpace(p); s != "" {
				pats = append(pats, s)
			}
		}
		_, db, closeDB := openV020DB(*cfgPath)
		defer closeDB()
		created, err := intent.NewStore(db).Create(context.Background(), intent.Intent{
			Kind:                *kind,
			Horizon:             *horizon,
			Title:               title,
			NorthStarMD:         *northStar,
			DoneCriteria:        *done,
			OpportunityPatterns: pats,
		})
		if err != nil {
			fatal("create intent", err)
		}
		if jsonOutput {
			emitJSON(created)
			return
		}
		fmt.Printf("created %s (%s/%s, safety=%s): %s\n", created.ID, created.Kind, created.Horizon, created.DomainSafety, created.Title)
	case "promote":
		fs := flag.NewFlagSet("intent promote", flag.ExitOnError)
		cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
		horizon := fs.String("horizon", "year", "campaign horizon")
		northStar := fs.String("north-star", "", "vision")
		done := fs.String("done", "", "done criteria")
		fs.Parse(reorderFlags(fs, rest))
		if fs.NArg() != 1 {
			failUsage(2, "usage: panda intent promote <intent-id> [--horizon year]", intentUsage)
		}
		_, db, closeDB := openV020DB(*cfgPath)
		defer closeDB()
		if err := intent.NewStore(db).PromoteToCampaign(context.Background(), fs.Arg(0), *horizon, *northStar, *done); err != nil {
			fatal("promote intent", err)
		}
		fmt.Printf("promoted %s to campaign\n", fs.Arg(0))
	case "match":
		fs := flag.NewFlagSet("intent match", flag.ExitOnError)
		cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
		fs.Parse(reorderFlags(fs, rest))
		text := strings.TrimSpace(strings.Join(fs.Args(), " "))
		_, db, closeDB := openV020DB(*cfgPath)
		defer closeDB()
		hits, _, err := intent.NewStore(db).MatchOpportunityHybrid(context.Background(), memory.NewLongTermStore(db), text, time.Now())
		if err != nil {
			fatal("match intents", err)
		}
		if jsonOutput {
			emitJSON(hits)
			return
		}
		for _, h := range hits {
			fmt.Printf("matched %s [%s]: %s\n", h.ID, h.Status, h.Title)
		}
	case "status":
		fs := flag.NewFlagSet("intent status", flag.ExitOnError)
		cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
		fs.Parse(reorderFlags(fs, rest))
		if fs.NArg() != 2 {
			failUsage(2, "usage: panda intent status <intent-id> <active|dormant|advancing|achieved|pivoted|archived>", intentUsage)
		}
		_, db, closeDB := openV020DB(*cfgPath)
		defer closeDB()
		if err := intent.NewStore(db).UpdateStatus(context.Background(), fs.Arg(0), fs.Arg(1)); err != nil {
			fatal("update intent status", err)
		}
		fmt.Printf("updated %s -> %s\n", fs.Arg(0), fs.Arg(1))
	default:
		failUsage(2, fmt.Sprintf("panda: unknown intent verb %q", verb), intentUsage)
	}
}

func intentUsage() {
	fmt.Fprintln(os.Stderr, "usage: panda intent <list|add|promote|match|status> [args]")
}

func runGrant(args []string) {
	if len(args) == 0 {
		args = []string{"list"}
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "list", "ls":
		fs := flag.NewFlagSet("grant list", flag.ExitOnError)
		cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
		fs.Parse(reorderFlags(fs, rest))
		_, db, closeDB := openV020DB(*cfgPath)
		defer closeDB()
		grants, err := defense.NewGrantStore(db).ListActive(context.Background())
		if err != nil {
			fatal("list grants", err)
		}
		if jsonOutput {
			emitJSON(grants)
			return
		}
		if len(grants) == 0 {
			fmt.Println("no active ActionClass grants")
			return
		}
		for _, g := range grants {
			fmt.Printf("%s  %s  scope=%s\n", g.GrantID, g.ActionClass, g.ScopeJSON)
		}
	case "create":
		fs := flag.NewFlagSet("grant create", flag.ExitOnError)
		cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
		scope := fs.String("scope", "{}", "JSON scope constraints")
		ttl := fs.Duration("ttl", 7*24*time.Hour, "grant lifetime (0 = no expiry)")
		fs.Parse(reorderFlags(fs, rest))
		if fs.NArg() != 1 {
			failUsage(2, "usage: panda grant create <action-class> [--scope JSON] [--ttl 168h]", grantUsage)
		}
		_, db, closeDB := openV020DB(*cfgPath)
		defer closeDB()
		g, err := defense.NewGrantStore(db).CreateUserGrant(context.Background(), fs.Arg(0), *scope, *ttl, "user_confirmed")
		if err != nil {
			fatal("create grant", err)
		}
		if jsonOutput {
			emitJSON(g)
			return
		}
		fmt.Printf("granted %s for %s (id=%s)\n", g.ActionClass, g.ScopeJSON, g.GrantID)
	case "revoke":
		fs := flag.NewFlagSet("grant revoke", flag.ExitOnError)
		cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
		fs.Parse(reorderFlags(fs, rest))
		if fs.NArg() != 1 {
			failUsage(2, "usage: panda grant revoke <grant-id>", grantUsage)
		}
		_, db, closeDB := openV020DB(*cfgPath)
		defer closeDB()
		if err := defense.NewGrantStore(db).Revoke(context.Background(), fs.Arg(0)); err != nil {
			fatal("revoke grant", err)
		}
		fmt.Printf("revoked grant %s\n", fs.Arg(0))
	default:
		failUsage(2, fmt.Sprintf("panda: unknown grant verb %q", verb), grantUsage)
	}
}

func grantUsage() {
	fmt.Fprintln(os.Stderr, "usage: panda grant <list|create|revoke> [args]")
}

func runBrain(args []string) {
	if len(args) == 0 {
		args = []string{"status"}
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "status":
		fs := flag.NewFlagSet("brain status", flag.ExitOnError)
		cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
		fs.Parse(reorderFlags(fs, rest))
		cfg, db, closeDB := openV020DB(*cfgPath)
		defer closeDB()
		ctx := context.Background()
		lease, ok, err := core.NewBrainLeaseManager(db).Status(ctx)
		if err != nil {
			fatal("brain status", err)
		}
		bcfg := brainLoopConfigFor(cfg)
		summary := memory.NewReplicator(db, bcfg.VaultRoot, bcfg.VaultMounts).LocalSummary(ctx)
		if jsonOutput {
			emitJSON(map[string]any{
				"initialized":      ok,
				"local_node":       cfg.Node.Name,
				"lease":            lease,
				"sync_summary":     summary,
				"configured_peers": len(bcfg.PeerTargets),
			})
			return
		}
		if !ok {
			fmt.Printf("brain lease not initialized yet (local_seq=%d vault_files=%d peers=%d)\n",
				summary.LocalSeq, summary.VaultFileCount, len(bcfg.PeerTargets))
			return
		}
		role := "replica"
		if lease.OwnerNode == cfg.Node.Name {
			role = "primary"
		}
		fmt.Printf("brain role=%s owner=%s epoch=%d failover=%s last_heartbeat=%s sync_seq=%d local_seq=%d vault_files=%d outbox=%d orphans=%d\n",
			role, lease.OwnerNode, lease.Epoch, lease.FailoverMode,
			time.Unix(lease.LastHeartbeatAt, 0).Format(time.RFC3339),
			lease.LastSyncSeq, summary.LocalSeq, summary.VaultFileCount, summary.PendingOutbox, summary.OrphanCount)
		for _, c := range summary.Cursors {
			ts := "never"
			if c.LastSyncedAt > 0 {
				ts = time.Unix(c.LastSyncedAt, 0).Format(time.RFC3339)
			}
			fmt.Printf("  peer=%s (%s) seq=%d epoch=%d synced_at=%s", c.PeerKey, c.Transport, c.LastSeq, c.LastEpoch, ts)
			if c.LastError != "" {
				fmt.Printf(" err=%s", c.LastError)
			}
			fmt.Println()
		}
	case "sync":
		fs := flag.NewFlagSet("brain sync", flag.ExitOnError)
		cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
		peerURL := fs.String("peer", "", "optional peer panel base URL (e.g. https://panda.home.ts.net:7788)")
		peerToken := fs.String("token", "", "optional Bearer token for --peer")
		fs.Parse(reorderFlags(fs, rest))
		cfg, db, closeDB := openV020DB(*cfgPath)
		defer closeDB()
		bcfg := brainLoopConfigFor(cfg)
		if u := strings.TrimSpace(*peerURL); u != "" {
			bcfg.PeerTargets = []core.BrainPeerTarget{{URL: u, Token: strings.TrimSpace(*peerToken)}}
		}
		if len(bcfg.PeerTargets) == 0 {
			fatal("brain sync", fmt.Errorf("no brain_peers configured; pass --peer URL or configure assistant.brain_peers"))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		results, err := core.NewBrainLeaseManager(db).SyncNow(ctx, bcfg)
		if jsonOutput {
			emitJSON(map[string]any{"ok": err == nil, "results": results, "error": errString(err)})
			if err != nil {
				os.Exit(1)
			}
			return
		}
		if err != nil && len(results) == 0 {
			fatal("brain sync", err)
		}
		for _, r := range results {
			fmt.Printf("synced %s: events=%d facts=%d episodes=%d state=%d deletions=%d vault=%d conflicts=%d lag=%d\n",
				r.PeerKey, r.EventsApplied, r.FactsApplied, r.EpisodesApplied, r.StateRowsApplied,
				r.DeletionsApplied+r.TombstonesApplied, r.VaultFilesApplied, len(r.VaultConflicts), r.Lag)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: %v\n", err)
			os.Exit(1)
		}
	case "orphans":
		fs := flag.NewFlagSet("brain orphans", flag.ExitOnError)
		cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
		fs.Parse(reorderFlags(fs, rest))
		_, db, closeDB := openV020DB(*cfgPath)
		defer closeDB()
		items, err := core.NewBrainLeaseManager(db).ListOrphanSegments(context.Background(), 50)
		if err != nil {
			fatal("brain orphans", err)
		}
		if jsonOutput {
			emitJSON(items)
			return
		}
		if len(items) == 0 {
			fmt.Println("no split-brain orphan segments recorded")
			return
		}
		for _, o := range items {
			fmt.Printf("%s  epoch=%d  node=%s  seq=%d..%d  %s\n", o.OrphanID, o.Epoch, o.NodeName, o.StartSeq, o.EndSeq, o.Summary)
		}
	case "promote":
		fs := flag.NewFlagSet("brain promote", flag.ExitOnError)
		cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
		node := fs.String("node", "", "target node name (defaults to local config node.name)")
		fs.Parse(reorderFlags(fs, rest))
		cfg, db, closeDB := openV020DB(*cfgPath)
		defer closeDB()
		target := strings.TrimSpace(*node)
		if target == "" {
			target = cfg.Node.Name
		}
		lease, err := core.NewBrainLeaseManager(db).TryFailover(context.Background(), target, 0, core.DefaultBrainOfflineAfter, -1, true)
		if err != nil {
			fatal("promote brain", err)
		}
		if jsonOutput {
			emitJSON(lease)
			return
		}
		fmt.Printf("promoted brain owner=%s epoch=%d\n", lease.OwnerNode, lease.Epoch)
	case "mode":
		fs := flag.NewFlagSet("brain mode", flag.ExitOnError)
		cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
		fs.Parse(reorderFlags(fs, rest))
		if fs.NArg() != 1 {
			failUsage(2, "usage: panda brain mode <auto|manual>", brainUsage)
		}
		_, db, closeDB := openV020DB(*cfgPath)
		defer closeDB()
		if err := core.NewBrainLeaseManager(db).SetFailoverMode(context.Background(), fs.Arg(0)); err != nil {
			fatal("set brain failover mode", err)
		}
		fmt.Printf("brain failover mode set to %s\n", fs.Arg(0))
	default:
		failUsage(2, fmt.Sprintf("panda: unknown brain verb %q", verb), brainUsage)
	}
}

func brainUsage() {
	fmt.Fprintln(os.Stderr, "usage: panda brain <status|sync|orphans|promote|mode> [args]")
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// brainLoopConfigFor builds a unified BrainLeaseLoopConfig for `panda daemon`,
// `panda web`, and `panda brain sync`, carrying authenticated cross-subnet peer
// targets, shared secret HMAC auth, Open Vault root, and opt-in sync mounts.
func brainLoopConfigFor(cfg *config.Config) core.BrainLeaseLoopConfig {
	vaultDir := ""
	if mp := strings.TrimSpace(cfg.Storage.MemoryPath); mp != "" {
		vaultDir = filepath.Join(filepath.Dir(mp), "vault")
	}
	var mounts []memory.VaultMount
	for _, vm := range cfg.Assistant.VaultMounts {
		if strings.TrimSpace(vm.Path) != "" {
			mounts = append(mounts, memory.VaultMount{
				Path:  vm.Path,
				Mode:  vm.Mode,
				Label: vm.Label,
				Sync:  vm.Sync,
			})
		}
	}
	var targets []core.BrainPeerTarget
	for _, p := range cfg.Assistant.EffectiveBrainPeers() {
		targets = append(targets, core.BrainPeerTarget{
			Name:  p.Name,
			URL:   p.URL,
			Token: p.Token,
		})
	}
	return core.BrainLeaseLoopConfig{
		NodeName:         cfg.Node.Name,
		Interval:         30 * time.Second,
		OfflineThreshold: core.DefaultBrainOfflineAfter,
		PeerTargets:      targets,
		SharedSecret:     cfg.Network.SharedSecret,
		VaultRoot:        vaultDir,
		VaultMounts:      mounts,
	}
}

// sensoryRunnerConfigFor maps config.Config (including assistant.watch_urls,
// assistant.imap_accounts, assistant.watch_dirs, and assistant.calendar_dir)
// into a live proactive.SensoryRunnerConfig shared by `panda daemon` and `panda web`.
func sensoryRunnerConfigFor(cfg *config.Config, resolve func() memory.PromptCompleter, browser work.BrowserDriver) proactive.SensoryRunnerConfig {
	specRoot := filepath.Join(filepath.Dir(cfg.Storage.DBPath), "speculative")
	calDir := strings.TrimSpace(cfg.Assistant.CalendarDir)
	if calDir == "" {
		calDir = filepath.Join(filepath.Dir(cfg.Storage.DBPath), "calendars")
	}
	vaultDir := filepath.Join(filepath.Dir(cfg.Storage.MemoryPath), "vault")
	watchDirs := []string{cfg.Storage.WorkPath, vaultDir}
	watchDirs = append(watchDirs, cfg.Assistant.EffectiveWatchDirs()...)

	var watchURLs []proactive.WatchURLTarget
	for _, u := range cfg.Assistant.WatchURLs {
		if strings.TrimSpace(u.URL) != "" {
			watchURLs = append(watchURLs, proactive.WatchURLTarget{URL: u.URL, Label: u.Label})
		}
	}
	var imapAccounts []proactive.IMAPTarget
	for _, a := range cfg.Assistant.IMAPAccounts {
		if strings.TrimSpace(a.Host) != "" && strings.TrimSpace(a.Username) != "" {
			addr := strings.TrimSpace(a.Host)
			if a.Port > 0 {
				addr = fmt.Sprintf("%s:%d", addr, a.Port)
			} else if !strings.Contains(addr, ":") {
				addr += ":993"
			}
			imapAccounts = append(imapAccounts, proactive.IMAPTarget{
				Addr:        addr,
				Username:    a.Username,
				PasswordEnv: a.PasswordEnv,
				Folder:      a.Folder,
				MaxMessages: 10,
			})
		}
	}
	var rssFeeds []intake.RSSFeedTarget
	for _, rf := range cfg.Assistant.RSSFeeds {
		if strings.TrimSpace(rf.URL) != "" {
			rssFeeds = append(rssFeeds, intake.RSSFeedTarget{URL: rf.URL, Label: rf.Label, Topic: rf.Topic})
		}
	}
	var vaultMounts []memory.VaultMount
	for _, vm := range cfg.Assistant.VaultMounts {
		if strings.TrimSpace(vm.Path) != "" {
			vaultMounts = append(vaultMounts, memory.VaultMount{Path: vm.Path, Mode: vm.Mode, Label: vm.Label, Sync: vm.Sync})
		}
	}
	embEndpoint := strings.TrimSpace(cfg.Assistant.EmbeddingEndpoint)
	embModel := strings.TrimSpace(cfg.Assistant.EmbeddingModel)
	if poolEP, poolMod := cfg.Assistant.Autonomy.ResolveEmbeddingPool(cfg.Models); poolEP != "" && poolMod != "" {
		embEndpoint, embModel = poolEP, poolMod
	}
	return proactive.SensoryRunnerConfig{
		Locale:             cfg.UI.Locale,
		WatchDirs:          watchDirs,
		WatchURLs:          watchURLs,
		RSSFeeds:           rssFeeds,
		VaultMounts:        vaultMounts,
		Vault:              memory.NewVault(vaultDir),
		IMAPAccounts:       imapAccounts,
		SpeculativeRoot:    specRoot,
		CalendarDir:        calDir,
		ResolveCompleter:   resolve,
		Browser:            browser,
		EmbeddingEndpoint:  embEndpoint,
		EmbeddingModel:     embModel,
		EnableWebCuriosity: true,
		NoveltyMaxNoDelta:  2,
	}
}
