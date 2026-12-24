// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Xustalis/OpenPanda/internal/browser"
)

// CDPDriver implements BrowserDriver by wrapping the existing zero-CGO
// headless Chrome manager in internal/browser. It serves as the standard
// fallback when ego-browser is unavailable.
type CDPDriver struct {
	mgr *browser.Manager
	now func() time.Time
	seq atomic.Uint64

	mu     sync.Mutex
	spaces map[string]TaskSpace
}

// NewCDPDriver wraps an existing internal/browser.Manager.
func NewCDPDriver(mgr *browser.Manager) *CDPDriver {
	return &CDPDriver{
		mgr:    mgr,
		now:    time.Now,
		spaces: make(map[string]TaskSpace),
	}
}

func (d *CDPDriver) Name() string { return "chrome-cdp" }

func (d *CDPDriver) Capabilities() BrowserCapabilities {
	return BrowserCapabilities{
		Name:             "chrome-cdp",
		TaskSpace:        false,
		SharedLogin:      false,
		HandOff:          false,
		SemanticSnapshot: true,
	}
}

func (d *CDPDriver) OpenTaskSpace(_ context.Context, opts TaskSpaceOptions) (TaskSpace, error) {
	if d.mgr == nil {
		return TaskSpace{}, ErrBrowserUnavailable
	}
	if len(opts.AllowedDomains) == 0 {
		return TaskSpace{}, fmt.Errorf("%w: TaskSpace requires at least one allowed domain", ErrDomainNotAllowed)
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = defaultSpaceTTL
	}
	now := d.now()
	id := fmt.Sprintf("cdp-%d", d.seq.Add(1))
	ts := TaskSpace{
		ID:             id,
		Driver:         d.Name(),
		Goal:           opts.Goal,
		AllowedDomains: append([]string(nil), opts.AllowedDomains...),
		ReadOnly:       opts.ReadOnly,
		CreatedAt:      now,
		ExpiresAt:      now.Add(ttl),
	}
	d.mu.Lock()
	d.spaces[id] = ts
	d.mu.Unlock()
	return ts, nil
}

func (d *CDPDriver) NavigateAndSnapshot(ctx context.Context, spaceID, targetURL string) (PageSnapshot, error) {
	if d.mgr == nil {
		return PageSnapshot{}, ErrBrowserUnavailable
	}
	d.mu.Lock()
	ts, ok := d.spaces[spaceID]
	d.mu.Unlock()
	if !ok {
		return PageSnapshot{}, fmt.Errorf("%w: %s", ErrSpaceNotFound, spaceID)
	}
	if !ts.ExpiresAt.IsZero() && d.now().After(ts.ExpiresAt) {
		return PageSnapshot{}, fmt.Errorf("%w: taskspace %s expired", ErrSpaceNotFound, spaceID)
	}
	if err := ValidateAllowedURL(targetURL, ts.AllowedDomains); err != nil {
		return PageSnapshot{}, err
	}
	res, err := d.mgr.Open(targetURL, browser.DefaultViewport)
	if err != nil {
		return PageSnapshot{}, err
	}
	if err := ValidateAllowedURL(res.URL, ts.AllowedDomains); err != nil {
		return PageSnapshot{}, fmt.Errorf("work/chrome-cdp: post-redirect URL blocked: %w", err)
	}
	tree := res.Tree
	if tree == "" {
		if snapRes, sErr := d.mgr.Snapshot(); sErr == nil {
			tree = snapRes.Tree
			if tree == "" {
				tree = snapRes.Text
			}
		}
	}
	return PageSnapshot{
		URL:        res.URL,
		Title:      res.Title,
		Tree:       tree,
		CapturedAt: d.now(),
	}, nil
}

func (d *CDPDriver) HandOff(_ context.Context, spaceID, reason string) (HandOffTicket, error) {
	d.mu.Lock()
	_, ok := d.spaces[spaceID]
	d.mu.Unlock()
	if !ok {
		return HandOffTicket{}, fmt.Errorf("%w: %s", ErrSpaceNotFound, spaceID)
	}
	return HandOffTicket{}, fmt.Errorf("work/chrome-cdp: interactive handOff is not supported in headless mode (reason=%q)", reason)
}

func (d *CDPDriver) CloseTaskSpace(_ context.Context, spaceID string) error {
	d.mu.Lock()
	_, ok := d.spaces[spaceID]
	delete(d.spaces, spaceID)
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %s", ErrSpaceNotFound, spaceID)
	}
	return nil
}
