// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/notify"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// runTray implements the lightweight zero-CGO desktop tray & global
// quick-capture helper (per ADR-001 Decision B: PWA install + lightweight
// native helper, keeping the core panda binary strictly CGO_ENABLED=0).
//
//	panda tray                   # start proactive notification / tray helper
//	panda tray capture [text]    # native OS prompt or direct 0.5s quick capture
//	panda tray install           # install OS desktop quick-capture launcher
func runTray(args []string) {
	verb := "start"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		verb = args[0]
		rest = args[1:]
	}
	switch verb {
	case "capture":
		runTrayCapture(rest)
	case "install":
		runTrayInstall(rest)
	case "start":
		runTrayStart(rest)
	default:
		trayUsage()
	}
}

func trayUsage() {
	fmt.Fprintln(os.Stderr, "usage: panda tray [start|capture [text]|install] [--config path]")
}

func runTrayCapture(args []string) {
	fs := flag.NewFlagSet("tray capture", flag.ExitOnError)
	cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
	fs.Parse(reorderFlags(fs, args))

	text := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if text == "" {
		prompted, err := promptOSQuickCapture()
		if err != nil {
			fatal("tray capture prompt", err)
		}
		text = strings.TrimSpace(prompted)
		if text == "" {
			return
		}
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fatal("load config", err)
	}

	// Fast path: post directly to running local `panda web` panel when reachable.
	if resp, ok := postTrayCaptureToPanel(cfg, text); ok {
		if jsonOutput {
			fmt.Println(resp)
			return
		}
		notifyOS("OpenPanda", "已记录至 10 年记忆库")
		fmt.Println("captured via local panel")
		return
	}

	// Offline fallback: write straight into local SQLite LongTermStore (S0-guarded).
	_, db, closeDB := openV020DB(*cfgPath)
	defer closeDB()
	ctx := context.Background()
	lt := memory.NewLongTermStore(db)
	payloadJSON, _ := json.Marshal(map[string]string{"text": text})
	ev, err := lt.AppendEvent(ctx, "quick_capture", "user", "user_direct", string(payloadJSON))
	if err != nil {
		if errors.Is(err, security.ErrS0Blocked) {
			fatal("tray capture blocked", err)
		}
		fatal("tray capture event", err)
	}
	matched, _, _ := intent.NewStore(db).MatchOpportunityHybrid(ctx, lt, text, time.Now())
	linkedIDs := make([]string, 0, len(matched))
	for _, m := range matched {
		linkedIDs = append(linkedIDs, m.ID)
	}
	linkedJSON, _ := json.Marshal(linkedIDs)
	ep, err := lt.RecordEpisode(ctx, memory.Episode{
		Granularity:     "capture",
		Summary:         text,
		LinkedIntentIDs: string(linkedJSON),
		SourceEventIDs:  `["` + ev.EventID + `"]`,
	})
	if err != nil {
		fatal("tray capture episode", err)
	}
	if jsonOutput {
		emitJSON(map[string]any{"ok": true, "event_id": ev.EventID, "episode": ep, "matched_intents": matched})
		return
	}
	notifyOS("OpenPanda", "已离线记录至 10 年记忆库")
	fmt.Printf("captured offline event=%s matched_intents=%d\n", ev.EventID, len(matched))
}

func runTrayInstall(args []string) {
	fs := flag.NewFlagSet("tray install", flag.ExitOnError)
	dirFlag := fs.String("dir", "", "optional target directory for desktop launcher")
	fs.Parse(reorderFlags(fs, args))

	exe, err := os.Executable()
	if err != nil {
		exe = "panda"
	}
	path, hint, err := installTrayLauncher(*dirFlag, exe)
	if err != nil {
		fatal("tray install", err)
	}
	if jsonOutput {
		emitJSON(map[string]any{"ok": true, "launcher_path": path, "hint": hint})
		return
	}
	fmt.Printf("installed desktop quick-capture helper: %s\n%s\n", path, hint)
}

// desktopExecQuote quotes a path for a freedesktop.org .desktop Exec= field,
// escaping field-code % signs and shell/desktop-entry metacharacters.
func desktopExecQuote(exe string) string {
	s := strings.ReplaceAll(exe, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "`", "\\`")
	s = strings.ReplaceAll(s, "$", `\$`)
	s = strings.ReplaceAll(s, "%", "%%")
	return `"` + s + `"`
}

