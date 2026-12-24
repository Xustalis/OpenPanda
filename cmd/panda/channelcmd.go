// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/channel"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/guard"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/storage"
)

// startChannels launches all enabled outbound-first IM drivers inside the
// daemon process. Inert unless cfg.Channels.Enabled is true.
func startChannels(ctx context.Context, logger *slog.Logger, node *core.Core, db *sql.DB, cfg *config.Config) *channel.Gateway {
	if !cfg.Channels.Enabled {
		return nil
	}
	store := channel.NewStore(db)
	sink := &daemonChannelSink{
		baseCtx:    ctx,
		cfg:        cfg,
		configPath: config.ResolvePath(cliConfigPath),
		mcpCmd:     cliMCP,
		node:       node,
		db:         db,
	}
	gw := channel.NewGateway(store, sink, logger)
	n := channel.RegisterFromConfig(gw, cfg.Channels)
	if n == 0 {
		logger.Info("channels enabled but no platform driver is enabled")
		return nil
	}
	logger.Info("channel gateway starting",
		"platforms", strings.Join(cfg.Channels.ActivePlatforms(), ","),
		"drivers", n)
	guard.Go(logger, "channel gateway", nil, func() {
		defer sink.Close()
		if err := gw.Start(ctx); err != nil {
			logger.Error("channel gateway stopped", "err", err)
		}
	})
	return gw
}

// daemonChannelSink bridges mobile IM commands to OpenPanda's askengine and
// core task store.
type daemonChannelSink struct {
	baseCtx    context.Context
	cfg        *config.Config
	configPath string
	mcpCmd     string
	node       *core.Core
	db         *sql.DB

	mu     sync.Mutex
	eng    *askengine.Engine
	closed bool
}

func (s *daemonChannelSink) ensureEngine() (*askengine.Engine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, fmt.Errorf("channel runtime sink is closed")
	}
	if s.eng != nil {
		return s.eng, nil
	}
	baseCtx := s.baseCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	eng, err := askengine.New(baseCtx, s.cfg, askengine.Options{
		CardPath:   defaultCardPath(),
		ConfigPath: s.configPath,
		MCPCommand: s.mcpCmd,
		QueueTasks: true,
	})
	if err != nil {
		return nil, err
	}
	s.eng = eng
	return eng, nil
}

// Close releases the long-lived askengine held by this sink.
func (s *daemonChannelSink) Close() {
	s.mu.Lock()
	s.closed = true
	eng := s.eng
	s.eng = nil
	s.mu.Unlock()
	if eng != nil {
		eng.Close()
	}
}

func (s *daemonChannelSink) Ask(ctx context.Context, sessionID, text string, _ []string, onProgress func(channel.AskProgress)) (string, error) {
	eng, err := s.ensureEngine()
	if err != nil {
		return "", err
	}

	res, err := eng.AskTurnsScoped(ctx, nil, text, askengine.AskScope{SessionID: sessionID}, false, askengine.StreamCallbacks{
		OnProgress: func(ev askengine.Progress) {
			if onProgress != nil {
				onProgress(channel.AskProgress{Phase: string(ev.Kind), Note: ev.Detail})
			}
		},
	})
	if err != nil {
		return "", err
	}
	if res == nil {
		return "(no output)", nil
	}
	if strings.TrimSpace(res.Answer) != "" {
		return res.Answer, nil
	}
	if res.TaskID != "" {
		return fmt.Sprintf("任务 `%s` 已提交。", res.TaskID), nil
	}
	return "已完成。", nil
}

