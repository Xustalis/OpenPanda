// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRSSWatcherParsesRSSAndAtomAndDeduplicates(t *testing.T) {
	rssXML := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>AI Weekly</title>
<item><title>Local-first Agent OS rises</title><link>https://example.com/a1</link><description>&lt;p&gt;New benchmark on edge agents.&lt;/p&gt;</description></item>
</channel></rss>`

	atomXML := `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom"><title>ArXiv CS.AI</title>
<entry><title>Long-Horizon Planning</title><link rel="alternate" href="https://arxiv.org/abs/2601.00001"/><summary>Hierarchical saga memory for agents.</summary></entry>
</feed>`

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := rssXML
			if strings.Contains(r.URL.Path, "atom") {
				body = atomXML
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	w := NewRSSWatcher(client)
	sigs, err := w.Poll(context.Background(), RSSFeedTarget{URL: "https://feeds.example.com/rss", Label: "AIWeekly", Topic: "agents"}, 5)
	if err != nil || len(sigs) != 1 {
		t.Fatalf("expected 1 RSS signal, got %d err=%v", len(sigs), err)
	}
	if !sigs[0].Tainted || sigs[0].Source != "rss_macro" || !strings.Contains(sigs[0].Snippet, "New benchmark") {
		t.Fatalf("unexpected RSS signal: %+v", sigs[0])
	}
	// Second poll must deduplicate to 0.
	sigs2, err := w.Poll(context.Background(), RSSFeedTarget{URL: "https://feeds.example.com/rss", Label: "AIWeekly"}, 5)
	if err != nil || len(sigs2) != 0 {
		t.Fatalf("expected 0 duplicate RSS signals, got %d err=%v", len(sigs2), err)
	}

	atomSigs, err := w.Poll(context.Background(), RSSFeedTarget{URL: "https://feeds.example.com/atom", Label: "ArXiv"}, 5)
	if err != nil || len(atomSigs) != 1 || atomSigs[0].URL != "https://arxiv.org/abs/2601.00001" {
		t.Fatalf("unexpected Atom signals: %+v err=%v", atomSigs, err)
	}
}