func installTrayLauncher(overrideDir, exe string) (string, string, error) {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		dir := overrideDir
		if dir == "" {
			dir = filepath.Join(home, "Applications")
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", "", err
		}
		p := filepath.Join(dir, "OpenPanda Quick Capture.command")
		content := fmt.Sprintf("#!/bin/sh\nexec %q tray capture\n", exe)
		if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
			return "", "", err
		}
		return p, "Bind this script in macOS Shortcuts / Automator (e.g. Cmd+Shift+Space) for instant global capture.", nil
	case "windows":
		dir := overrideDir
		if dir == "" {
			dir = filepath.Join(os.Getenv("APPDATA"), "Microsoft", "Windows", "Start Menu", "Programs")
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", "", err
		}
		p := filepath.Join(dir, "OpenPanda-Quick-Capture.cmd")
		content := fmt.Sprintf("@echo off\r\n\"%s\" tray capture\r\n", escapeWindowsBatchValue(exe))
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return "", "", err
		}
		return p, "Assign a Windows shortcut key (e.g. Ctrl+Alt+P) in the launcher Properties dialog.", nil
	default:
		dir := overrideDir
		if dir == "" {
			dir = filepath.Join(home, ".local", "share", "applications")
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", "", err
		}
		p := filepath.Join(dir, "openpanda-capture.desktop")
		content := fmt.Sprintf("[Desktop Entry]\nType=Application\nName=OpenPanda Quick Capture\nExec=%s tray capture\nTerminal=false\nCategories=Utility;\n", desktopExecQuote(exe))
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return "", "", err
		}
		return p, "Bind `panda tray capture` to a global hotkey in your desktop environment settings.", nil
	}
}

func runTrayStart(args []string) {
	fs := flag.NewFlagSet("tray start", flag.ExitOnError)
	cfgPath := fs.String("config", cliConfigPath, "path to config.yaml")
	interval := fs.Duration("interval", 30*time.Second, "poll interval for new proactive cards")
	withWeb := fs.Bool("with-web", false, "ensure local `panda web --daemon` is running before polling")
	openUI := fs.Bool("open-browser", false, "open the web console in the default browser once reachable")
	fs.Parse(reorderFlags(fs, args))
	if *interval <= 0 {
		fatal("tray start", errors.New("--interval must be positive"))
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fatal("load config", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *withWeb {
		ensureLocalWebRunning(ctx, cfg, *cfgPath, *openUI)
	}

	// On Windows, also launch a zero-CGO PowerShell System.Windows.Forms.NotifyIcon
	// system tray icon in the background so the user gets a native tray menu.
	if runtime.GOOS == "windows" {
		if exe, err := os.Executable(); err == nil {
			go launchWindowsTrayIcon(ctx, exe, trayPanelBaseURL(cfg))
		}
	}

	fmt.Printf("OpenPanda desktop tray helper active (polling %s every %s; Ctrl+C to stop)\n", trayPanelBaseURL(cfg), *interval)
	seen := newTraySeenSet(traySeenMax)
	poll := func() {
		cards := fetchPendingCardsForTray(ctx, cfg)
		for _, c := range cards {
			if !seen.Add(c.CardID) {
				continue
			}
			notifyOS("OpenPanda · "+c.Title, c.Summary)
		}
	}
	poll()
	ticker := time.NewTicker(*interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			poll()
		}
	}
}

type trayCardBrief struct {
	CardID  string `json:"card_id"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
}

func trayPanelBaseURL(cfg *config.Config) string {
	addr := strings.TrimSpace(cfg.Network.PanelAddr)
	if addr == "" {
		addr = "127.0.0.1:7840"
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	if strings.HasPrefix(addr, "0.0.0.0:") {
		addr = "127.0.0.1:" + strings.TrimPrefix(addr, "0.0.0.0:")
	}
	if !strings.HasPrefix(addr, "http://") && !strings.HasPrefix(addr, "https://") {
		addr = "http://" + addr
	}
	return strings.TrimRight(addr, "/")
}

const (
	trayMaxHTTPBodyBytes = 1 << 20
	traySeenMax          = 4096
)

type traySeenSet struct {
	cap   int
	order []string
	items map[string]struct{}
}

func newTraySeenSet(max int) *traySeenSet {
	if max <= 0 {
		max = traySeenMax
	}
	return &traySeenSet{cap: max, items: make(map[string]struct{})}
}

// Add inserts id and returns true when it was not already tracked, evicting
// oldest entries once cap is reached so memory stays bounded.
func (s *traySeenSet) Add(id string) bool {
	if _, ok := s.items[id]; ok {
		return false
	}
	for len(s.items) >= s.cap && len(s.order) > 0 {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.items, oldest)
	}
	s.items[id] = struct{}{}
	s.order = append(s.order, id)
	return true
}

func postTrayCaptureToPanel(cfg *config.Config, text string) (string, bool) {
	body, _ := json.Marshal(map[string]string{"text": text})
	req, err := http.NewRequest(http.MethodPost, trayPanelBaseURL(cfg)+"/api/assistant/capture", bytes.NewReader(body))
	if err != nil {
		return "", false
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(cfg.Network.PanelToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	cl := &http.Client{Timeout: 3 * time.Second}
	resp, err := cl.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(io.LimitReader(resp.Body, trayMaxHTTPBodyBytes))
	if resp.StatusCode == http.StatusUnprocessableEntity {
		fatal("tray capture blocked", errors.New("S0 secret material blocked"))
	}
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	return strings.TrimSpace(buf.String()), true
}

func fetchPendingCardsForTray(ctx context.Context, cfg *config.Config) []trayCardBrief {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, trayPanelBaseURL(cfg)+"/api/assistant/pulse", nil)
	if err != nil {
		return nil
	}
	if tok := strings.TrimSpace(cfg.Network.PanelToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	cl := &http.Client{Timeout: 4 * time.Second}
	resp, err := cl.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var payload struct {
		Cards []trayCardBrief `json:"cards"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, trayMaxHTTPBodyBytes)).Decode(&payload) != nil {
		return nil
	}
	return payload.Cards
}

