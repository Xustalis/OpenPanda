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
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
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
	if err := ctx.Err(); err != nil {
		_ = d.closeRemoteSpace(ctx, resp.SpaceID)
		return TaskSpace{}, err
	}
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
	if !ts.ExpiresAt.IsZero() && d.now().After(ts.ExpiresAt) {
		return PageSnapshot{}, fmt.Errorf("%w: taskspace %s expired", ErrSpaceNotFound, spaceID)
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
	if err := ValidateAllowedURL(resp.URL, ts.AllowedDomains); err != nil {
		return PageSnapshot{}, fmt.Errorf("work/ego: post-redirect URL blocked: %w", err)
	}
	return PageSnapshot{
		URL:        resp.URL,
		Title:      resp.Title,
		Tree:       resp.Tree,
		CapturedAt: d.now(),
	}, nil
}

// PerformAction executes a safe co-browsing action (click, fill, select, press,
// scroll, extract_links, snapshot) inside an open ego-browser TaskSpace.
// Enforces ReadOnly protection, S0 secret blocking, and mandatory human HandOff
// at password/payment/CAPTCHA/final-submission boundaries.
func (d *EgoDriver) PerformAction(ctx context.Context, spaceID string, act BrowserAction) (PageSnapshot, error) {
	d.mu.Lock()
	ts, ok := d.spaces[spaceID]
	d.mu.Unlock()
	if !ok {
		return PageSnapshot{}, fmt.Errorf("%w: %s", ErrSpaceNotFound, spaceID)
	}
	if !ts.ExpiresAt.IsZero() && d.now().After(ts.ExpiresAt) {
		return PageSnapshot{}, fmt.Errorf("%w: taskspace %s expired", ErrSpaceNotFound, spaceID)
	}

	kind := strings.ToLower(strings.TrimSpace(act.Kind))
	if kind == "" {
		kind = "snapshot"
	}
	isMutating := kind == "click" || kind == "fill" || kind == "select" || kind == "press"
	if isMutating {
		if ts.ReadOnly {
			return PageSnapshot{}, fmt.Errorf("%w: action %q denied", ErrReadOnlyTaskSpace, kind)
		}
		if security.ClassifySensitivity(act.Value) == security.SensitivityS0 {
			return PageSnapshot{}, security.ErrS0Blocked
		}
		if isSensitiveBrowserBoundary(act.Selector, act.Value) {
			return PageSnapshot{}, fmt.Errorf("%w: selector=%q", ErrSensitiveActionRequiresHandOff, act.Selector)
		}
	}

	idExpr := jsSpaceIDExpr(spaceID)
	selJSON, _ := json.Marshal(strings.TrimSpace(act.Selector))
	valJSON, _ := json.Marshal(act.Value)

	var guardJS string
	if isMutating && strings.TrimSpace(act.Selector) != "" {
		guardJS = fmt.Sprintf(`
const targetEl = page.locator(%s).first();
const elMeta = await targetEl.evaluate((el) => ({
  type: String(el.getAttribute?.("type") || "").toLowerCase(),
  autocomplete: String(el.getAttribute?.("autocomplete") || "").toLowerCase(),
  name: String(el.getAttribute?.("name") || "").toLowerCase(),
  id: String(el.getAttribute?.("id") || "").toLowerCase(),
  ariaLabel: String(el.getAttribute?.("aria-label") || "").toLowerCase(),
  placeholder: String(el.getAttribute?.("placeholder") || "").toLowerCase(),
})).catch(() => ({ type: "", autocomplete: "", name: "", id: "", ariaLabel: "", placeholder: "" }));
const metaText = Object.values(elMeta).join(" ");
if (
  elMeta.type === "password" ||
  elMeta.autocomplete.includes("password") ||
  elMeta.autocomplete.includes("one-time-code") ||
  elMeta.autocomplete.includes("cc-") ||
  /(password|passwd|cvv|cvc|credit-card|card-number|card_number|cardnumber|one-time-code|passcode|captcha|turnstile|recaptcha|hcaptcha|pay-now|confirm-payment|place-order|wire-transfer|\b(?:otp|2fa|mfa|totp|ssn|iban)\b|付款|支付|验证码|确认转账|密码|银行卡|身份证|安全码|动态码|提交订单|确认支付|转账|提现)/i.test(metaText)
) {
  console.log(%q + JSON.stringify({ sensitiveBlocked: true, reason: "element attributes indicate sensitive boundary" }));
  return;
}
`, string(selJSON), egoResultPrefix)
	}

	var opJS string
	switch kind {
	case "click":
		if strings.TrimSpace(act.Selector) == "" {
			return PageSnapshot{}, fmt.Errorf("work/ego: click requires selector")
		}
		opJS = guardJS + fmt.Sprintf(`await page.locator(%s).first().click({ timeout: 10000 });`, string(selJSON))
	case "fill":
		if strings.TrimSpace(act.Selector) == "" {
			return PageSnapshot{}, fmt.Errorf("work/ego: fill requires selector")
		}
		opJS = guardJS + fmt.Sprintf(`await page.locator(%s).first().fill(%s, { timeout: 10000 });`, string(selJSON), string(valJSON))
	case "select":
		if strings.TrimSpace(act.Selector) == "" {
			return PageSnapshot{}, fmt.Errorf("work/ego: select requires selector")
		}
		opJS = guardJS + fmt.Sprintf(`await page.locator(%s).first().selectOption(%s, { timeout: 10000 });`, string(selJSON), string(valJSON))
	case "press":
		key := strings.TrimSpace(act.Value)
		if key == "" {
			key = "Enter"
		}
		keyJSON, _ := json.Marshal(key)
		if strings.TrimSpace(act.Selector) != "" {
			opJS = guardJS + fmt.Sprintf(`await page.locator(%s).first().press(%s, { timeout: 10000 });`, string(selJSON), string(keyJSON))
		} else {
			opJS = fmt.Sprintf(`await page.keyboard.press(%s);`, string(keyJSON))
		}
	case "scroll":
		dy := 700
		if strings.EqualFold(strings.TrimSpace(act.Value), "up") {
			dy = -700
		}
		opJS = fmt.Sprintf(`await page.evaluate((delta) => window.scrollBy(0, delta), %d);`, dy)
	case "extract_links":
		opJS = `const links = await page.evaluate(() => Array.from(document.querySelectorAll('a[href]')).slice(0, 40).map(a => (a.innerText || '').trim().slice(0, 80) + ' -> ' + a.href)); extraTree = links.join('\n');`
	case "snapshot":
		opJS = ""
	default:
		return PageSnapshot{}, fmt.Errorf("work/ego: unsupported browser action %q", act.Kind)
	}

	script := fmt.Sprintf(`
await (async () => {
const task = await taskSpace(%s);
const page = (await task.pages())[0] ?? (await task.adopt((await task.tabs())[0].page));
let extraTree = "";
%s
const snap = extraTree || String(await page.snapshot());
const url = await page.url();
const title = await page.title();
console.log(%q + JSON.stringify({ url, title, tree: snap }));
})();
`, idExpr, opJS, egoResultPrefix)

	var resp struct {
		URL              string `json:"url"`
		Title            string `json:"title"`
		Tree             string `json:"tree"`
		SensitiveBlocked bool   `json:"sensitiveBlocked"`
		Reason           string `json:"reason"`
	}
	if err := d.runScript(ctx, script, &resp); err != nil {
		return PageSnapshot{}, err
	}
	if resp.SensitiveBlocked {
		return PageSnapshot{}, fmt.Errorf("%w: selector=%q (%s)", ErrSensitiveActionRequiresHandOff, act.Selector, resp.Reason)
	}
	if err := ValidateAllowedURL(resp.URL, ts.AllowedDomains); err != nil {
		return PageSnapshot{}, fmt.Errorf("work/ego: post-action URL blocked: %w", err)
	}
	return PageSnapshot{
		URL:        resp.URL,
		Title:      resp.Title,
		Tree:       resp.Tree,
		CapturedAt: d.now(),
	}, nil
}

