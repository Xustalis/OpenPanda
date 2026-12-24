// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// caldavPropfindResponse is a two-response multistatus: one plain collection
// (the calendar home) and one real calendar collection. Discovery must keep
// only the latter.
const caldavPropfindResponse = `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CS="http://calendarserver.org/ns/">
  <D:response>
    <D:href>/dav/calendars/user/</D:href>
    <D:propstat>
      <D:prop>
        <D:resourcetype><D:collection/></D:resourcetype>
        <D:displayname>Calendars</D:displayname>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/calendars/user/work/</D:href>
    <D:propstat>
      <D:prop>
        <D:resourcetype><D:collection/><C:calendar/></D:resourcetype>
        <D:displayname>Work</D:displayname>
        <CS:getctag>ctag-work</CS:getctag>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`

// caldavReportResponse carries one in-window VEVENT and one far-future event
// so the client-side window filter is exercised even if a server ignores the
// calendar-query time-range.
const caldavReportResponse = `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">
  <D:response>
    <D:href>/dav/calendars/user/work/evt-1.ics</D:href>
    <D:propstat>
      <D:prop>
        <D:getetag>"etag-1"</D:getetag>
        <C:calendar-data>BEGIN:VCALENDAR
VEVENT-BEGIN-MARKER
END:VCALENDAR</C:calendar-data>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`

func caldavReportBody(events string) string {
	return strings.Replace(caldavReportResponse, "VEVENT-BEGIN-MARKER", events, 1)
}

const caldavTwoEvents = `VERSION:2.0
BEGIN:VEVENT
UID:evt-1
SUMMARY:Architecture review
LOCATION:Room 301
DTSTART:20260115T090000Z
DTEND:20260115T100000Z
END:VEVENT
BEGIN:VEVENT
UID:evt-2
SUMMARY:Far future offsite
DTSTART:20260315T090000Z
DTEND:20260315T100000Z
END:VEVENT`

type caldavRecorded struct {
	method string
	auth   string
	depth  string
	body   string
}

// caldavFake is a minimal CalDAV server: it records every request and answers
// per method with a canned body, an optional status override and an optional
// delay (used for the timeout case).
type caldavFake struct {
	mu       sync.Mutex
	records  []caldavRecorded
	bodies   map[string]string
	statuses map[string]int
	delay    time.Duration
}

func newCalDAVFake(t *testing.T) (*caldavFake, *httptest.Server) {
	t.Helper()
	f := &caldavFake{bodies: map[string]string{}, statuses: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *caldavFake) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	f.mu.Lock()
	f.records = append(f.records, caldavRecorded{
		method: r.Method,
		auth:   r.Header.Get("Authorization"),
		depth:  r.Header.Get("Depth"),
		body:   string(body),
	})
	delay := f.delay
	status := f.statuses[r.Method]
	if status == 0 {
		status = f.statuses["*"]
	}
	payload := f.bodies[r.Method]
	if payload == "" {
		payload = f.bodies["*"]
	}
	f.mu.Unlock()

	if delay > 0 {
		time.Sleep(delay)
	}
	if status != 0 {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "refused")
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, payload)
}

func (f *caldavFake) last(t *testing.T, method string) caldavRecorded {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.records) - 1; i >= 0; i-- {
		if f.records[i].method == method {
			return f.records[i]
		}
	}
	t.Fatalf("no %s request recorded (got %d requests)", method, len(f.records))
	return caldavRecorded{}
}

func newTestCalDAVClient(t *testing.T, baseURL string, creds CalDAVCredentials, timeout time.Duration) *CalDAVClient {
	t.Helper()
	c, err := NewCalDAVClient(baseURL, creds, &http.Client{Timeout: timeout})
	if err != nil {
		t.Fatalf("NewCalDAVClient: %v", err)
	}
	return c
}

