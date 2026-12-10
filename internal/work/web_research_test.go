// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type webRoundTripFunc func(*http.Request) (*http.Response, error)

func (f webRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetchReadableWebPageHTMLFeedAndSSRFGuards(t *testing.T) {
	ctx := context.Background()

	// 1. SSRF guards block localhost, private IP, link-local metadata, and file://.
	for _, bad := range []string{
		"http://127.0.0.1:8080/admin",
		"http://localhost/secret",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.5/internal",
		"file:///etc/passwd",
	} {
		if _, err := FetchReadableWebPage(ctx, nil, bad, 1000); !errors.Is(err, ErrUnsafeWebURL) {
			t.Fatalf("expected ErrUnsafeWebURL for %q, got %v", bad, err)
		}
	}

	// 2. HTML page extraction strips scripts, decodes text, and resolves relative links.
	client := &http.Client{
		Transport: webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/feed.xml") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Request:    req,
					Header:     http.Header{"Content-Type": []string{"application/rss+xml"}},
					Body: io.NopCloser(strings.NewReader(`<?xml version="1.0"?>
<rss version="2.0"><channel><title>OpenPanda Tech</title>
<item><title>Zero-CGO Local AI</title><link>https://example.org/p1</link><description>&lt;p&gt;Pure Go engine&lt;/p&gt;</description></item>
</channel></rss>`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Request:    req,
				Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
				Body:       io.NopCloser(strings.NewReader(`<!doctype html><html><head><title>华东赛区官方通知</title><script>evil()</script></head><body><h1>2027 竞赛通知</h1><p>报名截止日期为 2027-06-20。</p><a href="/rules.pdf">下载细则</a></body></html>`)),
			}, nil
		}),
	}

	page, err := FetchReadableWebPage(ctx, client, "https://contest.example.org/notice", 4000)
	if err != nil {
		t.Fatalf("FetchReadableWebPage HTML: %v", err)
	}
	if !page.Tainted || page.Title != "华东赛区官方通知" || !strings.Contains(page.Text, "2027-06-20") || strings.Contains(page.Text, "evil()") {
		t.Fatalf("unexpected HTML extract: %+v", page)
	}
	if len(page.Links) != 1 || page.Links[0].URL != "https://contest.example.org/rules.pdf" {
		t.Fatalf("expected resolved link, got %+v", page.Links)
	}

	// 3. RSS XML feed extraction.
	feed, err := FetchReadableWebPage(ctx, client, "https://example.org/feed.xml", 4000)
	if err != nil {
		t.Fatalf("FetchReadableWebPage RSS: %v", err)
	}
	if feed.Title != "OpenPanda Tech" || !strings.Contains(feed.Text, "Zero-CGO Local AI") {
		t.Fatalf("unexpected RSS extract: %+v", feed)
	}
}

func TestEgoDriverInteractiveActionGuardrails(t *testing.T) {
	// Fake ego-browser CLI script echoing structured JSON.
	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "ego-browser")
	script := `#!/bin/sh
if echo "$*" | grep -q "spaceId"; then
  echo '__OPENPANDA_EGO_JSON__:{"spaceId":"42","name":"test-space"}'
else
  echo '__OPENPANDA_EGO_JSON__:{"url":"https://example.org/form","title":"Form Page","tree":"button Submit"}'
fi
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake ego-browser: %v", err)
	}
	drv, err := NewEgoDriver(fakeBin)
	if err != nil {
		t.Fatalf("NewEgoDriver: %v", err)
	}

	ctx := context.Background()
	roSpace, err := drv.OpenTaskSpace(ctx, TaskSpaceOptions{
		Goal:           "ro-check",
		AllowedDomains: []string{"example.org"},
		ReadOnly:       true,
	})
	if err != nil {
		t.Fatalf("OpenTaskSpace ro: %v", err)
	}
	// Mutating click in ReadOnly space MUST fail closed!
	if _, err := drv.PerformAction(ctx, roSpace.ID, BrowserAction{Kind: "click", Selector: "#next"}); !errors.Is(err, ErrReadOnlyTaskSpace) {
		t.Fatalf("expected ErrReadOnlyTaskSpace, got %v", err)
	}

	rwSpace, err := drv.OpenTaskSpace(ctx, TaskSpaceOptions{
		Goal:           "co-browse",
		AllowedDomains: []string{"example.org"},
		ReadOnly:       false,
	})
	if err != nil {
		t.Fatalf("OpenTaskSpace rw: %v", err)
	}
	// Sensitive password/payment selector MUST require human HandOff!
	if _, err := drv.PerformAction(ctx, rwSpace.ID, BrowserAction{Kind: "fill", Selector: "input[name=password]", Value: "secret123"}); !errors.Is(err, ErrSensitiveActionRequiresHandOff) {
		t.Fatalf("expected ErrSensitiveActionRequiresHandOff, got %v", err)
	}
	// Ordinary fill succeeds and returns updated PageSnapshot.
	snap, err := drv.PerformAction(ctx, rwSpace.ID, BrowserAction{Kind: "fill", Selector: "#team-name", Value: "OpenPanda Team"})
	if err != nil || snap.Title != "Form Page" {
		t.Fatalf("PerformAction fill failed: snap=%+v err=%v", snap, err)
	}
}
