// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

const (
	maxWebFetchBytes   = 2 << 20 // 2 MiB hard body cap
	defaultWebMaxChars = 16000
	maxExtractedLinks  = 25
)

// ErrUnsafeWebURL is returned when a web fetch targets a disallowed scheme or
// private/loopback/link-local host (SSRF protection).
var ErrUnsafeWebURL = errors.New("work/web: target URL blocked by SSRF safety guard")

// WebLink represents one extracted hyperlink from a fetched web page.
type WebLink struct {
	Text string `json:"text"`
	URL  string `json:"url"`
}

// WebPageExtract holds the structured, readable result of FetchReadableWebPage.
type WebPageExtract struct {
	URL         string               `json:"url"`
	FinalURL    string               `json:"final_url"`
	ContentType string               `json:"content_type"`
	Title       string               `json:"title"`
	Text        string               `json:"text"`
	Links       []WebLink            `json:"links,omitempty"`
	Sensitivity security.Sensitivity `json:"sensitivity"`
	Truncated   bool                 `json:"truncated"`
	Tainted     bool                 `json:"tainted"`
}

// ValidatePublicWebURL enforces strict SSRF hygiene: http/https only, no empty
// host, no localhost/.local/.internal, no loopback/private/link-local IP literals.
func ValidatePublicWebURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid URL: %v", ErrUnsafeWebURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: disallowed scheme %q", ErrUnsafeWebURL, u.Scheme)
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".localhost") {
		return nil, fmt.Errorf("%w: local host %q", ErrUnsafeWebURL, host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
			return nil, fmt.Errorf("%w: non-public IP %s", ErrUnsafeWebURL, host)
		}
	}
	return u, nil
}

// FetchReadableWebPage performs a zero-CGO, SSRF-guarded HTTP GET and converts
// HTML, RSS/Atom feeds, or plain text/JSON into clean readable content plus links.
// All output is explicitly marked Tainted=true and S0-checked.
func FetchReadableWebPage(ctx context.Context, client *http.Client, rawURL string, maxChars int) (WebPageExtract, error) {
	if maxChars <= 0 {
		maxChars = defaultWebMaxChars
	}
	parsedURL, err := ValidatePublicWebURL(rawURL)
	if err != nil {
		return WebPageExtract{}, err
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	// Clone client with redirect SSRF validation without mutating caller's client.
	safeClient := *client
	prevCheck := safeClient.CheckRedirect
	safeClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 6 {
			return fmt.Errorf("work/web: too many redirects")
		}
		if _, err := ValidatePublicWebURL(req.URL.String()); err != nil {
			return err
		}
		if prevCheck != nil {
			return prevCheck(req, via)
		}
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return WebPageExtract{}, err
	}
	req.Header.Set("User-Agent", "OpenPanda-Research/0.2.0 (+local-first personal assistant)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml,application/rss+xml,application/atom+xml,text/plain,application/json;q=0.9,*/*;q=0.5")

	resp, err := safeClient.Do(req)
	if err != nil {
		return WebPageExtract{}, fmt.Errorf("work/web: fetch failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return WebPageExtract{}, fmt.Errorf("work/web: HTTP %d for %s", resp.StatusCode, parsedURL.String())
	}

	rawBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxWebFetchBytes))
	if err != nil {
		return WebPageExtract{}, fmt.Errorf("work/web: read body: %w", err)
	}

	finalURL := parsedURL.String()
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	rawStr := string(rawBytes)

	out := WebPageExtract{
		URL:         parsedURL.String(),
		FinalURL:    finalURL,
		ContentType: ct,
		Tainted:     true,
	}

	trimmed := strings.TrimSpace(rawStr)
	switch {
	case strings.Contains(ct, "rss") || strings.Contains(ct, "atom") ||
		((strings.Contains(ct, "xml") || strings.HasPrefix(trimmed, "<?xml") || strings.HasPrefix(trimmed, "<rss") || strings.HasPrefix(trimmed, "<feed")) &&
			(strings.Contains(rawStr, "<rss") || strings.Contains(rawStr, "<feed"))):
		title, body, links := parseReadableFeedXML(rawBytes)
		out.Title = title
		out.Text = body
		out.Links = links
	case strings.Contains(ct, "html") || strings.Contains(strings.ToLower(rawStr[:minInt(len(rawStr), 512)]), "<html") || strings.Contains(strings.ToLower(rawStr[:minInt(len(rawStr), 512)]), "<!doctype"):
		out.Title, out.Text = ExtractReadableHTML(rawStr)
		out.Links = extractHTMLLinks(rawStr, finalURL, maxExtractedLinks)
	default:
		out.Title = parsedURL.Host + parsedURL.Path
		out.Text = strings.TrimSpace(rawStr)
	}

	out.Sensitivity = security.ClassifySensitivity(out.Text)
	if out.Sensitivity == security.SensitivityS0 {
		out.Text = security.Redact(out.Text)
		if security.ClassifySensitivity(out.Text) == security.SensitivityS0 {
			return WebPageExtract{}, security.ErrS0Blocked
		}
	}

	runes := []rune(out.Text)
	if len(runes) > maxChars {
		out.Text = string(runes[:maxChars]) + "\n... [truncated]"
		out.Truncated = true
	}
	return out, nil
}

