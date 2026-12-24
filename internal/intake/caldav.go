// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// Read-only CalDAV client plus the plumbing shared by both read-only calendar
// bridges (CalDAV and the macOS EventKit helper).
//
// Everything here is strictly read-only: PROPFIND for discovery and a
// calendar-query REPORT for the window. No PUT, DELETE or MKCALENDAR is ever
// issued, so a server that only grants read access is enough.
//
// Credentials are NOT read from the key vault: internal/security/key_vault.go
// only offers redaction (Redact / RedactJSON), not a credential store with
// revocation. The small CalDAVCredentials interface below is what this package
// defines for itself; an operator-supplied implementation can be plugged in
// without changing this file.

const (
	caldavUserAgent    = "OpenPanda-Sensory/0.2 (read-only CalDAV)"
	caldavMaxBodyBytes = 8 << 20
)

// Failure modes stay distinguishable so callers can react differently: a
// revoked or wrong password is an operator action, a timeout is worth a retry,
// and a malformed body means the server is not CalDAV at all.
var (
	ErrCalDAVAuth               = errors.New("intake/caldav: authentication rejected")
	ErrCalDAVNetwork            = errors.New("intake/caldav: network or timeout failure")
	ErrCalDAVMalformed          = errors.New("intake/caldav: malformed server response")
	ErrCalDAVStatus             = errors.New("intake/caldav: unexpected HTTP status")
	ErrCalDAVCredentialsRevoked = errors.New("intake/caldav: credentials revoked")

	// ErrNotICalendar marks helper output that is not an iCalendar document, so
	// an empty or error-shaped stdout can never be reported as "zero events".
	ErrNotICalendar = errors.New("intake/calendar: payload is not an iCalendar document")
)

// CalDAVCredentials is the minimal credential surface the read-only client
// needs. Revoke must make every later BasicAuth call fail, so an operator can
// cut a compromised calendar account off without restarting the daemon.
type CalDAVCredentials interface {
	BasicAuth() (username string, password string, err error)
	Revoke() error
}

// MemoryCalDAVCredentials holds credentials in process memory only.
type MemoryCalDAVCredentials struct {
	mu       sync.Mutex
	username string
	password string
	revoked  bool
}

func NewMemoryCalDAVCredentials(username, password string) *MemoryCalDAVCredentials {
	return &MemoryCalDAVCredentials{username: username, password: password}
}

func (c *MemoryCalDAVCredentials) BasicAuth() (string, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.revoked {
		return "", "", ErrCalDAVCredentialsRevoked
	}
	if c.username == "" || c.password == "" {
		return "", "", errors.New("intake/caldav: credentials are incomplete")
	}
	return c.username, c.password, nil
}

// Revoke zeroes the in-memory material. It is idempotent.
func (c *MemoryCalDAVCredentials) Revoke() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.username, c.password, c.revoked = "", "", true
	return nil
}

// FileCalDAVCredentials reads a JSON document {"username":..,"password":..}
// from disk once and caches it. The file must not be group or world readable.
type FileCalDAVCredentials struct {
	path string

	mu       sync.Mutex
	loaded   bool
	username string
	password string
	revoked  bool
}

func NewFileCalDAVCredentials(path string) *FileCalDAVCredentials {
	return &FileCalDAVCredentials{path: path}
}

func (c *FileCalDAVCredentials) BasicAuth() (string, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.revoked {
		return "", "", ErrCalDAVCredentialsRevoked
	}
	if !c.loaded {
		if err := c.load(); err != nil {
			return "", "", err
		}
	}
	return c.username, c.password, nil
}

func (c *FileCalDAVCredentials) load() error {
	info, err := os.Stat(c.path)
	if err != nil {
		return fmt.Errorf("intake/caldav: credential file: %w", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("intake/caldav: credential file %s must not be group or world readable", c.path)
	}
	raw, err := os.ReadFile(c.path)
	if err != nil {
		return fmt.Errorf("intake/caldav: credential file: %w", err)
	}
	var doc struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("intake/caldav: credential file is not valid JSON: %w", err)
	}
	if strings.TrimSpace(doc.Username) == "" || doc.Password == "" {
		return errors.New("intake/caldav: credential file needs a username and a password")
	}
	c.username, c.password, c.loaded = doc.Username, doc.Password, true
	return nil
}

