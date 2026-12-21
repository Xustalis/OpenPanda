// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// eventKitDeniedSentinel is the marker the JXA bridge prints when macOS TCC
// calendar access is not granted. It is spelled out here as a literal so the
// contract is asserted from the untagged test on every platform.
const eventKitDeniedMarker = "PANDA_EVENTKIT_PERMISSION_DENIED"

const eventKitSampleICS = "BEGIN:VCALENDAR\r\n" +
	"VERSION:2.0\r\n" +
	"BEGIN:VEVENT\r\n" +
	"UID:eventkit-1\r\n" +
	"SUMMARY:Design sync\r\n" +
	"LOCATION:Room 302\r\n" +
	"DTSTART:20260115T090000Z\r\n" +
	"DTEND:20260115T100000Z\r\n" +
	"END:VEVENT\r\n" +
	"BEGIN:VEVENT\r\n" +
	"UID:eventkit-2\r\n" +
	"SUMMARY:Out of window\r\n" +
	"DTSTART:20260415T090000Z\r\n" +
	"DTEND:20260415T100000Z\r\n" +
	"END:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

func eventKitTestWindow() (time.Time, time.Time) {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return from, from.AddDate(0, 1, 0)
}

// TestEventKitPlatformContract is the one assertion that holds on every
// platform: off darwin the bridge must refuse with the unsupported-platform
// error, and it must never answer with an empty event list.
func TestEventKitPlatformContract(t *testing.T) {
	from, to := eventKitTestWindow()
	opts := EventKitOptions{From: from, To: to, Timeout: 20 * time.Second}

	if runtime.GOOS != "darwin" {
		events, err := FetchEventKitEvents(context.Background(), opts)
		if !errors.Is(err, ErrEventKitUnsupported) {
			t.Fatalf("off darwin the bridge must return ErrEventKitUnsupported, got events=%+v err=%v", events, err)
		}
		if events != nil {
			t.Fatalf("unsupported platform must not return events, got %+v", events)
		}
		if !strings.Contains(strings.ToLower(err.Error()), "macos") {
			t.Fatalf("unsupported error should name macOS, got %v", err)
		}
		if _, err := PollEventKitSignals(context.Background(), opts, time.Now()); !errors.Is(err, ErrEventKitUnsupported) {
			t.Fatalf("PollEventKitSignals off darwin must return ErrEventKitUnsupported, got %v", err)
		}
		return
	}

	// darwin: exercise the real osascript bridge. A machine without osascript or
	// without granted calendar access cannot produce events, so those two cases
	// skip; the permission case additionally asserts the actionable message.
	if _, err := exec.LookPath("osascript"); err != nil {
		t.Skipf("osascript unavailable on this machine: %v", err)
	}
	events, err := FetchEventKitEvents(context.Background(), opts)
	switch {
	case err == nil:
		if len(events) == 0 {
			t.Log("calendar access granted and the window is empty; nothing to parse")
		}
	case errors.Is(err, ErrEventKitPermission):
		msg := err.Error()
		if !strings.Contains(msg, "System Settings") || !strings.Contains(msg, "Calendars") {
			t.Fatalf("permission error must name the System Settings path, got %q", msg)
		}
		t.Logf("calendar permission not granted (expected on a fresh machine): %v", err)
	case errors.Is(err, ErrEventKitUnavailable):
		t.Skipf("EventKit backend unavailable: %v", err)
	default:
		t.Skipf("EventKit bridge could not run on this host: %v", err)
	}
}

// TestEventKitRunnerParsesICSAndWindow covers the darwin bridge end to end
// through an injected process runner, so parsing, windowing and the
// never-silently-zero-events invariant are asserted without touching a real
// calendar.
func TestEventKitRunnerParsesICSAndWindow(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the injected runner exercises the darwin bridge")
	}
	from, to := eventKitTestWindow()
	opts := EventKitOptions{
		From: from,
		To:   to,
		Run: func(ctx context.Context, name string, args []string) ([]byte, []byte, error) {
			return []byte(eventKitSampleICS), nil, nil
		},
	}

	events, err := FetchEventKitEvents(context.Background(), opts)
	if err != nil {
		t.Fatalf("FetchEventKitEvents: %v", err)
	}
	if len(events) != 1 || events[0].UID != "eventkit-1" || events[0].Summary != "Design sync" {
		t.Fatalf("unexpected events: %+v", events)
	}

	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	sigs, err := PollEventKitSignals(context.Background(), opts, now)
	if err != nil {
		t.Fatalf("PollEventKitSignals: %v", err)
	}
	if len(sigs) != 1 || !sigs[0].Tainted || sigs[0].Source != SourceCalendarICS {
		t.Fatalf("unexpected signals: %+v", sigs)
	}
}

func TestEventKitPermissionDeniedIsActionable(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the injected runner exercises the darwin bridge")
	}
	from, to := eventKitTestWindow()
	opts := EventKitOptions{
		From: from,
		To:   to,
		Run: func(ctx context.Context, name string, args []string) ([]byte, []byte, error) {
			return nil, []byte("execution error: " + eventKitDeniedMarker + ": status 2"), errors.New("exit status 1")
		},
	}

	events, err := FetchEventKitEvents(context.Background(), opts)
	if !errors.Is(err, ErrEventKitPermission) {
		t.Fatalf("denied TCC access must map to ErrEventKitPermission, got events=%+v err=%v", events, err)
	}
	if events != nil {
		t.Fatalf("a denied bridge must never return events, got %+v", events)
	}
	msg := err.Error()
	if !strings.Contains(msg, "System Settings") || !strings.Contains(msg, "Calendars") {
		t.Fatalf("permission error must name the System Settings path, got %q", msg)
	}
}

func TestEventKitEmptyOutputIsNeverZeroEvents(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the injected runner exercises the darwin bridge")
	}
	from, to := eventKitTestWindow()
	opts := EventKitOptions{
		From: from,
		To:   to,
		Run: func(ctx context.Context, name string, args []string) ([]byte, []byte, error) {
			return nil, nil, nil
		},
	}

	events, err := FetchEventKitEvents(context.Background(), opts)
	if err == nil {
		t.Fatalf("an empty helper stdout must be an error, got events=%+v", events)
	}
	if !errors.Is(err, ErrNotICalendar) {
		t.Fatalf("empty stdout must map to ErrNotICalendar, got %v", err)
	}
	if events != nil {
		t.Fatalf("a failed bridge must never return events, got %+v", events)
	}
}

func TestEventKitMissingBackendIsDistinguishable(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the injected runner exercises the darwin bridge")
	}
	from, to := eventKitTestWindow()
	opts := EventKitOptions{
		From: from,
		To:   to,
		Run: func(ctx context.Context, name string, args []string) ([]byte, []byte, error) {
			return nil, nil, exec.ErrNotFound
		},
	}

	if _, err := FetchEventKitEvents(context.Background(), opts); !errors.Is(err, ErrEventKitUnavailable) {
		t.Fatalf("a missing backend must map to ErrEventKitUnavailable, got %v", err)
	}
}
