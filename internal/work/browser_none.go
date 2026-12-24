// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import "context"

// NoneDriver is the no-op BrowserDriver used on headless edge nodes (e.g. Orange Pi)
// or when browser automation is disabled by policy.
type NoneDriver struct{}

func NewNoneDriver() *NoneDriver { return &NoneDriver{} }

func (d *NoneDriver) Name() string { return "none" }

func (d *NoneDriver) Capabilities() BrowserCapabilities {
	return BrowserCapabilities{Name: "none"}
}

func (d *NoneDriver) OpenTaskSpace(_ context.Context, _ TaskSpaceOptions) (TaskSpace, error) {
	return TaskSpace{}, ErrBrowserUnavailable
}

func (d *NoneDriver) NavigateAndSnapshot(_ context.Context, _, _ string) (PageSnapshot, error) {
	return PageSnapshot{}, ErrBrowserUnavailable
}

func (d *NoneDriver) HandOff(_ context.Context, _, _ string) (HandOffTicket, error) {
	return HandOffTicket{}, ErrBrowserUnavailable
}

func (d *NoneDriver) CloseTaskSpace(_ context.Context, _ string) error {
	return ErrBrowserUnavailable
}