func (s *daemonChannelSink) ResolveApproval(ctx context.Context, taskID, action, scope string) (string, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return "", fmt.Errorf("missing task_id")
	}
	if s.node == nil {
		return "", fmt.Errorf("task runtime unavailable")
	}
	action = strings.ToLower(strings.TrimSpace(action))
	scope = strings.ToLower(strings.TrimSpace(scope))
	if scope != "" && scope != "once" {
		return "", fmt.Errorf("unsupported approval scope %q: mobile channel supports \"once\" only", scope)
	}
	switch action {
	case "reject":
		if err := s.node.RejectTree(ctx, taskID, "rejected from mobile channel"); err != nil {
			if errors.Is(err, core.ErrConflict) || errors.Is(err, core.ErrIllegal) {
				return "", fmt.Errorf("任务 `%s` 当前状态无法拒绝: %w", taskID, err)
			}
			return "", err
		}
		return fmt.Sprintf("已拒绝任务 `%s`。", taskID), nil
	case "approve", "":
		final, _, err := s.node.ResumeApproved(ctx, taskID)
		if err != nil {
			switch {
			case errors.Is(err, core.ErrConflict), errors.Is(err, core.ErrIllegal):
				return "", fmt.Errorf("任务 `%s` 当前状态无法批准: %w", taskID, err)
			case errors.Is(err, core.ErrApprovalNeedsChangedInput), errors.Is(err, core.ErrApprovalNeedsFollowup):
				return "", fmt.Errorf("任务 `%s` 需要补充输入后才能继续: %w", taskID, err)
			default:
				return "", err
			}
		}
		switch final.State {
		case core.StateDone:
			return fmt.Sprintf("已批准并完成任务 `%s`。", taskID), nil
		case core.StateReview:
			return fmt.Sprintf("已处理任务 `%s`，当前仍需审核。", taskID), nil
		default:
			return fmt.Sprintf("已批准任务 `%s`，当前状态：`%s`。", taskID, final.State), nil
		}
	default:
		return "", fmt.Errorf("unsupported approval action %q", action)
	}
}

