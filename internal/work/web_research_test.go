// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/security"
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

func TestWebResearchHardenedSSRFLinksAndS0Checks(t *testing.T) {
	ctx := context.Background()

	// Non-canonical IPv4, CGNAT, IMDSv6, Alibaba IMDS, and NAT64 must fail closed.
	for _, bad := range []string{
		"http://2130706433/",
		"http://0177.0.0.1/",
		"http://0x7f000001/",
		"http://127.1/",
		"http://100.64.0.1/",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"http://[64:ff9b::127.0.0.1]/",
	} {
		if _, err := ValidatePublicWebURL(bad); !errors.Is(err, ErrUnsafeWebURL) {
			t.Fatalf("expected ErrUnsafeWebURL for %q, got %v", bad, err)
		}
	}

	// Dial-time guard refuses non-public / non-canonical / metadata targets before dialing.
	dialCalled := false
	dialFn := guardedWebDialContext(func(_ context.Context, _, addr string) (net.Conn, error) {
		dialCalled = true
		return nil, errors.New("stub dial " + addr)
	})
	for _, addr := range []string{"127.0.0.1:80", "100.64.0.1:80", "[fd00:ec2::254]:80", "2130706433:80", "localhost:80"} {
		if _, err := dialFn(ctx, "tcp", addr); !errors.Is(err, ErrUnsafeWebURL) {
			t.Fatalf("guardedWebDialContext(%q) = %v, want ErrUnsafeWebURL", addr, err)
		}
	}
	if dialCalled {
		t.Fatal("base dialer was invoked for blocked address")
	}
	if _, err := dialFn(ctx, "tcp", "93.184.216.34:443"); err == nil || !strings.Contains(err.Error(), "stub dial 93.184.216.34:443") {
		t.Fatalf("expected canonical public IP to reach base dialer, got %v", err)
	}

	// Unsafe link schemes (data:, file:, vbscript:) stripped and S0 title/link redacted.
	client := &http.Client{
		Transport: webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Request:    req,
				Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
				Body: io.NopCloser(strings.NewReader(`<html><head><title>Leaked ANTHROPIC_API_KEY=sk-ant-api03-title-secret123</title></head><body>
<p>Clean body text.</p>
<a href="data:text/html,<script>x</script>">data</a>
<a href="file:///etc/passwd">file</a>
<a href="vbscript:msgbox(1)">vbs</a>
<a href="https://example.org/ok?k=sk-ant-api03-link-secret123">ok ANTHROPIC_API_KEY=sk-ant-api03-text-secret123</a>
</body></html>`)),
			}, nil
		}),
	}
	page, err := FetchReadableWebPage(ctx, client, "https://example.org/sec", 4000)
	if err != nil {
		t.Fatalf("FetchReadableWebPage: %v", err)
	}
	if page.Sensitivity != security.SensitivityS0 {
		t.Fatalf("expected S0 sensitivity, got %v", page.Sensitivity)
	}
	if strings.Contains(page.Title, "sk-ant-api03-title-secret123") {
		t.Fatalf("S0 secret leaked in title: %q", page.Title)
	}
	if len(page.Links) != 1 {
		t.Fatalf("expected only 1 safe https link, got %+v", page.Links)
	}
	if strings.Contains(page.Links[0].Text, "sk-ant-api03-text-secret123") || strings.Contains(page.Links[0].URL, "sk-ant-api03-link-secret123") {
		t.Fatalf("S0 secret leaked in link: %+v", page.Links[0])
	}
}

func TestEgoDriverInteractiveActionGuardrails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub used in contract test")
	}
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
