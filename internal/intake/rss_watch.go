// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// RSSFeedTarget defines one macro worldview RSS or Atom feed.
type RSSFeedTarget struct {
	URL   string
	Label string
	Topic string
}

// RSSWatcher polls RSS 2.0 and Atom feeds read-only, deduplicates seen entries
// by stable hash (0 tokens when unchanged), and emits tainted macro SensorySignals.
type RSSWatcher struct {
	client *http.Client
	now    func() time.Time

	mu   sync.Mutex
	seen map[string]bool
}

func NewRSSWatcher(client *http.Client) *RSSWatcher {
	if client == nil {
		client = defaultWebWatchClient()
	}
	return &RSSWatcher{
		client: client,
		now:    time.Now,
		seen:   make(map[string]bool),
	}
}

// Poll fetches one RSS/Atom feed and returns only newly observed items (up to maxItems).
func (w *RSSWatcher) Poll(ctx context.Context, target RSSFeedTarget, maxItems int) ([]SensorySignal, error) {
	urlStr := strings.TrimSpace(target.URL)
	if urlStr == "" {
		return nil, nil
	}
	u, err := url.Parse(urlStr)
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("intake/rss: invalid url %q", urlStr)
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return nil, fmt.Errorf("intake/rss: unsupported scheme %q", u.Scheme)
	}
	if security.ProxyTargetMetadata(urlStr) {
		return nil, errors.New("intake/rss: metadata endpoint blocked")
	}
	if err := security.CheckEndpointHost(u.Hostname(), false); err != nil {
		return nil, fmt.Errorf("intake/rss: host blocked: %w", err)
	}
	if maxItems <= 0 {
		maxItems = 8
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "OpenPanda-Sensory/0.2")
	resp, err := w.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("intake/rss: HTTP %d for %s", resp.StatusCode, urlStr)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}

	items := parseRSSOrAtom(body, maxItems)
	label := strings.TrimSpace(target.Label)
	if label == "" {
		label = urlStr
	}

	var out []SensorySignal
	now := w.now()
	for _, it := range items {
		keyRaw := it.Link + "|" + it.Title
		sum := sha256.Sum256([]byte(keyRaw))
		h := hex.EncodeToString(sum[:12])

		w.mu.Lock()
		if w.seen[h] {
			w.mu.Unlock()
			continue
		}
		w.seen[h] = true
		w.mu.Unlock()

		snippet := cleanFeedText(it.Summary)
		if snippet == "" {
			snippet = it.Title
		}
		if security.ClassifySensitivity(snippet) == security.SensitivityS0 {
			continue
		}
		if target.Topic != "" {
			snippet = fmt.Sprintf("[%s] %s", target.Topic, snippet)
		}
		out = append(out, SensorySignal{
			ID:         "rss:" + h,
			Source:     "rss_macro",
			Title:      fmt.Sprintf("[%s] %s", label, it.Title),
			Snippet:    snippet,
			URL:        it.Link,
			Hash:       h,
			Tainted:    true,
			ObservedAt: now,
		})
	}
	return out, nil
}

type parsedFeedItem struct {
	Title   string
	Link    string
	Summary string
}

func parseRSSOrAtom(data []byte, maxItems int) []parsedFeedItem {
	// Try RSS 2.0 first.
	var rss struct {
		Channel struct {
			Items []struct {
				Title       string `xml:"title"`
				Link        string `xml:"link"`
				Description string `xml:"description"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if xml.Unmarshal(data, &rss) == nil && len(rss.Channel.Items) > 0 {
		n := len(rss.Channel.Items)
		if n > maxItems {
			n = maxItems
		}
		out := make([]parsedFeedItem, 0, n)
		for _, it := range rss.Channel.Items[:n] {
			if t := strings.TrimSpace(it.Title); t != "" {
				out = append(out, parsedFeedItem{
					Title:   t,
					Link:    strings.TrimSpace(it.Link),
					Summary: it.Description,
				})
			}
		}
		return out
	}

	// Fallback to Atom.
	var atom struct {
		Entries []struct {
			Title   string `xml:"title"`
			Summary string `xml:"summary"`
			Content string `xml:"content"`
			Links   []struct {
				Href string `xml:"href,attr"`
				Rel  string `xml:"rel,attr"`
			} `xml:"link"`
		} `xml:"entry"`
	}
	if xml.Unmarshal(data, &atom) == nil && len(atom.Entries) > 0 {
		n := len(atom.Entries)
		if n > maxItems {
			n = maxItems
		}
		out := make([]parsedFeedItem, 0, n)
		for _, e := range atom.Entries[:n] {
			t := strings.TrimSpace(e.Title)
			if t == "" {
				continue
			}
			link := ""
			for _, l := range e.Links {
				if l.Rel == "" || l.Rel == "alternate" {
					link = strings.TrimSpace(l.Href)
					break
				}
			}
			sum := strings.TrimSpace(e.Summary)
			if sum == "" {
				sum = strings.TrimSpace(e.Content)
			}
			out = append(out, parsedFeedItem{Title: t, Link: link, Summary: sum})
		}
		return out
	}
	return nil
}

func cleanFeedText(raw string) string {
	s := htmlTagRe.ReplaceAllString(raw, " ")
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > 360 {
		s = string(runes[:360]) + "…"
	}
	return s
}
