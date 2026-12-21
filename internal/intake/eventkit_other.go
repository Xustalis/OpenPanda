// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !darwin

package intake

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Read-only macOS EventKit bridge, non-darwin stub.
//
// The main module stays zero-CGO and EventKit only exists on macOS, so every
// entry point refuses with ErrEventKitUnsupported instead of silently
// reporting an empty calendar.
//
// EventKitOptions and the three sentinels below are duplicated verbatim in
// eventkit_darwin.go: only one of the two files compiles on a given platform,
// so the exported surface has to be declared on both sides.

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

func eventKitUnsupported() error {
	return fmt.Errorf("%w: this build cannot read a macOS calendar; use a CalDAV source or run the node on macOS", ErrEventKitUnsupported)
}

// FetchEventKitEvents always fails on this platform.
func FetchEventKitEvents(ctx context.Context, opts EventKitOptions) ([]CalendarEvent, error) {
	return nil, eventKitUnsupported()
}

// PollEventKitSignals always fails on this platform.
func PollEventKitSignals(ctx context.Context, opts EventKitOptions, now time.Time) ([]SensorySignal, error) {
	return nil, eventKitUnsupported()
}

// PollEventKitSummaries always fails on this platform.
func PollEventKitSummaries(ctx context.Context, opts EventKitOptions, now time.Time) ([]SanitizedActionSummary, error) {
	return nil, eventKitUnsupported()
}