func TestCalDAVDiscoverCalendars(t *testing.T) {
	fake, srv := newCalDAVFake(t)
	fake.bodies["PROPFIND"] = caldavPropfindResponse
	c := newTestCalDAVClient(t, srv.URL+"/dav/calendars/user/", NewMemoryCalDAVCredentials("alice", "pw"), 5*time.Second)

	cals, err := c.DiscoverCalendars(context.Background())
	if err != nil {
		t.Fatalf("DiscoverCalendars: %v", err)
	}
	if len(cals) != 1 {
		t.Fatalf("expected exactly the calendar collection, got %+v", cals)
	}
	if cals[0].Href != "/dav/calendars/user/work/" || cals[0].DisplayName != "Work" || cals[0].CTag != "ctag-work" {
		t.Fatalf("unexpected calendar: %+v", cals[0])
	}
	if !strings.HasSuffix(cals[0].URL, "/dav/calendars/user/work/") {
		t.Fatalf("calendar URL was not resolved against the base URL: %q", cals[0].URL)
	}

	rec := fake.last(t, "PROPFIND")
	if rec.depth != "1" {
		t.Fatalf("PROPFIND must send Depth: 1, got %q", rec.depth)
	}
	if rec.auth == "" {
		t.Fatal("PROPFIND must carry credentials")
	}
	if !strings.Contains(rec.body, "resourcetype") {
		t.Fatalf("PROPFIND body must ask for resourcetype, got %q", rec.body)
	}
}

func TestCalDAVQueryEventsUsesWindowAndCalendarQuery(t *testing.T) {
	fake, srv := newCalDAVFake(t)
	fake.bodies["REPORT"] = caldavReportBody(caldavTwoEvents)
	c := newTestCalDAVClient(t, srv.URL+"/dav/calendars/user/", NewMemoryCalDAVCredentials("alice", "pw"), 5*time.Second)

	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	events, err := c.QueryEvents(context.Background(), "/dav/calendars/user/work/", from, to)
	if err != nil {
		t.Fatalf("QueryEvents: %v", err)
	}
	if len(events) != 1 || events[0].UID != "evt-1" || events[0].Summary != "Architecture review" || events[0].Location != "Room 301" {
		t.Fatalf("unexpected events: %+v", events)
	}

	rec := fake.last(t, "REPORT")
	if !strings.Contains(rec.body, "calendar-query") {
		t.Fatalf("REPORT body must be a calendar-query, got %q", rec.body)
	}
	if !strings.Contains(rec.body, "20260101T000000Z") || !strings.Contains(rec.body, "20260201T000000Z") {
		t.Fatalf("REPORT body must carry the requested time-range, got %q", rec.body)
	}
	if rec.depth != "1" {
		t.Fatalf("REPORT must send Depth: 1, got %q", rec.depth)
	}
}

func TestCalDAVAuthFailureIsDistinguishable(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			fake, srv := newCalDAVFake(t)
			fake.statuses["*"] = status
			c := newTestCalDAVClient(t, srv.URL+"/dav/", NewMemoryCalDAVCredentials("alice", "bad"), 5*time.Second)

			_, err := c.DiscoverCalendars(context.Background())
			if !errors.Is(err, ErrCalDAVAuth) {
				t.Fatalf("HTTP %d must map to ErrCalDAVAuth, got %v", status, err)
			}
			if errors.Is(err, ErrCalDAVNetwork) || errors.Is(err, ErrCalDAVMalformed) {
				t.Fatalf("auth failure must not be reported as network/malformed: %v", err)
			}
		})
	}
}

func TestCalDAVTimeoutIsNetworkFailure(t *testing.T) {
	fake, srv := newCalDAVFake(t)
	fake.delay = 400 * time.Millisecond
	fake.bodies["PROPFIND"] = caldavPropfindResponse
	c := newTestCalDAVClient(t, srv.URL+"/dav/", NewMemoryCalDAVCredentials("alice", "pw"), 60*time.Millisecond)

	_, err := c.DiscoverCalendars(context.Background())
	if !errors.Is(err, ErrCalDAVNetwork) {
		t.Fatalf("client timeout must map to ErrCalDAVNetwork, got %v", err)
	}
	if errors.Is(err, ErrCalDAVAuth) {
		t.Fatalf("timeout must not be reported as auth failure: %v", err)
	}
}

func TestCalDAVContextDeadlineIsNetworkFailure(t *testing.T) {
	fake, srv := newCalDAVFake(t)
	fake.delay = 400 * time.Millisecond
	fake.bodies["PROPFIND"] = caldavPropfindResponse
	c := newTestCalDAVClient(t, srv.URL+"/dav/", NewMemoryCalDAVCredentials("alice", "pw"), 0)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.DiscoverCalendars(ctx); !errors.Is(err, ErrCalDAVNetwork) {
		t.Fatalf("context deadline must map to ErrCalDAVNetwork, got %v", err)
	}
}