// Revoke drops the cached material and refuses every later read. The file on
// disk belongs to the operator: it is deliberately left in place.
func (c *FileCalDAVCredentials) Revoke() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.username, c.password, c.loaded, c.revoked = "", "", false, true
	return nil
}

// CalDAVCalendar is one discovered calendar collection.
type CalDAVCalendar struct {
	Href        string `json:"href"`
	URL         string `json:"url"`
	DisplayName string `json:"display_name,omitempty"`
	CTag        string `json:"ctag,omitempty"`
}

// CalDAVClient is a read-only CalDAV reader.
type CalDAVClient struct {
	base    *url.URL
	creds   CalDAVCredentials
	http    *http.Client
	guarded bool
	maxBody int64
}

func defaultCalDAVClient() *http.Client {
	return &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			Proxy:       security.ProxyForRequest,
			DialContext: security.GuardedDialContext(&net.Dialer{Timeout: 10 * time.Second}),
		},
	}
}

// NewCalDAVClient builds a client for one calendar home. A nil httpClient
// selects the guarded default, which refuses cloud metadata addresses; a
// caller-supplied client is used as-is.
func NewCalDAVClient(baseURL string, creds CalDAVCredentials, httpClient *http.Client) (*CalDAVClient, error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return nil, errors.New("intake/caldav: base URL is required")
	}
	if creds == nil {
		return nil, errors.New("intake/caldav: credentials are required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("intake/caldav: invalid base URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return nil, fmt.Errorf("intake/caldav: unsupported scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("intake/caldav: base URL needs a host")
	}
	guarded := false
	if httpClient == nil {
		httpClient = defaultCalDAVClient()
		guarded = true
	}
	return &CalDAVClient{base: u, creds: creds, http: httpClient, guarded: guarded, maxBody: caldavMaxBodyBytes}, nil
}

const caldavPropfindBody = `<?xml version="1.0" encoding="utf-8"?>
<D:propfind xmlns:D="DAV:" xmlns:CS="http://calendarserver.org/ns/">
  <D:prop>
    <D:resourcetype/>
    <D:displayname/>
    <CS:getctag/>
  </D:prop>
</D:propfind>`

// DiscoverCalendars PROPFINDs the calendar home one level deep and returns the
// calendar collections, skipping plain collections and non-calendar resources.
func (c *CalDAVClient) DiscoverCalendars(ctx context.Context) ([]CalDAVCalendar, error) {
	raw, err := c.do(ctx, "PROPFIND", c.base.String(), []byte(caldavPropfindBody))
	if err != nil {
		return nil, err
	}
	ms, err := parseCalDAVMultistatus(raw)
	if err != nil {
		return nil, err
	}
	var out []CalDAVCalendar
	seen := make(map[string]bool)
	for _, resp := range ms.Responses {
		href := strings.TrimSpace(resp.Href)
		if href == "" || seen[href] {
			continue
		}
		for _, ps := range resp.PropStats {
			if !caldavPropstatOK(ps.Status) || len(ps.Prop.ResourceType.Calendar) == 0 {
				continue
			}
			abs, err := c.resolveHref(href)
			if err != nil {
				// A href pointing at another host is not a calendar we may read.
				continue
			}
			seen[href] = true
			out = append(out, CalDAVCalendar{
				Href:        href,
				URL:         abs,
				DisplayName: strings.TrimSpace(ps.Prop.DisplayName),
				CTag:        strings.TrimSpace(ps.Prop.CTag),
			})
			break
		}
	}
	return out, nil
}

// QueryEvents runs a calendar-query REPORT over [from, to) and parses the
// returned calendar-data through the shared ICS parser.
func (c *CalDAVClient) QueryEvents(ctx context.Context, calendarHref string, from, to time.Time) ([]CalendarEvent, error) {
	target, err := c.resolveHref(calendarHref)
	if err != nil {
		return nil, err
	}
	raw, err := c.do(ctx, "REPORT", target, buildCalDAVCalendarQuery(from, to))
	if err != nil {
		return nil, err
	}
	ms, err := parseCalDAVMultistatus(raw)
	if err != nil {
		return nil, err
	}
	var events []CalendarEvent
	seen := make(map[string]bool)
	for _, resp := range ms.Responses {
		for _, ps := range resp.PropStats {
			if !caldavPropstatOK(ps.Status) {
				continue
			}
			data := strings.TrimSpace(ps.Prop.CalendarData)
			if data == "" {
				continue
			}
			for _, ev := range ParseICS(data) {
				key := ev.UID + "|" + ev.Start.UTC().Format(time.RFC3339)
				if seen[key] {
					continue
				}
				seen[key] = true
				events = append(events, ev)
			}
		}
	}
	return windowFilterEvents(events, from, to), nil
}

// PollSignals reads a window and converts it into tainted SensorySignals that
// have already passed the host redaction path.
func (c *CalDAVClient) PollSignals(ctx context.Context, calendarHref string, from, to, now time.Time) ([]SensorySignal, error) {
	events, err := c.QueryEvents(ctx, calendarHref, from, to)
	if err != nil {
		return nil, err
	}
	sigs := redactCalendarSignals(CalendarEventsToSignals(events, now))
	for i := range sigs {
		sigs[i].Source = SourceCalDAV
	}
	return sigs, nil
}

// PollSummaries is the memory-safe entry point: every event is mapped through
// the deterministic sanitized-summary gate in sanitized_summary.go, so raw
// external calendar text never reaches memory or an Acting prompt.
func (c *CalDAVClient) PollSummaries(ctx context.Context, calendarHref string, from, to, now time.Time) ([]SanitizedActionSummary, error) {
	sigs, err := c.PollSignals(ctx, calendarHref, from, to, now)
	if err != nil {
		return nil, err
	}
	return SummarizeCalendarSignals(sigs)
}

func (c *CalDAVClient) resolveHref(href string) (string, error) {
	raw := strings.TrimSpace(href)
	if raw == "" {
		return "", errors.New("intake/caldav: calendar href is required")
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w: invalid href %q", ErrCalDAVMalformed, raw)
	}
	abs := c.base.ResolveReference(ref)
	if !strings.EqualFold(abs.Scheme, c.base.Scheme) || !strings.EqualFold(abs.Host, c.base.Host) {
		return "", fmt.Errorf("intake/caldav: href %q leaves the configured server", raw)
	}
	return abs.String(), nil
}

func (c *CalDAVClient) do(ctx context.Context, method, target string, body []byte) ([]byte, error) {
	user, pass, err := c.creds.BasicAuth()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("intake/caldav: build %s request: %w", method, err)
	}
	if c.guarded {
		// A self-hosted CalDAV server on the LAN is legitimate; a cloud metadata
		// address is not.
		if err := security.CheckEndpointHost(req.URL.Hostname(), true); err != nil {
			return nil, fmt.Errorf("intake/caldav: host blocked: %w", err)
		}
	}
	req.SetBasicAuth(user, pass)
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	req.Header.Set("Depth", "1")
	req.Header.Set("User-Agent", caldavUserAgent)

	resp, err := c.http.Do(req)
	if err != nil {
		// The underlying transport error stays wrapped so callers can still
		// match context.DeadlineExceeded or net.Error.
		return nil, fmt.Errorf("%w: %s %s: %w", ErrCalDAVNetwork, method, target, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBody))
	if err != nil {
		return nil, fmt.Errorf("%w: reading %s response: %w", ErrCalDAVNetwork, method, err)
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("%w: HTTP %d for %s", ErrCalDAVAuth, resp.StatusCode, target)
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError:
		return nil, fmt.Errorf("%w: HTTP %d for %s", ErrCalDAVNetwork, resp.StatusCode, target)
	case resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusMultiStatus:
		return nil, fmt.Errorf("%w: HTTP %d for %s", ErrCalDAVStatus, resp.StatusCode, target)
	}
	return raw, nil
}

