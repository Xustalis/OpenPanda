// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

// WebWatcher monitors targeted announcement pages (e.g. competition notices,
// release pages) around active Intents and emits a tainted SensorySignal only
// when normalized text changes.
type WebWatcher struct {
	client *http.Client
	mu     sync.Mutex
	hashes map[string]string
}

func NewWebWatcher(client *http.Client) *WebWatcher {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &WebWatcher{client: client, hashes: make(map[string]string)}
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return SensorySignal{}, false, err
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return SensorySignal{}, false, err
	}
	defer resp.Body.Close()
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
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return readIMAPHeadersOverConn(conn, username, password, maxMessages, time.Now())
}

func readIMAPHeadersOverConn(conn net.Conn, username, password string, maxMessages int, now time.Time) ([]SensorySignal, error) {
	if maxMessages <= 0 {
		maxMessages = 10
	}
	r := bufio.NewReader(conn)
	// Read server greeting (* OK ...)
	if _, err := r.ReadString('\n'); err != nil {
		return nil, fmt.Errorf("imap greeting: %w", err)
	}
	send := func(tag, cmd string) ([]string, error) {
		if _, err := fmt.Fprintf(conn, "%s %s\r\n", tag, cmd); err != nil {
			return nil, err
		}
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

	if _, err := send("A1", fmt.Sprintf(`LOGIN %q %q`, username, password)); err != nil {
		return nil, err
	}
	// EXAMINE is strictly read-only per RFC 3501 §6.3.2.
	if _, err := send("A2", `EXAMINE INBOX`); err != nil {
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
		var from, subject string
		for _, l := range lines {
			low := strings.ToLower(l)
			switch {
			case strings.HasPrefix(low, "from:"):
				from = decodeHeader(l[5:])
			case strings.HasPrefix(low, "subject:"):
				subject = decodeHeader(l[8:])
			}
		}
		if subject == "" {
			subject = "(no subject)"
		}
		snippet := fmt.Sprintf("From: %s | Subject: %s", from, subject)
		sum := sha256.Sum256([]byte("imap|" + id + "|" + snippet))
		out = append(out, SensorySignal{
			ID:         "mail-" + hex.EncodeToString(sum[:8]),
			Source:     "imap_readonly",
			Title:      subject,
			Snippet:    snippet,
			Hash:       hex.EncodeToString(sum[:]),
			Tainted:    true,
			ObservedAt: now,
		})
	}
	_, _ = send("Z9", "LOGOUT")
	return out, nil
}