func TestCalDAVMalformedResponseIsDistinguishable(t *testing.T) {
	cases := map[string]string{
		"not xml":           "<<not-xml",
		"html error page":   "<html><body>oops</body></html>",
		"wrong root":        `<?xml version="1.0"?><D:error xmlns:D="DAV:"><D:reason>no</D:reason></D:error>`,
		"empty multistatus": `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:"></D:multistatus>`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			fake, srv := newCalDAVFake(t)
			fake.bodies["*"] = payload
			c := newTestCalDAVClient(t, srv.URL+"/dav/", NewMemoryCalDAVCredentials("alice", "pw"), 5*time.Second)

			_, err := c.DiscoverCalendars(context.Background())
			if name == "empty multistatus" {
				// A well-formed but empty multistatus is a valid "no calendars" answer.
				if err != nil {
					t.Fatalf("empty multistatus must not error, got %v", err)
				}
				return
			}
			if !errors.Is(err, ErrCalDAVMalformed) {
				t.Fatalf("payload %q must map to ErrCalDAVMalformed, got %v", name, err)
			}
			if errors.Is(err, ErrCalDAVAuth) || errors.Is(err, ErrCalDAVNetwork) {
				t.Fatalf("malformed response must not be reported as auth/network: %v", err)
			}
		})
	}
}

func TestCalDAVUnexpectedStatusIsReported(t *testing.T) {
	fake, srv := newCalDAVFake(t)
	fake.statuses["*"] = http.StatusNotFound
	c := newTestCalDAVClient(t, srv.URL+"/dav/", NewMemoryCalDAVCredentials("alice", "pw"), 5*time.Second)

	_, err := c.DiscoverCalendars(context.Background())
	if !errors.Is(err, ErrCalDAVStatus) {
		t.Fatalf("404 must map to ErrCalDAVStatus, got %v", err)
	}
}

func TestCalDAVCredentialsAreRevocable(t *testing.T) {
	fake, srv := newCalDAVFake(t)
	fake.bodies["PROPFIND"] = caldavPropfindResponse
	creds := NewMemoryCalDAVCredentials("alice", "pw")
	c := newTestCalDAVClient(t, srv.URL+"/dav/", creds, 5*time.Second)

	if _, err := c.DiscoverCalendars(context.Background()); err != nil {
		t.Fatalf("first discover: %v", err)
	}
	if err := creds.Revoke(); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, err := c.DiscoverCalendars(context.Background()); !errors.Is(err, ErrCalDAVCredentialsRevoked) {
		t.Fatalf("revoked credentials must refuse, got %v", err)
	}
}

func TestCalDAVFileCredentialsLoadAndRevoke(t *testing.T) {
	secret := "pw-" + strings.Repeat("z", 12)
	dir := t.TempDir()
	path := filepath.Join(dir, "caldav.json")
	payload := fmt.Sprintf(`{"username":"alice","password":%q}`, secret)
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatalf("write credential file: %v", err)
	}

	fake, srv := newCalDAVFake(t)
	fake.bodies["PROPFIND"] = caldavPropfindResponse
	creds := NewFileCalDAVCredentials(path)
	c := newTestCalDAVClient(t, srv.URL+"/dav/", creds, 5*time.Second)

	if _, err := c.DiscoverCalendars(context.Background()); err != nil {
		t.Fatalf("discover with file credentials: %v", err)
	}
	if !strings.HasPrefix(fake.last(t, "PROPFIND").auth, "Basic ") {
		t.Fatal("file credentials must produce a Basic authorization header")
	}
	if err := creds.Revoke(); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, err := c.DiscoverCalendars(context.Background()); !errors.Is(err, ErrCalDAVCredentialsRevoked) {
		t.Fatalf("revoked file credentials must refuse, got %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("Revoke must not delete the user-owned credential file: %v", err)
	}
}

func TestCalDAVFileCredentialsRejectLoosePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits are best-effort on Windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "caldav.json")
	if err := os.WriteFile(path, []byte(`{"username":"alice","password":"pw"}`), 0o644); err != nil {
		t.Fatalf("write credential file: %v", err)
	}
	creds := NewFileCalDAVCredentials(path)
	if _, _, err := creds.BasicAuth(); err == nil {
		t.Fatal("a group/world-readable credential file must be refused")
	}
}

