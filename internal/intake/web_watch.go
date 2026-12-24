// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

// WebWatcher monitors targeted announcement pages (e.g. competition notices,
// release pages) around active Intents and emits a tainted SensorySignal only
// when normalized text changes.
type WebWatcher struct {
	client  *http.Client
	guarded bool
	mu      sync.Mutex
	hashes  map[string]string
}

func defaultWebWatchClient() *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			Proxy:       security.ProxyForRequest,
			DialContext: security.GuardedDialContext(&net.Dialer{Timeout: 10 * time.Second}),
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("web_watch: too many redirects")
			}
			if !strings.EqualFold(req.URL.Scheme, "http") && !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("web_watch: unsupported redirect scheme %q", req.URL.Scheme)
			}
			if security.ProxyTargetMetadata(req.URL.String()) {
				return errors.New("web_watch: redirect to metadata endpoint blocked")
			}
			return security.CheckEndpointHost(req.URL.Hostname(), false)
		},
	}
}

func NewWebWatcher(client *http.Client) *WebWatcher {
	guarded := false
	if client == nil {
		client = defaultWebWatchClient()
		guarded = true
	}
	return &WebWatcher{client: client, guarded: guarded, hashes: make(map[string]string)}
}

// CheckContent normalizes raw HTML/text and returns (signal, changed) if the
// watched target changed since the last observation.
func (w *WebWatcher) CheckContent(targetURL, title, rawBody string, now time.Time) (SensorySignal, bool) {
	plain := strings.Join(strings.Fields(htmlTagRe.ReplaceAllString(rawBody, " ")), " ")
	sum := sha256.Sum256([]byte(plain))
	hashHex := hex.EncodeToString(sum[:])

	w.mu.Lock()
	prev := w.hashes[targetURL]
	w.hashes[targetURL] = hashHex
	w.mu.Unlock()
	if prev == hashHex {
		return SensorySignal{}, false
	}
	snippet := truncateUTF8Runes(plain, 300)
	return SensorySignal{
		ID:         "web-" + hashHex[:16],
		Source:     "web_watch",
		Title:      title,
		Snippet:    snippet,
		URL:        targetURL,
		Hash:       hashHex,
		Tainted:    true,
		ObservedAt: now,
	}, true
}

