// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	egoResultPrefix = "__OPENPANDA_EGO_JSON__:"
	defaultSpaceTTL = 30 * time.Minute
)

// EgoDriver implements BrowserDriver against the ego-browser (ego-lite) CLI
// v2.2+ protocol (`ego-browser nodejs` reading an ESM script from stdin).
type EgoDriver struct {
	binPath string
	now     func() time.Time

	mu     sync.Mutex
	spaces map[string]TaskSpace
}

// DiscoverEgoBinary locates the ego-browser CLI via OPENPANDA_EGO_BROWSER,
// PATH, or ~/.local/bin/ego-browser.
func DiscoverEgoBinary() (string, error) {
	if env := strings.TrimSpace(os.Getenv("OPENPANDA_EGO_BROWSER")); env != "" {
		if st, err := os.Stat(env); err == nil && !st.IsDir() {
			return env, nil
		}
		return "", fmt.Errorf("%w: OPENPANDA_EGO_BROWSER=%q not found", ErrBrowserUnavailable, env)
	}
	if p, err := exec.LookPath("ego-browser"); err == nil {
		return p, nil
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidate := filepath.Join(home, ".local", "bin", "ego-browser")
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: ego-browser binary not found on PATH or ~/.local/bin", ErrBrowserUnavailable)
}

// NewEgoDriver constructs an EgoDriver using binPath (or auto-discovery when empty).
func NewEgoDriver(binPath string) (*EgoDriver, error) {
	if strings.TrimSpace(binPath) == "" {
		var err error
		binPath, err = DiscoverEgoBinary()
		if err != nil {
			return nil, err
		}
	}
	return &EgoDriver{
		binPath: binPath,
		now:     time.Now,
		spaces:  make(map[string]TaskSpace),
	}, nil
}

func (d *EgoDriver) Name() string { return "ego" }

func (d *EgoDriver) Capabilities() BrowserCapabilities {
	return BrowserCapabilities{
		Name:             "ego",
		TaskSpace:        true,
		SharedLogin:      true,
		HandOff:          true,
		SemanticSnapshot: true,
	}
}

func (d *EgoDriver) OpenTaskSpace(ctx context.Context, opts TaskSpaceOptions) (TaskSpace, error) {
	if len(opts.AllowedDomains) == 0 {
		return TaskSpace{}, fmt.Errorf("%w: TaskSpace requires at least one allowed domain", ErrDomainNotAllowed)
	}
	goal := strings.TrimSpace(opts.Goal)
	if goal == "" {
		goal = "openpanda-work"
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = defaultSpaceTTL
	}
	goalJSON, _ := json.Marshal(goal)
	script := fmt.Sprintf(`
const task = await taskSpace(%s);
console.log(%q + JSON.stringify({ spaceId: String(task.spaceId), name: task.name }));
`, string(goalJSON), egoResultPrefix)

	var resp struct {
		SpaceID string `json:"spaceId"`
		Name    string `json:"name"`
	}
	if err := d.runScript(ctx, script, &resp); err != nil {
		return TaskSpace{}, err
	}
	if resp.SpaceID == "" {
		return TaskSpace{}, fmt.Errorf("work/ego: missing spaceId in response")
	}

	now := d.now()
	ts := TaskSpace{
		ID:             resp.SpaceID,
		Driver:         d.Name(),
		Goal:           goal,
		AllowedDomains: append([]string(nil), opts.AllowedDomains...),
		ReadOnly:       opts.ReadOnly,
		CreatedAt:      now,
		ExpiresAt:      now.Add(ttl),
	}
	d.mu.Lock()
	d.spaces[ts.ID] = ts
	d.mu.Unlock()
	return ts, nil
}

func (d *EgoDriver) NavigateAndSnapshot(ctx context.Context, spaceID, targetURL string) (PageSnapshot, error) {
	d.mu.Lock()
	ts, ok := d.spaces[spaceID]
	d.mu.Unlock()
	if !ok {
		return PageSnapshot{}, fmt.Errorf("%w: %s", ErrSpaceNotFound, spaceID)
	}
	if err := ValidateAllowedURL(targetURL, ts.AllowedDomains); err != nil {
		return PageSnapshot{}, err
	}
	idExpr := jsSpaceIDExpr(spaceID)
	urlJSON, _ := json.Marshal(targetURL)
	script := fmt.Sprintf(`
const task = await taskSpace(%s);
const page = (await task.pages())[0] ?? (await task.adopt((await task.tabs())[0].page));
await page.goto(%s);
const snap = await page.snapshot();
const url = await page.url();
const title = await page.title();
console.log(%q + JSON.stringify({ url, title, tree: String(snap) }));
`, idExpr, string(urlJSON), egoResultPrefix)

	var resp struct {
		URL   string `json:"url"`
		Title string `json:"title"`
		Tree  string `json:"tree"`
	}
	if err := d.runScript(ctx, script, &resp); err != nil {
		return PageSnapshot{}, err
	}
	return PageSnapshot{
		URL:        resp.URL,
		Title:      resp.Title,
		Tree:       resp.Tree,
		CapturedAt: d.now(),
	}, nil
}

func (d *EgoDriver) HandOff(ctx context.Context, spaceID, reason string) (HandOffTicket, error) {
	d.mu.Lock()
	ts, ok := d.spaces[spaceID]
	d.mu.Unlock()
	if !ok {
		return HandOffTicket{}, fmt.Errorf("%w: %s", ErrSpaceNotFound, spaceID)
	}
	idExpr := jsSpaceIDExpr(spaceID)
	script := fmt.Sprintf(`
const task = await taskSpace(%s);
const page = (await task.pages())[0];
const url = page ? await page.url() : "";
await task.handOff();
console.log(%q + JSON.stringify({ url }));
`, idExpr, egoResultPrefix)

	var resp struct {
		URL string `json:"url"`
	}
	if err := d.runScript(ctx, script, &resp); err != nil {
		return HandOffTicket{}, err
	}
	d.mu.Lock()
	ts.HandedOff = true
	d.spaces[spaceID] = ts
	d.mu.Unlock()
	return HandOffTicket{
		SpaceID:   spaceID,
		URL:       resp.URL,
		Reason:    strings.TrimSpace(reason),
		CreatedAt: d.now(),
	}, nil
}

func (d *EgoDriver) CloseTaskSpace(ctx context.Context, spaceID string) error {
	d.mu.Lock()
	_, ok := d.spaces[spaceID]
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %s", ErrSpaceNotFound, spaceID)
	}
	idExpr := jsSpaceIDExpr(spaceID)
	script := fmt.Sprintf(`
const task = await taskSpace(%s);
await task.finish({ keep: [] });
console.log(%q + JSON.stringify({ closed: true }));
`, idExpr, egoResultPrefix)

	var resp struct {
		Closed bool `json:"closed"`
	}
	if err := d.runScript(ctx, script, &resp); err != nil {
		return err
	}
	d.mu.Lock()
	delete(d.spaces, spaceID)
	d.mu.Unlock()
	return nil
}

