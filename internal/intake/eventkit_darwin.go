// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build darwin

package intake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// Read-only macOS EventKit bridge.
//
// The main module stays zero-CGO, so no EventKit code is linked here. An
// external process (drivers/panda-eventkit, or osascript running the same JXA
// script) prints one iCalendar document on stdout and the shared ICS parser
// turns it into CalendarEvents.
//
// EventKitOptions and the three sentinels below are duplicated verbatim in
// eventkit_other.go: only one of the two files compiles on a given platform,
// so the exported surface has to be declared on both sides.

const (
	eventKitDeniedSentinel = "PANDA_EVENTKIT_PERMISSION_DENIED"
	eventKitSystemSettings = "System Settings > Privacy & Security > Calendars"
	eventKitHelperEnv      = "OPENPANDA_EVENTKIT_HELPER"
	eventKitHelperName     = "panda-eventkit"
)

var (
	ErrEventKitUnsupported = errors.New("intake/eventkit: the EventKit bridge requires macOS")
	ErrEventKitUnavailable = errors.New("intake/eventkit: no EventKit backend is available")
	ErrEventKitPermission  = errors.New("intake/eventkit: macOS calendar access is not granted")
)

// EventKitOptions configures one read-only EventKit read. Run exists so the
// bridge can be exercised without touching a real calendar; when it is nil
// the real helper or osascript is executed.
type EventKitOptions struct {
	From       time.Time
	To         time.Time
	HelperPath string
	Timeout    time.Duration
	Run        func(ctx context.Context, name string, args []string) (stdout, stderr []byte, err error)
}

// FetchEventKitEvents returns the events starting inside [From, To). It fails
// loudly when the bridge cannot read the calendar: an empty or error-shaped
// helper output is an error, never an empty result.
func FetchEventKitEvents(ctx context.Context, opts EventKitOptions) ([]CalendarEvent, error) {
	from, to := eventKitWindow(opts)
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	inv, err := eventKitInvocationFor(opts, from, to)
	if err != nil {
		return nil, err
	}
	if inv.cleanup != nil {
		defer inv.cleanup()
	}
	run := opts.Run
	if run == nil {
		run = runEventKitProcess
	}
	stdout, stderr, runErr := run(ctx, inv.name, inv.args)
	if runErr != nil {
		return nil, classifyEventKitFailure(inv.name, stderr, runErr)
	}
	ics, err := requireICSPayload(stdout)
	if err != nil {
		return nil, err
	}
	return windowFilterEvents(ParseICS(ics), from, to), nil
}

// PollEventKitSignals returns tainted, redacted calendar signals.
func PollEventKitSignals(ctx context.Context, opts EventKitOptions, now time.Time) ([]SensorySignal, error) {
	events, err := FetchEventKitEvents(ctx, opts)
	if err != nil {
		return nil, err
	}
	sigs := redactCalendarSignals(CalendarEventsToSignals(events, now))
	for i := range sigs {
		sigs[i].Source = SourceEventKit
	}
	return sigs, nil
}

// PollEventKitSummaries maps the window through the deterministic
// sanitized-summary gate so raw calendar text never reaches memory.
func PollEventKitSummaries(ctx context.Context, opts EventKitOptions, now time.Time) ([]SanitizedActionSummary, error) {
	sigs, err := PollEventKitSignals(ctx, opts, now)
	if err != nil {
		return nil, err
	}
	return SummarizeCalendarSignals(sigs)
}

type eventKitInvocation struct {
	name    string
	args    []string
	cleanup func()
}

func eventKitWindow(opts EventKitOptions) (time.Time, time.Time) {
	from := opts.From
	if from.IsZero() {
		from = time.Now().UTC()
	}
	to := opts.To
	if to.IsZero() || !to.After(from) {
		to = from.AddDate(0, 0, 7)
	}
	return from, to
}

// eventKitInvocationFor prefers the shipped driver (one copy of the JXA
// script, also usable from a capability card) and falls back to osascript with
// the embedded copy.
func eventKitInvocationFor(opts EventKitOptions, from, to time.Time) (*eventKitInvocation, error) {
	fromISO := from.UTC().Format(time.RFC3339)
	toISO := to.UTC().Format(time.RFC3339)
	if opts.Run != nil {
		// An injected runner must not depend on what this host has installed.
		return &eventKitInvocation{name: "osascript", args: []string{"-l", "JavaScript", "<injected>", fromISO, toISO}}, nil
	}

	helper := strings.TrimSpace(opts.HelperPath)
	if helper == "" {
		helper = strings.TrimSpace(os.Getenv(eventKitHelperEnv))
	}
	if helper == "" {
		if path, err := exec.LookPath(eventKitHelperName); err == nil {
			helper = path
		}
	}
	if helper != "" {
		if _, err := os.Stat(helper); err != nil {
			return nil, fmt.Errorf("%w: helper %s: %v", ErrEventKitUnavailable, helper, err)
		}
		return &eventKitInvocation{name: helper, args: []string{"--from", fromISO, "--to", toISO}}, nil
	}

	osascript, err := exec.LookPath("osascript")
	if err != nil {
		return nil, fmt.Errorf("%w: osascript is not on PATH: %v", ErrEventKitUnavailable, err)
	}
	script, err := os.CreateTemp("", "panda-eventkit-*.js")
	if err != nil {
		return nil, fmt.Errorf("%w: writing the JXA bridge: %v", ErrEventKitUnavailable, err)
	}
	cleanup := func() { _ = os.Remove(script.Name()) }
	if _, err := script.WriteString(eventKitJXAScript); err != nil {
		_ = script.Close()
		cleanup()
		return nil, fmt.Errorf("%w: writing the JXA bridge: %v", ErrEventKitUnavailable, err)
	}
	if err := script.Close(); err != nil {
		cleanup()
		return nil, fmt.Errorf("%w: writing the JXA bridge: %v", ErrEventKitUnavailable, err)
	}
	return &eventKitInvocation{
		name:    osascript,
		args:    []string{"-l", "JavaScript", script.Name(), fromISO, toISO},
		cleanup: cleanup,
	}, nil
}