// Poll fetches targetURL over HTTP/HTTPS and delegates to CheckContent.
func (w *WebWatcher) Poll(ctx context.Context, targetURL, title string) (SensorySignal, bool, error) {
	targetURL = strings.TrimSpace(targetURL)
	u, err := url.Parse(targetURL)
	if err != nil || u.Hostname() == "" {
		return SensorySignal{}, false, fmt.Errorf("web_watch: invalid url %q", targetURL)
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return SensorySignal{}, false, fmt.Errorf("web_watch: unsupported scheme %q", u.Scheme)
	}
	if security.ProxyTargetMetadata(targetURL) {
		return SensorySignal{}, false, errors.New("web_watch: metadata endpoint blocked")
	}
	if w.guarded {
		if err := security.CheckEndpointHost(u.Hostname(), false); err != nil {
			return SensorySignal{}, false, fmt.Errorf("web_watch: host blocked: %w", err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return SensorySignal{}, false, err
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return SensorySignal{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return SensorySignal{}, false, fmt.Errorf("web_watch: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return SensorySignal{}, false, err
	}
	sig, changed := w.CheckContent(targetURL, title, string(body), time.Now())
	return sig, changed, nil
}

// FetchIMAPReadOnlyHeaders connects to an IMAP server using strictly read-only
// EXAMINE INBOX + BODY.PEEK[HEADER.FIELDS (FROM SUBJECT DATE)] (RFC 3501) so
// unseen flags are never mutated and no message can ever be modified or deleted.
func FetchIMAPReadOnlyHeaders(ctx context.Context, addr, username, password string, maxMessages int) ([]SensorySignal, error) {
	return FetchIMAPReadOnlyHeadersFolder(ctx, addr, username, password, "INBOX", maxMessages)
}

// FetchIMAPReadOnlyHeadersFolder polls the named IMAP mailbox folder (default
// "INBOX") strictly read-only via EXAMINE + BODY.PEEK (RFC 3501).
func FetchIMAPReadOnlyHeadersFolder(ctx context.Context, addr, username, password, folder string, maxMessages int) ([]SensorySignal, error) {
	folder, err := validateIMAPFolder(folder)
	if err != nil {
		return nil, err
	}
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return readIMAPHeadersOverConnFolder(conn, username, password, folder, maxMessages, time.Now())
}

func validateIMAPFolder(folder string) (string, error) {
	folder = strings.TrimSpace(folder)
	if folder == "" {
		return "INBOX", nil
	}
	for _, r := range folder {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("imap: invalid control character in folder name")
		}
	}
	return folder, nil
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func isASCIIPrintable(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// formatIMAPQuoted formats an ASCII printable string as an RFC 3501 quoted
// string, escaping only backslash and double-quote (never Go %q escapes).
func formatIMAPQuoted(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' || c == '"' {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	b.WriteByte('"')
	return b.String()
}

func formatIMAPArg(s string) (string, error) {
	if hasControlChar(s) {
		return "", errors.New("imap: control character rejected")
	}
	if isASCIIPrintable(s) {
		return formatIMAPQuoted(s), nil
	}
	return fmt.Sprintf("{%d}", len(s)), nil
}

func readIMAPHeadersOverConn(conn net.Conn, username, password string, maxMessages int, now time.Time) ([]SensorySignal, error) {
	return readIMAPHeadersOverConnFolder(conn, username, password, "INBOX", maxMessages, now)
}

func readIMAPHeadersOverConnFolder(conn net.Conn, username, password, folder string, maxMessages int, now time.Time) ([]SensorySignal, error) {
	folder, err := validateIMAPFolder(folder)
	if err != nil {
		return nil, err
	}
	if hasControlChar(username) || hasControlChar(password) {
		return nil, errors.New("imap: control character in credentials rejected")
	}
	if maxMessages <= 0 {
		maxMessages = 10
	}
	r := bufio.NewReader(conn)
	// Read server greeting (* OK ...)
	if _, err := r.ReadString('\n'); err != nil {
		return nil, fmt.Errorf("imap greeting: %w", err)
	}
	readTagged := func(tag string) ([]string, error) {
		var lines []string
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return lines, err
			}
			line = strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(line, tag+" ") {
				if !strings.HasPrefix(line, tag+" OK") {
					return lines, fmt.Errorf("imap %s failed: %s", tag, line)
				}
				return lines, nil
			}
			lines = append(lines, line)
		}
	}
	send := func(tag, cmd string) ([]string, error) {
		if _, err := fmt.Fprintf(conn, "%s %s\r\n", tag, cmd); err != nil {
			return nil, err
		}
		return readTagged(tag)
	}
	waitContinuation := func() error {
		line, err := r.ReadString('\n')
		if err != nil {
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		if !strings.HasPrefix(line, "+") {
			return fmt.Errorf("imap expected continuation, got: %s", line)
		}
		return nil
	}
	sendLogin := func(tag, user, pass string) error {
		userArg, err := formatIMAPArg(user)
		if err != nil {
			return err
		}
		passArg, err := formatIMAPArg(pass)
		if err != nil {
			return err
		}
		if strings.HasPrefix(userArg, "{") {
			if _, err := fmt.Fprintf(conn, "%s LOGIN %s\r\n", tag, userArg); err != nil {
				return err
			}
			if err := waitContinuation(); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(conn, "%s %s\r\n", user, passArg); err != nil {
				return err
			}
		} else {
			if _, err := fmt.Fprintf(conn, "%s LOGIN %s %s\r\n", tag, userArg, passArg); err != nil {
				return err
			}
		}
		if strings.HasPrefix(passArg, "{") {
			if err := waitContinuation(); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(conn, "%s\r\n", pass); err != nil {
				return err
			}
		}
		_, err = readTagged(tag)
		return err
	}

	if err := sendLogin("A1", username, password); err != nil {
		return nil, err
	}
	// EXAMINE is strictly read-only per RFC 3501 §6.3.2.
	if _, err := send("A2", "EXAMINE "+formatIMAPQuoted(folder)); err != nil {
		return nil, err
	}
	useUID := true
	searchLines, err := send("A3", `UID SEARCH UNSEEN`)
	if err != nil {
		useUID = false
		searchLines, err = send("A3B", `SEARCH UNSEEN`)
		if err != nil {
			return nil, err
		}
	}
	var ids []string
	for _, l := range searchLines {
		if strings.HasPrefix(l, "* SEARCH") {
			fields := strings.Fields(strings.TrimPrefix(l, "* SEARCH"))
			ids = append(ids, fields...)
		}
	}
	if len(ids) > maxMessages {
		ids = ids[len(ids)-maxMessages:]
	}
	wordDec := new(mime.WordDecoder)
	decodeHeader := func(raw string) string {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return ""
		}
		if dec, derr := wordDec.DecodeHeader(raw); derr == nil && strings.TrimSpace(dec) != "" {
			return strings.TrimSpace(dec)
		}
		return raw
	}
	var out []SensorySignal
	for i, id := range ids {
		tag := fmt.Sprintf("F%d", i+1)
		fetchCmd := fmt.Sprintf(`FETCH %s (BODY.PEEK[HEADER.FIELDS (FROM SUBJECT DATE)])`, id)
		if useUID {
			fetchCmd = "UID " + fetchCmd
		}
		lines, err := send(tag, fetchCmd)
		if err != nil {
			continue
		}
		unfolded := unfoldIMAPHeaders(lines)
		var from, subject, dateStr string
		for _, l := range unfolded {
			low := strings.ToLower(l)
			switch {
			case strings.HasPrefix(low, "from:"):
				from = decodeHeader(l[5:])
			case strings.HasPrefix(low, "subject:"):
				subject = decodeHeader(l[8:])
			case strings.HasPrefix(low, "date:"):
				dateStr = decodeHeader(l[5:])
			}
		}
		if subject == "" {
			subject = "(no subject)"
		}
		snippet := fmt.Sprintf("From: %s | Subject: %s", from, subject)
		if dateStr != "" {
			snippet += " | Date: " + dateStr
		}
		// Fetch a bounded read-only plain-text preview (2 KiB max) so implicit
		// commitments and deadlines inside email bodies are visible while
		// staying strictly tainted and S0-scrubbed.
		bodyTag := fmt.Sprintf("B%d", i+1)
		bodyCmd := fmt.Sprintf(`FETCH %s (BODY.PEEK[TEXT]<0.2048>)`, id)
		if useUID {
			bodyCmd = "UID " + bodyCmd
		}
		if bodyLines, berr := send(bodyTag, bodyCmd); berr == nil {
			if preview := extractIMAPBodyPreview(bodyLines); preview != "" &&
				security.ClassifySensitivity(preview) != security.SensitivityS0 {
				snippet += " | Body: " + security.Redact(preview)
			}
		}
		observed := now
		if dateStr != "" {
			if parsed, perr := mail.ParseDate(dateStr); perr == nil {
				observed = parsed
			}
		}
		sum := sha256.Sum256([]byte("imap|" + folder + "|" + id + "|" + snippet))
		out = append(out, SensorySignal{
			ID:         "mail-" + hex.EncodeToString(sum[:8]),
			Source:     "imap_readonly",
			Title:      subject,
			Snippet:    snippet,
			Hash:       hex.EncodeToString(sum[:]),
			Tainted:    true,
			ObservedAt: observed,
		})
	}
	_, _ = send("Z9", "LOGOUT")
	return out, nil
}

// unfoldIMAPHeaders extracts RFC 5322 header lines from an IMAP FETCH response
// and unfolds multi-line continuation lines (leading SP or HTAB).
func unfoldIMAPHeaders(lines []string) []string {
	var out []string
	inHeaders := false
	for _, l := range lines {
		if strings.HasPrefix(l, "* ") && strings.Contains(l, "FETCH") {
			inHeaders = true
			continue
		}
		if l == "" || l == ")" {
			if len(out) > 0 {
				inHeaders = false
			}
			continue
		}
		if !inHeaders && len(out) == 0 && strings.Contains(l, ":") {
			inHeaders = true
		}
		if !inHeaders {
			continue
		}
		if (strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t")) && len(out) > 0 {
			out[len(out)-1] += " " + strings.TrimSpace(l)
			continue
		}
		if strings.Contains(l, ":") {
			out = append(out, l)
		}
	}
	return out
}

// extractIMAPBodyPreview strips IMAP response framing, MIME part headers,
// base64/quoted-printable noise, and HTML tags from a bounded BODY.PEEK[TEXT]
// fetch into a concise single-line preview.
func extractIMAPBodyPreview(lines []string) string {
	var b strings.Builder
	inPartHeaders := false
	skipEncodedPart := false
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == ")" || (strings.HasPrefix(t, "* ") && strings.Contains(t, "FETCH")) {
			continue
		}
		if strings.HasPrefix(t, "--") {
			inPartHeaders = true
			skipEncodedPart = false
			continue
		}
		if t == "" {
			inPartHeaders = false
			continue
		}
		lower := strings.ToLower(t)
		if strings.HasPrefix(lower, "content-type:") ||
			strings.HasPrefix(lower, "content-transfer-encoding:") ||
			strings.HasPrefix(lower, "content-disposition:") ||
			strings.HasPrefix(lower, "content-id:") {
			inPartHeaders = true
			if strings.Contains(lower, "base64") {
				skipEncodedPart = true
			}
			continue
		}
		if inPartHeaders || skipEncodedPart {
			// Skip folded header continuations or raw base64 chunks.
			continue
		}
		// Skip standalone long base64-like blobs with no whitespace.
		if len(t) >= 60 && isBase64Line(t) {
			continue
		}
		cleaned := strings.TrimSpace(htmlTagRe.ReplaceAllString(t, " "))
		if cleaned == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(cleaned)
		if b.Len() >= 600 {
			break
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	if r := []rune(out); len(r) > 400 {
		out = string(r[:400])
	}
	return out
}

// isBase64Line reports whether s is a non-empty ASCII base64 line containing
// only [A-Za-z0-9+/=] and zero whitespace.
func isBase64Line(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isB64 := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '+' || c == '/' || c == '='
		if !isB64 {
			return false
		}
	}
	return true
}