var (
	sensitiveSelectorWordRe = regexp.MustCompile(`\b(?:ssn|iban|cvc|otp|2fa|mfa|totp|login|signin|auth)\b`)
	sensitiveValueWordRe    = regexp.MustCompile(`\b(?:ssn|iban|cvc|otp|2fa|mfa|totp)\b`)
	sensitiveSharedKeywords = []string{
		"password", "passwd", "passcode", "cvv", "credit-card", "creditcard",
		"cardnumber", "card-number", "card_number", "cc-number", "cc-csc", "cc-exp",
		"one-time-code", "current-password", "new-password", "bank-account",
		"api-key", "api_key", "apikey", "2-factor",
		"captcha", "turnstile", "recaptcha", "hcaptcha",
		"pay-now", "confirm-payment", "place-order", "submit-order",
		"confirm-order", "complete-purchase", "wire-transfer", "delete-account",
		"付款", "支付", "验证码", "确认转账", "密码", "银行卡", "身份证",
		"安全码", "动态码", "提交订单", "确认支付", "转账", "提现", "注销",
	}
	sensitiveSelectorOnlyKeywords = []string{"sign-in", "登录"}
)

func isSensitiveBrowserBoundary(selector, value string) bool {
	sel := strings.ToLower(selector)
	for _, kw := range sensitiveSharedKeywords {
		if strings.Contains(sel, kw) {
			return true
		}
	}
	for _, kw := range sensitiveSelectorOnlyKeywords {
		if strings.Contains(sel, kw) {
			return true
		}
	}
	if sensitiveSelectorWordRe.MatchString(sel) {
		return true
	}
	// Do not match ordinary query terms like login/auth/signin/登录 inside
	// typed input values; inspect values only for unambiguous secret, payment,
	// or irreversible-action boundaries.
	val := strings.ToLower(value)
	if val == "" {
		return false
	}
	for _, kw := range sensitiveSharedKeywords {
		if strings.Contains(val, kw) {
			return true
		}
	}
	return sensitiveValueWordRe.MatchString(val)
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

const egoCloseTimeout = 5 * time.Second

func (d *EgoDriver) closeRemoteSpace(ctx context.Context, spaceID string) error {
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), egoCloseTimeout)
	defer cancel()
	idExpr := jsSpaceIDExpr(spaceID)
	script := fmt.Sprintf(`
const task = await taskSpace(%s);
await task.finish({ keep: [] });
console.log(%q + JSON.stringify({ closed: true }));
`, idExpr, egoResultPrefix)

	var resp struct {
		Closed bool `json:"closed"`
	}
	return d.runScript(closeCtx, script, &resp)
}