func runEventKitProcess(ctx context.Context, name string, args []string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// classifyEventKitFailure keeps the three outcomes apart: a TCC denial is an
// operator action and names the System Settings path, a missing backend is a
// deployment problem, everything else is reported with the helper stderr.
func classifyEventKitFailure(name string, stderr []byte, runErr error) error {
	msg := strings.TrimSpace(security.Redact(string(stderr)))
	if strings.Contains(msg, eventKitDeniedSentinel) {
		return fmt.Errorf("%w: %s reported that macOS denied calendar access; grant it in %s",
			ErrEventKitPermission, name, eventKitSystemSettings)
	}
	if errors.Is(runErr, exec.ErrNotFound) {
		return fmt.Errorf("%w: %s: %v", ErrEventKitUnavailable, name, runErr)
	}
	if msg == "" {
		msg = security.Redact(runErr.Error())
	}
	return fmt.Errorf("intake/eventkit: %s failed: %s", name, msg)
}

// eventKitJXAScript mirrors the script embedded in drivers/panda-eventkit.
// It never requests access implicitly: when TCC calendar access is missing it
// throws with a marker the Go side turns into an actionable error, so a
// denied bridge can never be mistaken for an empty calendar.
const eventKitJXAScript = `ObjC.import('EventKit');
ObjC.import('Foundation');

var DENIED = 'PANDA_EVENTKIT_PERMISSION_DENIED';

function isoFormatter(format) {
    var fmt = $.NSDateFormatter.alloc.init;
    fmt.dateFormat = format;
    fmt.timeZone = $.NSTimeZone.timeZoneWithName('UTC');
    fmt.locale = $.NSLocale.localeWithLocaleIdentifier('en_US_POSIX');
    return fmt;
}

function parseISO(iso) {
    var date = isoFormatter("yyyy-MM-dd'T'HH:mm:ss'Z'").dateFromString(iso);
    if (!date) {
        throw new Error('panda-eventkit: cannot parse date ' + iso);
    }
    return date;
}

function stamp(date) {
    return ObjC.unwrap(isoFormatter("yyyyMMdd'T'HHmmss'Z'").stringFromDate(date));
}

function esc(text) {
    return String(text)
        .replace(/\\/g, '\\\\')
        .replace(/\r\n/g, '\\n')
        .replace(/\n/g, '\\n')
        .replace(/,/g, '\\,')
        .replace(/;/g, '\\;');
}

function run(argv) {
    if (argv.length < 2) {
        throw new Error('panda-eventkit: expected a from and a to argument');
    }
    var from = parseISO(argv[argv.length - 2]);
    var to = parseISO(argv[argv.length - 1]);

    // EKAuthorizationStatus: 0 not determined, 1 restricted, 2 denied,
    // 3 full access, 4 write only (macOS 14 and later).
    var status = $.EKEventStore.authorizationStatusForEntityType($.EKEntityTypeEvent);
    if (status !== 3) {
        throw new Error(DENIED + ': authorization status ' + status);
    }

    var store = $.EKEventStore.alloc.init;
    var predicate = store.predicateForEventsWithStartDateEndDateCalendars(from, to, null);
    var matches = store.eventsMatchingPredicate(predicate);
    var count = matches.count;

    var lines = [
        'BEGIN:VCALENDAR',
        'VERSION:2.0',
        'PRODID:-//OpenPanda//EventKit read-only bridge//EN',
        'CALSCALE:GREGORIAN'
    ];
    var now = stamp($.NSDate.date);
    for (var i = 0; i < count; i++) {
        var ev = matches.objectAtIndex(i);
        var uid = ev.eventIdentifier ? ObjC.unwrap(ev.eventIdentifier) : ('eventkit-' + i);
        var title = ev.title ? ObjC.unwrap(ev.title) : '';
        var location = ev.location ? ObjC.unwrap(ev.location) : '';
        var notes = ev.notes ? ObjC.unwrap(ev.notes) : '';
        var start = ev.startDate;
        var end = ev.endDate ? ev.endDate : start;
        lines.push('BEGIN:VEVENT');
        lines.push('UID:' + esc(uid));
        lines.push('DTSTAMP:' + now);
        lines.push('DTSTART:' + stamp(start));
        lines.push('DTEND:' + stamp(end));
        lines.push('SUMMARY:' + esc(title));
        if (location !== '') {
            lines.push('LOCATION:' + esc(location));
        }
        if (notes !== '') {
            lines.push('DESCRIPTION:' + esc(notes));
        }
        lines.push('END:VEVENT');
    }
    lines.push('END:VCALENDAR');
    return lines.join('\r\n') + '\r\n';
}
`