var anchorHrefRe = regexp.MustCompile(`(?is)<a\s+[^>]*href\s*=\s*["']([^"'#]+)["'][^>]*>(.*?)</a>`)

func extractHTMLLinks(rawHTML, baseURL string, limit int) []WebLink {
	base, err := url.Parse(baseURL)
	if err != nil {
		return nil
	}
	matches := anchorHrefRe.FindAllStringSubmatch(rawHTML, limit*3)
	seen := make(map[string]struct{})
	var links []WebLink
	for _, m := range matches {
		if len(links) >= limit {
			break
		}
		href := strings.TrimSpace(html.UnescapeString(m[1]))
		if href == "" || strings.HasPrefix(strings.ToLower(href), "javascript:") || strings.HasPrefix(strings.ToLower(href), "mailto:") {
			continue
		}
		rel, err := url.Parse(href)
		if err != nil {
			continue
		}
		resolved := base.ResolveReference(rel).String()
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		text := strings.TrimSpace(html.UnescapeString(htmlAnyTagRe.ReplaceAllString(m[2], " ")))
		text = strings.Join(strings.Fields(text), " ")
		if len([]rune(text)) > 90 {
			text = string([]rune(text)[:90]) + "..."
		}
		if text == "" {
			text = resolved
		}
		links = append(links, WebLink{Text: text, URL: resolved})
	}
	return links
}

func parseReadableFeedXML(raw []byte) (string, string, []WebLink) {
	var rss struct {
		Channel struct {
			Title string `xml:"title"`
			Items []struct {
				Title       string `xml:"title"`
				Link        string `xml:"link"`
				PubDate     string `xml:"pubDate"`
				Description string `xml:"description"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if xml.Unmarshal(raw, &rss) == nil && len(rss.Channel.Items) > 0 {
		var b strings.Builder
		var links []WebLink
		for i, it := range rss.Channel.Items {
			if i >= 20 {
				break
			}
			_, desc := ExtractReadableHTML(it.Description)
			if len([]rune(desc)) > 200 {
				desc = string([]rune(desc)[:200]) + "..."
			}
			fmt.Fprintf(&b, "- **%s** (%s)\n  %s\n  %s\n", strings.TrimSpace(it.Title), strings.TrimSpace(it.PubDate), strings.TrimSpace(it.Link), desc)
			if strings.TrimSpace(it.Link) != "" && len(links) < maxExtractedLinks {
				links = append(links, WebLink{Text: strings.TrimSpace(it.Title), URL: strings.TrimSpace(it.Link)})
			}
		}
		return strings.TrimSpace(rss.Channel.Title), strings.TrimSpace(b.String()), links
	}

	var atom struct {
		Title   string `xml:"title"`
		Entries []struct {
			Title   string `xml:"title"`
			Updated string `xml:"updated"`
			Summary string `xml:"summary"`
			Link    []struct {
				Href string `xml:"href,attr"`
			} `xml:"link"`
		} `xml:"entry"`
	}
	if xml.Unmarshal(raw, &atom) == nil && len(atom.Entries) > 0 {
		var b strings.Builder
		var links []WebLink
		for i, e := range atom.Entries {
			if i >= 20 {
				break
			}
			href := ""
			if len(e.Link) > 0 {
				href = strings.TrimSpace(e.Link[0].Href)
			}
			_, sum := ExtractReadableHTML(e.Summary)
			if len([]rune(sum)) > 200 {
				sum = string([]rune(sum)[:200]) + "..."
			}
			fmt.Fprintf(&b, "- **%s** (%s)\n  %s\n  %s\n", strings.TrimSpace(e.Title), strings.TrimSpace(e.Updated), href, sum)
			if href != "" && len(links) < maxExtractedLinks {
				links = append(links, WebLink{Text: strings.TrimSpace(e.Title), URL: href})
			}
		}
		return strings.TrimSpace(atom.Title), strings.TrimSpace(b.String()), links
	}
	return "", strings.TrimSpace(string(raw)), nil
}