func promptOSQuickCapture() (string, error) {
	switch runtime.GOOS {
	case "darwin":
		cmd := exec.Command("osascript", "-e", `text returned of (display dialog "OpenPanda 极速投喂（想法 / 链接 / 提醒）：" default answer "" with title "OpenPanda Quick Capture")`)
		out, err := cmd.Output()
		if err != nil {
			return "", nil // user cancelled
		}
		return strings.TrimSpace(string(out)), nil
	case "windows":
		ps := `Add-Type -AssemblyName Microsoft.VisualBasic; [Microsoft.VisualBasic.Interaction]::InputBox('OpenPanda Quick Capture:', 'OpenPanda', '')`
		out, err := exec.Command("powershell", "-NoProfile", "-Command", ps).Output()
		if err != nil {
			return "", nil
		}
		return strings.TrimSpace(string(out)), nil
	default:
		if p, err := exec.LookPath("zenity"); err == nil {
			out, err := exec.Command(p, "--entry", "--title=OpenPanda Quick Capture", "--text=Capture a thought, link, or reminder:").Output()
			if err != nil {
				return "", nil
			}
			return strings.TrimSpace(string(out)), nil
		}
		return "", errors.New("pass capture text as an argument (`panda tray capture \"...\"`) or install zenity")
	}
}

func notifyOS(title, body string) {
	notify.OS(title, body)
}

func launchWindowsTrayIcon(ctx context.Context, exe, panelURL string) {
	ps := `
Add-Type -AssemblyName System.Windows.Forms
$icon = New-Object System.Windows.Forms.NotifyIcon
$icon.Icon = [System.Drawing.SystemIcons]::Application
$icon.Text = "OpenPanda Assistant"
$menu = New-Object System.Windows.Forms.ContextMenuStrip
$open = $menu.Items.Add("Open OpenPanda")
$open.Add_Click({ Start-Process -FilePath $env:PANDA_TRAY_URL })
$cap = $menu.Items.Add("Quick Capture")
$cap.Add_Click({ Start-Process -FilePath $env:PANDA_TRAY_EXE -ArgumentList "tray","capture" })
$quit = $menu.Items.Add("Exit Tray")
$quit.Add_Click({ $icon.Visible = $false; [System.Windows.Forms.Application]::Exit() })
$icon.ContextMenuStrip = $menu
$icon.Visible = $true
[System.Windows.Forms.Application]::Run()
`
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-STA", "-Command", ps)
	cmd.Env = append(os.Environ(), "PANDA_TRAY_URL="+panelURL, "PANDA_TRAY_EXE="+exe)
	_ = cmd.Run()
}

// ensureLocalWebRunning checks if the local web console is reachable; if not,
// it spawns `panda web --daemon --no-browser` so desktop tray launches (macOS
// .app Finder launch or Windows installer autostart) never poll a dead port.
func ensureLocalWebRunning(ctx context.Context, cfg *config.Config, cfgPath string, openUI bool) {
	base := trayPanelBaseURL(cfg)
	cl := &http.Client{Timeout: 1500 * time.Millisecond}
	reachable := func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/version", nil)
		if err != nil {
			return false
		}
		resp, err := cl.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode > 0 && resp.StatusCode < 500
	}
	if !reachable() {
		if exe, err := os.Executable(); err == nil {
			webArgs := []string{"web", "--daemon", "--no-browser"}
			if strings.TrimSpace(cfgPath) != "" {
				webArgs = append(webArgs, "--config", cfgPath)
			}
			cmd := exec.Command(exe, webArgs...)
			if err := cmd.Start(); err == nil {
				go func() { _ = cmd.Wait() }()
			}
			for i := 0; i < 16; i++ {
				select {
				case <-ctx.Done():
					return
				case <-time.After(300 * time.Millisecond):
				}
				if reachable() {
					break
				}
			}
		}
	}
	if openUI {
		target := base
		if reloaded, err := config.Load(cfgPath); err == nil && strings.TrimSpace(reloaded.Network.PanelToken) != "" {
			target = base + "/?token=" + url.QueryEscape(reloaded.Network.PanelToken)
		} else if strings.TrimSpace(cfg.Network.PanelToken) != "" {
			target = base + "/?token=" + url.QueryEscape(cfg.Network.PanelToken)
		}
		openBrowser(target)
	}
}