func isEgoSpaceGoneError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{"not found", "already closed", "no such space", "does not exist", "unknown space", "space closed"} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func (d *EgoDriver) CloseTaskSpace(ctx context.Context, spaceID string) error {
	d.mu.Lock()
	_, ok := d.spaces[spaceID]
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %s", ErrSpaceNotFound, spaceID)
	}
	err := d.closeRemoteSpace(ctx, spaceID)
	if err == nil || isEgoSpaceGoneError(err) {
		d.mu.Lock()
		delete(d.spaces, spaceID)
		d.mu.Unlock()
	}
	return err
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

func filteredSubprocessEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, entry := range env {
		k, _, ok := strings.Cut(entry, "=")
		if !ok || isSecretEnvKey(k) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func isSecretEnvKey(k string) bool {
	u := strings.ToUpper(strings.TrimSpace(k))
	if u == "" || u == "OPENPANDA_EGO_BROWSER" || u == "XAUTHORITY" || u == "SSH_AUTH_SOCK" {
		return false
	}
	if strings.HasPrefix(u, "OPENPANDA_") && (strings.Contains(u, "KEY") || strings.Contains(u, "TOKEN") || strings.Contains(u, "SECRET") || strings.Contains(u, "PASS")) {
		return true
	}
	for _, suffix := range []string{"_API_KEY", "_KEY", "_TOKEN", "_SECRET", "_PASSWORD", "_PASSWD", "_CREDENTIAL", "_CREDENTIALS", "_AUTH_TOKEN", "_ACCESS_KEY", "_PRIVATE_KEY"} {
		if strings.HasSuffix(u, suffix) {
			return true
		}
	}
	switch u {
	case "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GOOGLE_API_KEY", "GEMINI_API_KEY",
		"DEEPSEEK_API_KEY", "AZURE_OPENAI_API_KEY", "AWS_SECRET_ACCESS_KEY",
		"AWS_SESSION_TOKEN", "AWS_ACCESS_KEY_ID", "GITHUB_TOKEN", "GH_TOKEN",
		"GITLAB_TOKEN", "NPM_TOKEN", "SLACK_TOKEN", "DISCORD_TOKEN",
		"TELEGRAM_BOT_TOKEN", "COOKIE", "AUTHORIZATION":
		return true
	}
	return false
}

func (d *EgoDriver) runScript(ctx context.Context, script string, out any) error {
	cmd := exec.CommandContext(ctx, d.binPath, "nodejs", "-e", script)
	cmd.Env = filteredSubprocessEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("work/ego: %w (stderr: %s)", err, security.Redact(strings.TrimSpace(stderr.String())))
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
		security.Redact(strings.TrimSpace(stdout.String())), security.Redact(strings.TrimSpace(stderr.String())))
}

func jsSpaceIDExpr(spaceID string) string {
	if n, err := strconv.Atoi(spaceID); err == nil {
		return strconv.Itoa(n)
	}
	b, _ := json.Marshal(spaceID)
	return string(b)
}