func buildCalDAVCalendarQuery(from, to time.Time) []byte {
	return []byte(fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<C:calendar-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">
  <D:prop>
    <D:getetag/>
    <C:calendar-data/>
  </D:prop>
  <C:filter>
    <C:comp-filter name="VCALENDAR">
      <C:comp-filter name="VEVENT">
        <C:time-range start="%s" end="%s"/>
      </C:comp-filter>
    </C:comp-filter>
  </C:filter>
</C:calendar-query>`, caldavTimestamp(from), caldavTimestamp(to)))
}

func caldavTimestamp(t time.Time) string {
	return t.UTC().Format("20060102T150405Z")
}

// Multistatus shapes. The DAV namespace URI really is the string "DAV:", so
// the element tags below resolve against whatever prefix a server chose.
type caldavMultistatus struct {
	XMLName   xml.Name         `xml:"DAV: multistatus"`
	Responses []caldavResponse `xml:"DAV: response"`
}

type caldavResponse struct {
	Href      string           `xml:"DAV: href"`
	PropStats []caldavPropstat `xml:"DAV: propstat"`
}

type caldavPropstat struct {
	Status string     `xml:"DAV: status"`
	Prop   caldavProp `xml:"DAV: prop"`
}

type caldavProp struct {
	DisplayName  string             `xml:"DAV: displayname"`
	GetETag      string             `xml:"DAV: getetag"`
	CTag         string             `xml:"http://calendarserver.org/ns/ getctag"`
	ResourceType caldavResourceType `xml:"DAV: resourcetype"`
	CalendarData string             `xml:"urn:ietf:params:xml:ns:caldav calendar-data"`
}

type caldavResourceType struct {
	Collection []string `xml:"DAV: collection"`
	Calendar   []string `xml:"urn:ietf:params:xml:ns:caldav calendar"`
}

func parseCalDAVMultistatus(raw []byte) (caldavMultistatus, error) {
	var ms caldavMultistatus
	if err := xml.Unmarshal(raw, &ms); err != nil {
		return ms, fmt.Errorf("%w: %v", ErrCalDAVMalformed, err)
	}
	return ms, nil
}

// caldavPropstatOK keeps the 200 propstats; a per-property 404 is the server
// saying "this property does not exist here", not a failure of the request.
func caldavPropstatOK(status string) bool {
	s := strings.TrimSpace(status)
	if s == "" {
		return true
	}
	return strings.Contains(s, " 200 ")
}

// windowFilterEvents narrows to events starting inside [from, to). The server
// already applied the same range; this is the defensive filter for a server
// that ignores the calendar-query time-range. An event without a start time
// cannot be scheduled, so it is dropped.
func windowFilterEvents(events []CalendarEvent, from, to time.Time) []CalendarEvent {
	if from.IsZero() && to.IsZero() {
		return events
	}
	out := make([]CalendarEvent, 0, len(events))
	for _, ev := range events {
		if ev.Start.IsZero() {
			continue
		}
		if !from.IsZero() && ev.Start.Before(from) {
			continue
		}
		if !to.IsZero() && !ev.Start.Before(to) {
			continue
		}
		out = append(out, ev)
	}
	return out
}

// redactCalendarSignals runs every calendar signal through the host redaction
// path and drops anything still classified S0, so no raw external calendar
// text reaches memory.
func redactCalendarSignals(sigs []SensorySignal) []SensorySignal {
	out := make([]SensorySignal, 0, len(sigs))
	for _, sig := range sigs {
		// Classify the raw text first: redacting before classifying would turn
		// a real secret into a harmless-looking event that still reaches memory.
		if security.ClassifySensitivity(sig.Title+" "+sig.Snippet) == security.SensitivityS0 {
			continue
		}
		sig.Title = security.Redact(sig.Title)
		sig.Snippet = security.Redact(sig.Snippet)
		out = append(out, sig)
	}
	return out
}

// SummarizeCalendarSignals maps tainted calendar signals through the
// deterministic Sensing-to-Acting gate in sanitized_summary.go.
func SummarizeCalendarSignals(sigs []SensorySignal) ([]SanitizedActionSummary, error) {
	out := make([]SanitizedActionSummary, 0, len(sigs))
	for _, sig := range sigs {
		summary, err := BuildSanitizedActionSummary(sig, "schedule_event", "", nil)
		if err != nil {
			if errors.Is(err, security.ErrS0Blocked) {
				continue
			}
			return nil, err
		}
		out = append(out, summary)
	}
	return out, nil
}

// requireICSPayload refuses helper output that is not an iCalendar document.
// A bridge that cannot read its source must fail loudly rather than report an
// empty calendar.
func requireICSPayload(out []byte) (string, error) {
	s := strings.TrimSpace(strings.TrimPrefix(string(out), "\ufeff"))
	if !strings.HasPrefix(s, "BEGIN:VCALENDAR") {
		return "", fmt.Errorf("%w: helper stdout does not start with BEGIN:VCALENDAR", ErrNotICalendar)
	}
	return s, nil
}