func TestCalDAVRejectsUnusableConfiguration(t *testing.T) {
	if _, err := NewCalDAVClient("", NewMemoryCalDAVCredentials("a", "b"), nil); err == nil {
		t.Fatal("empty base URL must be refused")
	}
	if _, err := NewCalDAVClient("ftp://example.org/dav/", NewMemoryCalDAVCredentials("a", "b"), nil); err == nil {
		t.Fatal("non-HTTP scheme must be refused")
	}
	if _, err := NewCalDAVClient("https://example.org/dav/", nil, nil); err == nil {
		t.Fatal("nil credentials must be refused")
	}
}

func TestCalDAVSignalsAreRedactedAndSummarized(t *testing.T) {
	fake, srv := newCalDAVFake(t)
	// The second event carries S0 secret material and must never become a signal.
	secret := "sk-" + strings.Repeat("a", 24)
	events := "VERSION:2.0" +
		"\nBEGIN:VEVENT\nUID:evt-1\nSUMMARY:Deploy sync password=hunter2\nDTSTART:20260115T090000Z\nDTEND:20260115T100000Z\nEND:VEVENT" +
		"\nBEGIN:VEVENT\nUID:evt-2\nSUMMARY:Key handover " + secret + "\nDTSTART:20260115T110000Z\nDTEND:20260115T120000Z\nEND:VEVENT"
	fake.bodies["REPORT"] = caldavReportBody(events)
	c := newTestCalDAVClient(t, srv.URL+"/dav/", NewMemoryCalDAVCredentials("alice", "pw"), 5*time.Second)

	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)

	sigs, err := c.PollSignals(context.Background(), "/dav/calendars/user/work/", from, to, now)
	if err != nil {
		t.Fatalf("PollSignals: %v", err)
	}
	if len(sigs) != 1 {
		t.Fatalf("expected the S0 event dropped and one signal kept, got %+v", sigs)
	}
	if !sigs[0].Tainted || sigs[0].Source != SourceCalDAV {
		t.Fatalf("calendar signals must stay tainted calendar_ics signals: %+v", sigs[0])
	}
	if strings.Contains(sigs[0].Snippet, "hunter2") || strings.Contains(sigs[0].Title, "hunter2") {
		t.Fatalf("raw credential material must be redacted before it reaches memory: %+v", sigs[0])
	}

	summaries, err := c.PollSummaries(context.Background(), "/dav/calendars/user/work/", from, to, now)
	if err != nil {
		t.Fatalf("PollSummaries: %v", err)
	}
	if len(summaries) != 1 {
		t.Fatalf("expected one sanitized summary, got %+v", summaries)
	}
	if err := ValidateSanitizedSummary(summaries[0]); err != nil {
		t.Fatalf("summary must pass the deterministic gate: %v", err)
	}
	if summaries[0].EventKind != "schedule_event" {
		t.Fatalf("unexpected event kind: %+v", summaries[0])
	}
	if strings.Contains(summaries[0].DisplayQuote, "hunter2") {
		t.Fatalf("display quote must be redacted: %q", summaries[0].DisplayQuote)
	}
}

func TestRequireICSPayloadRejectsEmptyAndErrorShapedOutput(t *testing.T) {
	for name, payload := range map[string]string{
		"empty":      "",
		"whitespace": "   \n\t ",
		"error text": "osascript: something went wrong",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := requireICSPayload([]byte(payload)); !errors.Is(err, ErrNotICalendar) {
				t.Fatalf("payload %q must be refused with ErrNotICalendar, got %v", name, err)
			}
		})
	}
	ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nEND:VCALENDAR\r\n"
	if got, err := requireICSPayload([]byte(ics)); err != nil || !strings.HasPrefix(got, "BEGIN:VCALENDAR") {
		t.Fatalf("valid ICS must be accepted, got %q err=%v", got, err)
	}
}

func TestCalDAVSignalsNeverCarryS0Material(t *testing.T) {
	secret := "ghp_" + strings.Repeat("b", 30)
	sigs := redactCalendarSignals([]SensorySignal{{
		ID:      "cal-1",
		Source:  "calendar_ics",
		Title:   "Token rotation",
		Snippet: "rotate " + secret,
		Tainted: true,
	}})
	if len(sigs) != 0 {
		t.Fatalf("S0 signal must be dropped, got %+v", sigs)
	}
	if security.ClassifySensitivity(secret) != security.SensitivityS0 {
		t.Fatal("fixture is not classified S0; the test proves nothing")
	}
}
