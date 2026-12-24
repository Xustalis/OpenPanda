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
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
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

var (
	cgnatPrefix  = netip.MustParsePrefix("100.64.0.0/10")
	nat64Prefix  = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local   = netip.MustParsePrefix("64:ff9b:1::/48")
	webAWSIMDSv4 = netip.MustParseAddr("169.254.169.254")
	webAWSIMDSv6 = netip.MustParseAddr("fd00:ec2::254")
	webAliIMDSv4 = netip.MustParseAddr("100.100.100.200")
)

func cleanWebHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return strings.TrimRight(host, ".")
}

func isLocalWebHostname(host string) bool {
	return host == "" ||
		host == "localhost" ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".localhost")
}

// parseFlexibleWebAddr parses canonical IPv4/IPv6 literals (stripping zone IDs
// and unmapping IPv4-mapped IPv6 addresses) and POSIX inet_aton non-canonical
// IPv4 literals (decimal, octal, hex, 1-3 part shorthand). The boolean legacy
// indicates a non-canonical IPv4 literal.
func parseFlexibleWebAddr(host string) (addr netip.Addr, legacy bool, ok bool) {
	h := cleanWebHost(host)
	if h == "" {
		return netip.Addr{}, false, false
	}
	h = strings.Replace(h, "%25", "%", 1)
	if parsed, err := netip.ParseAddr(h); err == nil {
		return parsed.Unmap().WithZone(""), false, true
	}
	if parsed, lok := parseLegacyIPv4Web(h); lok {
		return parsed, true, true
	}
	return netip.Addr{}, false, false
}

func parseLegacyIPv4Web(host string) (netip.Addr, bool) {
	parts := strings.Split(host, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return netip.Addr{}, false
	}
	vals := make([]uint64, len(parts))
	for i, part := range parts {
		if part == "" || !isLegacyIPv4WebPart(part) {
			return netip.Addr{}, false
		}
		v, err := strconv.ParseUint(part, 0, 32)
		if err != nil {
			return netip.Addr{}, false
		}
		vals[i] = v
	}
	var ip uint32
	switch len(vals) {
	case 1:
		ip = uint32(vals[0])
	case 2:
		if vals[0] > 0xff || vals[1] > 0xffffff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1])
	case 3:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xffff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1]<<16 | vals[2])
	case 4:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xff || vals[3] > 0xff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1]<<16 | vals[2]<<8 | vals[3])
	}
	return netip.AddrFrom4([4]byte{byte(ip >> 24), byte(ip >> 16), byte(ip >> 8), byte(ip)}), true
}

func isLegacyIPv4WebPart(part string) bool {
	s := part
	isHex := false
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		s = s[2:]
		isHex = true
	}
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			continue
		}
		if isHex && ((c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			continue
		}
		return false
	}
	return true
}

func isPublicWebAddr(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return false
	}
	if addr == webAWSIMDSv4 || addr == webAWSIMDSv6 || addr == webAliIMDSv4 {
		return false
	}
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsUnspecified() || addr.IsMulticast() {
		return false
	}
	if addr.Is4() && cgnatPrefix.Contains(addr) {
		return false
	}
	if addr.Is6() && (nat64Prefix.Contains(addr) || nat64Local.Contains(addr)) {
		return false
	}
	return addr.IsGlobalUnicast()
}

func guardedWebDialContext(baseDial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	if baseDial == nil {
		baseDial = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		host = cleanWebHost(host)
		if isLocalWebHostname(host) || security.MetadataHost(host) {
			return nil, fmt.Errorf("%w: non-public host %q", ErrUnsafeWebURL, host)
		}
		if addr, legacy, ok := parseFlexibleWebAddr(host); ok {
			if legacy || !isPublicWebAddr(addr) {
				return nil, fmt.Errorf("%w: non-public IP %s", ErrUnsafeWebURL, host)
			}
			return baseDial(ctx, network, net.JoinHostPort(addr.String(), port))
		}
		addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("work/web: resolve %s: %w", host, err)
		}
		var firstErr error
		dialed := false
		for _, raw := range addrs {
			addr := raw.Unmap().WithZone("")
			if !isPublicWebAddr(addr) {
				continue
			}
			dialed = true
			conn, derr := baseDial(ctx, network, net.JoinHostPort(addr.String(), port))
			if derr == nil {
				return conn, nil
			}
			if firstErr == nil {
				firstErr = derr
			}
		}
		if !dialed {
			return nil, fmt.Errorf("%w: host %q resolved only to non-public addresses", ErrUnsafeWebURL, host)
		}
		return nil, firstErr
	}
}

func guardedWebTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 security.ProxyForRequest,
		DialContext:           guardedWebDialContext(nil),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          10,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// ValidatePublicWebURL enforces strict SSRF hygiene: http/https only, no empty
// host, no localhost/.local/.internal, no metadata hosts, no non-canonical IPv4
// literals, and no loopback/private/link-local/CGNAT/unspecified/multicast IPs.
func ValidatePublicWebURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid URL: %v", ErrUnsafeWebURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: disallowed scheme %q", ErrUnsafeWebURL, u.Scheme)
	}
	host := cleanWebHost(u.Hostname())
	if isLocalWebHostname(host) {
		return nil, fmt.Errorf("%w: local host %q", ErrUnsafeWebURL, host)
	}
	if security.MetadataHost(host) {
		return nil, fmt.Errorf("%w: metadata host %q", ErrUnsafeWebURL, host)
	}
	if addr, legacy, ok := parseFlexibleWebAddr(host); ok {
		if legacy {
			return nil, fmt.Errorf("%w: non-canonical IP %s", ErrUnsafeWebURL, host)
		}
		if !isPublicWebAddr(addr) {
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
		client = &http.Client{Timeout: 15 * time.Second, Transport: guardedWebTransport()}
	}
	// Clone client with redirect and dial-time SSRF validation without mutating caller's client.
	safeClient := *client
	if safeClient.Transport == nil {
		safeClient.Transport = guardedWebTransport()
	} else if tr, ok := safeClient.Transport.(*http.Transport); ok {
		clone := tr.Clone()
		clone.Proxy = security.ProxyForRequest
		clone.DialTLSContext = nil
		clone.DialContext = guardedWebDialContext(clone.DialContext)
		safeClient.Transport = clone
	}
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
	if titleSens := security.ClassifySensitivity(out.Title); titleSens == security.SensitivityS0 {
		out.Title = security.Redact(out.Title)
		if security.ClassifySensitivity(out.Title) == security.SensitivityS0 {
			return WebPageExtract{}, security.ErrS0Blocked
		}
		out.Sensitivity = security.SensitivityS0
	} else if titleSens == security.SensitivityS1 && out.Sensitivity == security.SensitivityS2 {
		out.Sensitivity = security.SensitivityS1
	}
	if len(out.Links) > 0 {
		cleanLinks := make([]WebLink, 0, len(out.Links))
		for _, lk := range out.Links {
			if !isSafeExtractedLinkURL(lk.URL) {
				continue
			}
			tSens := security.ClassifySensitivity(lk.Text)
			uSens := security.ClassifySensitivity(lk.URL)
			if tSens == security.SensitivityS0 || uSens == security.SensitivityS0 {
				out.Sensitivity = security.SensitivityS0
				lk.Text = security.Redact(lk.Text)
				lk.URL = security.Redact(lk.URL)
				if security.ClassifySensitivity(lk.Text) == security.SensitivityS0 || security.ClassifySensitivity(lk.URL) == security.SensitivityS0 {
					continue
				}
			} else if (tSens == security.SensitivityS1 || uSens == security.SensitivityS1) && out.Sensitivity == security.SensitivityS2 {
				out.Sensitivity = security.SensitivityS1
			}
			cleanLinks = append(cleanLinks, lk)
		}
		out.Links = cleanLinks
	}

	runes := []rune(out.Text)
	if len(runes) > maxChars {
		out.Text = string(runes[:maxChars]) + "\n... [truncated]"
		out.Truncated = true
	}
	return out, nil
}

var anchorHrefRe = regexp.MustCompile(`(?is)<a\s+[^>]*href\s*=\s*["']([^"'#]+)["'][^>]*>(.*?)</a>`)

func isSafeExtractedLinkURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return scheme == "http" || scheme == "https"
}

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
		lowHref := strings.ToLower(href)
		if href == "" ||
			strings.HasPrefix(lowHref, "javascript:") ||
			strings.HasPrefix(lowHref, "mailto:") ||
			strings.HasPrefix(lowHref, "data:") ||
			strings.HasPrefix(lowHref, "file:") ||
			strings.HasPrefix(lowHref, "vbscript:") {
			continue
		}
		rel, err := url.Parse(href)
		if err != nil {
			continue
		}
		resolvedURL := base.ResolveReference(rel)
		if resolvedScheme := strings.ToLower(resolvedURL.Scheme); resolvedScheme != "http" && resolvedScheme != "https" {
			continue
		}
		resolved := resolvedURL.String()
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