func (s *daemonChannelSink) StatusSummary(ctx context.Context) (string, error) {
	var queued, running, review int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE state = 'queued'`).Scan(&queued)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE state = 'running'`).Scan(&running)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE state = 'review'`).Scan(&review)
	return fmt.Sprintf("节点：`%s`\n运行中：%d | 排队中：%d | 待审批：%d",
		s.cfg.Node.Name, running, queued, review), nil
}

func (s *daemonChannelSink) NodesSummary(_ context.Context) (string, error) {
	nodes, err := ledger.Query(s.db, "", "")
	if err != nil {
		return "", err
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].Name != nodes[j].Name {
			return nodes[i].Name < nodes[j].Name
		}
		return nodes[i].ID < nodes[j].ID
	})
	var lines []string
	for _, n := range nodes {
		lines = append(lines, fmt.Sprintf("- **%s** (`%s`) — %s", n.Name, n.ID, n.Status))
	}
	if len(lines) == 0 {
		return fmt.Sprintf("- **%s** (本机在线)", s.cfg.Node.Name), nil
	}
	return strings.Join(lines, "\n"), nil
}

func (s *daemonChannelSink) CancelSession(ctx context.Context, sessionID string) (string, error) {
	if s.node == nil {
		return "", fmt.Errorf("task runtime unavailable")
	}
	tasks, err := s.node.TaskStore().ListBySession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	seen := make(map[string]bool)
	for _, t := range tasks {
		if seen[t.TaskID] || !core.CanTransition(t.State, core.StateCancelled) {
			continue
		}
		cancelled, err := s.node.CancelTree(ctx, t.TaskID)
		if err != nil {
			if errors.Is(err, core.ErrConflict) || errors.Is(err, core.ErrIllegal) {
				continue
			}
			return "", err
		}
		for _, id := range cancelled {
			seen[id] = true
		}
	}
	return fmt.Sprintf("已取消会话 `%s` 中 %d 个活动任务。", sessionID, len(seen)), nil
}

func (s *daemonChannelSink) TranscribeAudio(_ context.Context, _ string) (string, error) {
	return "", fmt.Errorf("audio transcription requires asr endpoint configuration")
}

// runChannel implements `panda channel status|pair|unbind`.
func runChannel(args []string) {
	if len(args) == 0 {
		printChannelUsage()
		return
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "status":
		runChannelStatus(rest)
	case "login":
		runChannelLogin(rest)
	case "pair":
		runChannelPair(rest)
	case "unbind":
		runChannelUnbind(rest)
	case "-h", "--help", "help":
		printChannelUsage()
	default:
		fail(2, fmt.Sprintf("unknown channel subcommand %q (want status, login, pair, or unbind)", sub))
	}
}

func printChannelUsage() {
	fmt.Println("Usage: panda channel <status|login|pair|unbind> [flags]")
	fmt.Println("  status                     show configured mobile IM platforms and paired accounts")
	fmt.Println("  login <weixin|feishu>      scan a QR code in terminal to connect WeChat or Feishu")
	fmt.Println("  pair [--platform NAME]     generate a 6-digit pairing code (valid 5 minutes)")
	fmt.Println("  unbind <binding-id>        revoke a paired mobile account")
}

func openChannelStore(configPath string) (*config.Config, *sql.DB, *channel.Store) {
	cfg, err := config.Load(configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, err := storage.Open(cfg.Storage.DBPath)
	if err != nil {
		fatal("open storage", err)
	}
	if err := storage.Migrate(db); err != nil {
		_ = db.Close()
		fatal("migrate storage", err)
	}
	return cfg, db, channel.NewStore(db)
}

func runChannelLogin(args []string) {
	fs := flag.NewFlagSet("channel login", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	domain := fs.String("domain", "feishu", "feishu or lark (Feishu only)")
	_ = fs.Parse(reorderFlags(fs, args))

	plat := strings.ToLower(strings.TrimSpace(strings.Join(fs.Args(), " ")))
	if plat == "" {
		plat = channel.PlatformWeixin
	}
	cfg, db, store := openChannelStore(*configPath)
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	switch plat {
	case channel.PlatformWeixin, "wechat":
		qr, err := channel.StartWeixinQR(ctx, cfg.Channels.Weixin.BaseURL)
		if err != nil {
			fatal("start WeChat QR login", err)
		}
		if m, err := channel.EncodeQR(qr.QRURL); err == nil {
			fmt.Print(m.TerminalArt())
		}
		fmt.Printf("\n请打开手机微信「发现 → 扫一扫」扫描上方二维码并确认授权...\n链接：%s\n\n", qr.QRURL)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				fatal("WeChat QR login", fmt.Errorf("timed out"))
			case <-ticker.C:
				st, err := channel.PollWeixinQR(ctx, qr.BaseURL, qr.QRCode)
				if err != nil {
					continue
				}
				switch st.Status {
				case "confirmed":
					next := cfg.Channels
					next.Enabled = true
					base := st.BaseURL
					if base == "" {
						base = qr.BaseURL
					}
					next.Weixin = config.WeixinConfig{
						Enabled: true, BotToken: st.BotToken, BotID: st.BotID, OwnerUserID: st.UserID, BaseURL: base,
					}
					if err := config.UpdateChannelsSection(configWritePath(*configPath), next); err != nil {
						fatal("save config", err)
					}
					if st.UserID != "" {
						if _, err := store.UpsertBinding(ctx, channel.PlatformWeixin, st.UserID, st.UserID, "微信本人"); err != nil {
							fatal("bind weixin owner", err)
						}
					}
					fmt.Println("✓ 微信已扫码连接并自动绑定本人账号！重启 panda daemon 或 panda web 即可开始对话。")
					return
				case "expired":
					fatal("WeChat QR login", fmt.Errorf("QR code expired, please retry"))
				}
			}
		}

	case channel.PlatformFeishu, "lark":
		qr, err := channel.StartFeishuQR(ctx, *domain)
		if err != nil {
			fatal("start Feishu QR login", err)
		}
		if m, err := channel.EncodeQR(qr.VerifyURL); err == nil {
			fmt.Print(m.TerminalArt())
		}
		fmt.Printf("\n请打开手机飞书扫一扫上方二维码并确认创建机器人...\n链接：%s\n\n", qr.VerifyURL)
		ticker := time.NewTicker(time.Duration(qr.Interval) * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				fatal("Feishu QR login", fmt.Errorf("timed out"))
			case <-ticker.C:
				st, err := channel.PollFeishuQR(ctx, qr.Domain, qr.DeviceCode)
				if err != nil {
					continue
				}
				switch st.Status {
				case "confirmed":
					next := cfg.Channels
					next.Enabled = true
					next.Feishu = config.FeishuConfig{
						Enabled: true, AppID: st.AppID, AppSecret: st.AppSecret, Domain: qr.Domain,
					}
					if err := config.UpdateChannelsSection(configWritePath(*configPath), next); err != nil {
						fatal("save config", err)
					}
					if st.OpenID != "" {
						if _, err := store.UpsertBinding(ctx, channel.PlatformFeishu, st.OpenID, st.OpenID, "飞书本人"); err != nil {
							fatal("bind feishu owner", err)
						}
					}
					fmt.Printf("✓ 飞书机器人已自动创建并配置（AppID: %s）！\n", st.AppID)
					return
				case "expired":
					fatal("Feishu QR login", fmt.Errorf("QR code expired, please retry"))
				}
			}
		}

	default:
		fail(2, fmt.Sprintf("unsupported QR login platform %q (want weixin or feishu)", plat))
	}
}

func runChannelStatus(args []string) {
	fs := flag.NewFlagSet("channel status", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	jsonOut := fs.Bool("json", jsonOutput, "emit JSON")
	_ = fs.Parse(reorderFlags(fs, args))

	cfg, db, store := openChannelStore(*configPath)
	defer db.Close()

	bindings, err := store.ListBindings(context.Background())
	if err != nil {
		fatal("list channel bindings", err)
	}
	if *jsonOut {
		emitJSON(map[string]any{
			"enabled":   cfg.Channels.Enabled,
			"platforms": cfg.Channels.ActivePlatforms(),
			"bindings":  bindings,
		})
		return
	}
	fmt.Printf("Channels enabled: %v\n", cfg.Channels.Enabled)
	fmt.Printf("Active platforms: %s\n", strings.Join(cfg.Channels.ActivePlatforms(), ", "))
	if len(bindings) == 0 {
		fmt.Println("Paired accounts:  (none — run `panda channel pair` to link your phone)")
		return
	}
	fmt.Println("Paired accounts:")
	for _, b := range bindings {
		fmt.Printf("  %-14s %-10s user=%-20s name=%q\n", b.BindingID, b.Platform, b.ExternalUserID, b.DisplayName)
	}
}

func runChannelPair(args []string) {
	fs := flag.NewFlagSet("channel pair", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	platform := fs.String("platform", "", "optional platform restriction (feishu|wecom|qq|dingtalk|telegram)")
	jsonOut := fs.Bool("json", jsonOutput, "emit JSON")
	_ = fs.Parse(reorderFlags(fs, args))

	_, db, store := openChannelStore(*configPath)
	defer db.Close()

	pc, err := store.CreatePairingCode(context.Background(), strings.ToLower(strings.TrimSpace(*platform)), channel.DefaultPairingTTL)
	if err != nil {
		fatal("create pairing code", err)
	}
	if *jsonOut {
		emitJSON(pc)
		return
	}
	fmt.Printf("\n  Pairing code: %s  (expires in 5 minutes)\n\n", pc.Code)
	fmt.Printf("  Send `/pair %s` to your OpenPanda bot on Feishu, WeCom/WeChat, QQ, DingTalk, or Telegram.\n\n", pc.Code)
}

func runChannelUnbind(args []string) {
	fs := flag.NewFlagSet("channel unbind", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	_ = fs.Parse(reorderFlags(fs, args))
	id := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if id == "" {
		fail(2, "usage: panda channel unbind <binding-id>")
	}
	_, db, store := openChannelStore(*configPath)
	defer db.Close()

	if err := store.RevokeBinding(context.Background(), id); err != nil {
		fatal("revoke binding", err)
	}
	fmt.Printf("Revoked channel binding %s.\n", id)
}
