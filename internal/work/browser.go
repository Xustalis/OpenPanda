// SPDX-License-Identifier: AGPL-3.0-or-later

// Package work defines v0.2.0 local work-surface abstractions, starting with
// BrowserDriver (ego-browser first-class human-in-the-loop co-browsing,
// chrome-cdp fallback via internal/browser, and none for headless edge nodes).
package work

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// ErrBrowserUnavailable is returned when no browser driver is installed or enabled.
var ErrBrowserUnavailable = errors.New("work: browser driver unavailable")

// ErrDomainNotAllowed is returned when navigation targets a host outside the
// TaskSpace's explicit domain allowlist.
var ErrDomainNotAllowed = errors.New("work: target domain not in taskspace allowlist")

// ErrSpaceNotFound is returned when an operation references an unknown or closed TaskSpace.
var ErrSpaceNotFound = errors.New("work: browser taskspace not found")

// ErrReadOnlyTaskSpace is returned when a mutating browser action is attempted
// inside a TaskSpace opened with ReadOnly=true.
var ErrReadOnlyTaskSpace = errors.New("work: mutating browser action blocked in read-only taskspace")

// ErrSensitiveActionRequiresHandOff is returned when a browser action targets a
// login/password/payment/CAPTCHA/final-submission boundary that must be handed off to the human.
var ErrSensitiveActionRequiresHandOff = errors.New("work: sensitive browser boundary requires human handOff")

// BrowserCapabilities advertises what a BrowserDriver supports so planners and
// `panda doctor` can reason about available work surfaces without guessing.
type BrowserCapabilities struct {
	Name             string `json:"name"`
	TaskSpace        bool   `json:"task_space"`
	SharedLogin      bool   `json:"shared_login"`
	HandOff          bool   `json:"hand_off"`
	SemanticSnapshot bool   `json:"semantic_snapshot"`
}

// TaskSpaceOptions configures an isolated browser TaskSpace.
type TaskSpaceOptions struct {
	Goal           string        `json:"goal"`
	AllowedDomains []string      `json:"allowed_domains"`
	ReadOnly       bool          `json:"read_only"`
	TTL            time.Duration `json:"ttl"`
}

// TaskSpace represents one tracked browser work session.
type TaskSpace struct {
	ID             string    `json:"id"`
	Driver         string    `json:"driver"`
	Goal           string    `json:"goal"`
	AllowedDomains []string  `json:"allowed_domains"`
	ReadOnly       bool      `json:"read_only"`
	CreatedAt      time.Time `json:"created_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	HandedOff      bool      `json:"handed_off"`
}

// PageSnapshot is the structured semantic observation of a web page.
type PageSnapshot struct {
	URL        string    `json:"url"`
	Title      string    `json:"title"`
	Tree       string    `json:"tree"`
	CapturedAt time.Time `json:"captured_at"`
}

// HandOffTicket records that control of a TaskSpace was handed to the human user
// (for login/2FA/CAPTCHA/payment/final submission) without closing the tab.
type HandOffTicket struct {
	SpaceID   string    `json:"space_id"`
	URL       string    `json:"url,omitempty"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
}

// BrowserAction describes one interactive step inside a live TaskSpace.
type BrowserAction struct {
	Kind     string `json:"kind"`               // "click" | "fill" | "select" | "press" | "scroll" | "extract_links" | "snapshot"
	Selector string `json:"selector,omitempty"` // CSS selector or Playwright locator / text selector
	Value    string `json:"value,omitempty"`    // text value, option label, key name, or scroll direction ("down"|"up")
}

// BrowserDriver is the unified v0.2.0 browser surface contract implemented by
// ego-browser ("ego"), headless Chrome ("chrome-cdp"), and headless stub ("none").
type BrowserDriver interface {
	Name() string
	Capabilities() BrowserCapabilities
	OpenTaskSpace(ctx context.Context, opts TaskSpaceOptions) (TaskSpace, error)
	NavigateAndSnapshot(ctx context.Context, spaceID, targetURL string) (PageSnapshot, error)
	HandOff(ctx context.Context, spaceID, reason string) (HandOffTicket, error)
	CloseTaskSpace(ctx context.Context, spaceID string) error
}

// InteractiveBrowserDriver extends BrowserDriver for drivers (like ego-browser)
// that support safe co-browsing interactions inside an open TaskSpace.
type InteractiveBrowserDriver interface {
	BrowserDriver
	PerformAction(ctx context.Context, spaceID string, act BrowserAction) (PageSnapshot, error)
}

// ValidateAllowedURL enforces fail-closed scheme, SSRF, and domain allowlist checks.
// Only http and https schemes to public hosts are permitted; allowedDomains must be
// non-empty and match either the exact hostname or a valid "*.example.com" suffix.
func ValidateAllowedURL(rawURL string, allowedDomains []string) error {
	if len(allowedDomains) == 0 {
		return fmt.Errorf("%w: empty allowlist", ErrDomainNotAllowed)
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("%w: invalid url: %v", ErrDomainNotAllowed, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: disallowed scheme %q", ErrDomainNotAllowed, u.Scheme)
	}
	host := cleanWebHost(u.Hostname())
	if isLocalWebHostname(host) {
		return fmt.Errorf("%w: %w: local host %q", ErrDomainNotAllowed, ErrUnsafeWebURL, host)
	}
	if security.MetadataHost(host) {
		return fmt.Errorf("%w: %w: metadata host %q", ErrDomainNotAllowed, ErrUnsafeWebURL, host)
	}
	if addr, legacy, ok := parseFlexibleWebAddr(host); ok {
		if legacy || !isPublicWebAddr(addr) {
			return fmt.Errorf("%w: %w: non-public IP %s", ErrDomainNotAllowed, ErrUnsafeWebURL, host)
		}
	}
	for _, pat := range allowedDomains {
		p := strings.TrimRight(strings.ToLower(strings.TrimSpace(pat)), ".")
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "*.") {
			suffix := p[1:] // ".example.com"
			base := p[2:]   // "example.com"
			if base == "" || strings.HasPrefix(base, ".") || !strings.Contains(base, ".") {
				continue
			}
			if host == base || strings.HasSuffix(host, suffix) {
				return nil
			}
		} else if host == p {
			return nil
		}
	}
	return fmt.Errorf("%w: host %q", ErrDomainNotAllowed, host)
}
