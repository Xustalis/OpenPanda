// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestValidateAllowedURL(t *testing.T) {
	cases := []struct {
		url     string
		allowed []string
		wantErr bool
	}{
		{"https://example.com/news", []string{"example.com"}, false},
		{"https://sub.example.com/doc.pdf", []string{"*.example.com"}, false},
		{"https://example.com/root", []string{"*.example.com"}, false},
		{"https://evil-example.com/phish", []string{"*.example.com"}, true},
		{"https://other.org/", []string{"example.com"}, true},
		{"javascript:alert(1)", []string{"example.com"}, true},
		{"file:///etc/passwd", []string{"example.com"}, true},
		{"https://example.com/", nil, true},
	}
	for _, tc := range cases {
		err := ValidateAllowedURL(tc.url, tc.allowed)
		if tc.wantErr && !errors.Is(err, ErrDomainNotAllowed) {
			t.Errorf("ValidateAllowedURL(%q, %v) = %v, want ErrDomainNotAllowed", tc.url, tc.allowed, err)
		}
		if !tc.wantErr && err != nil {
			t.Errorf("ValidateAllowedURL(%q, %v) unexpected err: %v", tc.url, tc.allowed, err)
		}
	}
}

func TestEgoDriverContractWithFakeCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub used in contract test")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "invocations.log")
	fakeBin := filepath.Join(dir, "ego-browser")
	script := `#!/bin/sh
if [ "$1" != "nodejs" ] || [ "$2" != "-e" ]; then
  echo "unexpected args: $1 $2" >&2
  exit 2
fi
BODY="$3"
printf '%s\n---\n' "$BODY" >> "` + logPath + `"
case "$BODY" in
  *"task.finish"*)
    echo '__OPENPANDA_EGO_JSON__:{"closed":true}'
    ;;
  *"task.handOff"*)
    echo '__OPENPANDA_EGO_JSON__:{"url":"https://contest.example.org/submit"}'
    ;;
  *"page.snapshot"*)
    echo '__OPENPANDA_EGO_JSON__:{"url":"https://contest.example.org/notice","title":"Notice 2026","tree":"heading Notice 2026"}'
    ;;
  *)
    echo '__OPENPANDA_EGO_JSON__:{"spaceId":"42","name":"check-notice"}'
    ;;
esac
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ego-browser: %v", err)
	}

	drv, err := NewEgoDriver(fakeBin)
	if err != nil {
		t.Fatalf("NewEgoDriver: %v", err)
	}
	now := time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)
	drv.now = func() time.Time { return now }

	if caps := drv.Capabilities(); !caps.TaskSpace || !caps.SharedLogin || !caps.HandOff {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}

	ctx := context.Background()
	ts, err := drv.OpenTaskSpace(ctx, TaskSpaceOptions{
		Goal:           "check-notice",
		AllowedDomains: []string{"*.example.org"},
		ReadOnly:       true,
		TTL:            10 * time.Minute,
	})
	if err != nil || ts.ID != "42" {
		t.Fatalf("OpenTaskSpace: ts=%+v err=%v", ts, err)
	}

	// Blocked domain must fail BEFORE invoking CLI.
	if _, err := drv.NavigateAndSnapshot(ctx, ts.ID, "https://evil.invalid/steal"); !errors.Is(err, ErrDomainNotAllowed) {
		t.Fatalf("expected ErrDomainNotAllowed, got %v", err)
	}

	// Allowed domain succeeds.
	snap, err := drv.NavigateAndSnapshot(ctx, ts.ID, "https://contest.example.org/notice")
	if err != nil || snap.Title != "Notice 2026" || !strings.Contains(snap.Tree, "Notice 2026") {
		t.Fatalf("NavigateAndSnapshot: snap=%+v err=%v", snap, err)
	}

	// HandOff delegates to user without closing.
	ticket, err := drv.HandOff(ctx, ts.ID, "requires user login/2FA")
	if err != nil || ticket.SpaceID != "42" || ticket.URL != "https://contest.example.org/submit" {
		t.Fatalf("HandOff: ticket=%+v err=%v", ticket, err)
	}

	// ReapExpired closes the space once TTL passes.
	now = now.Add(11 * time.Minute)
	if reaped := drv.ReapExpired(ctx); reaped != 1 {
		t.Fatalf("ReapExpired = %d, want 1", reaped)
	}
	if _, err := drv.NavigateAndSnapshot(ctx, ts.ID, "https://contest.example.org/notice"); !errors.Is(err, ErrSpaceNotFound) {
		t.Fatalf("expected ErrSpaceNotFound after reap, got %v", err)
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read invocation log: %v", err)
	}
	if strings.Contains(string(rawLog), "evil.invalid") {
		t.Fatal("blocked domain leaked into CLI invocation")
	}
}

func TestNoneDriverContract(t *testing.T) {
	drv := NewNoneDriver()
	if drv.Name() != "none" || drv.Capabilities().TaskSpace {
		t.Fatalf("unexpected NoneDriver caps: %+v", drv.Capabilities())
	}
	if _, err := drv.OpenTaskSpace(context.Background(), TaskSpaceOptions{AllowedDomains: []string{"example.com"}}); !errors.Is(err, ErrBrowserUnavailable) {
		t.Fatalf("expected ErrBrowserUnavailable, got %v", err)
	}
}

func TestLiveEgoBrowserProbe(t *testing.T) {
	if os.Getenv("OPENPANDA_LIVE_EGO") != "1" {
		t.Skip("set OPENPANDA_LIVE_EGO=1 to run live ego-browser probe")
	}
	drv, err := NewEgoDriver("")
	if err != nil {
		t.Fatalf("NewEgoDriver: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	ts, err := drv.OpenTaskSpace(ctx, TaskSpaceOptions{
		Goal:           "openpanda-phase0-probe",
		AllowedDomains: []string{"example.com"},
		ReadOnly:       true,
		TTL:            2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("OpenTaskSpace: %v", err)
	}
	defer func() { _ = drv.CloseTaskSpace(context.Background(), ts.ID) }()
	snap, err := drv.NavigateAndSnapshot(ctx, ts.ID, "https://example.com")
	if err != nil {
		t.Fatalf("NavigateAndSnapshot: %v", err)
	}
	t.Logf("Live ego-browser OK: spaceId=%s url=%s title=%q treeLen=%d", ts.ID, snap.URL, snap.Title, len(snap.Tree))
}