// ReapExpired closes any tracked TaskSpace past its TTL (Speculative Workspace GC).
func (d *EgoDriver) ReapExpired(ctx context.Context) int {
	now := d.now()
	d.mu.Lock()
	var expired []string
	for id, ts := range d.spaces {
		if !ts.ExpiresAt.IsZero() && now.After(ts.ExpiresAt) {
			expired = append(expired, id)
		}
	}
	d.mu.Unlock()
	closed := 0
	for _, id := range expired {
		if err := d.CloseTaskSpace(ctx, id); err == nil {
			closed++
		}
	}
	return closed
}

func (d *EgoDriver) runScript(ctx context.Context, script string, out any) error {
	cmd := exec.CommandContext(ctx, d.binPath, "nodejs", "-e", script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("work/ego: %w (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	}
	// ego-browser v2.2+ may emit script console.log output on stderr; scan both streams.
	combined := stdout.String() + "\n" + stderr.String()
	for _, line := range strings.Split(combined, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, egoResultPrefix) {
			payload := strings.TrimPrefix(line, egoResultPrefix)
			if err := json.Unmarshal([]byte(payload), out); err != nil {
				return fmt.Errorf("work/ego: parse response json: %w", err)
			}
			return nil
		}
	}
	return fmt.Errorf("work/ego: missing structured result marker in output (stdout=%q stderr=%q)",
		strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()))
}

func jsSpaceIDExpr(spaceID string) string {
	if n, err := strconv.Atoi(spaceID); err == nil {
		return strconv.Itoa(n)
	}
	b, _ := json.Marshal(spaceID)
	return string(b)
}
