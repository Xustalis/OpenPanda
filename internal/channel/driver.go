// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

const (
	channelMaxHTTPBodyBytes = 1 << 20
	channelMaxWSReadBytes   = 4 << 20
	channelMaxMsgWorkers    = 8
)

// Platform names used across config, storage, CLI, and WebUI.
const (
	PlatformWeixin   = "weixin"
	PlatformFeishu   = "feishu"
	PlatformWeCom    = "wecom"
	PlatformQQ       = "qq"
	PlatformDingTalk = "dingtalk"
	PlatformTelegram = "telegram"
)

// IsValidPlatform reports whether p is one of the six IM channel platforms.
func IsValidPlatform(p string) bool {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case PlatformWeixin, PlatformFeishu, PlatformWeCom, PlatformQQ, PlatformDingTalk, PlatformTelegram:
		return true
	default:
		return false
	}
}

// Card severity constants drive platform-specific styling (e.g. Feishu header
// template color, Telegram/WeCom emoji prefix).
const (
	SeverityInfo     = "info"
	SeverityProgress = "progress"
	SeverityApproval = "approval"
	SeverityProposal = "proposal"
)

// Attachment represents an inbound media/file item from an IM platform.
type Attachment struct {
	Kind     string // image | audio | file
	FileKey  string
	URL      string
	Name     string
	MimeType string
	Size     int64
}

// InboundMessage is the platform-agnostic representation of one user message.
type InboundMessage struct {
	Platform    string
	MessageID   string
	ChatID      string
	UserID      string
	UserName    string
	Text        string
	Attachments []Attachment
	Timestamp   time.Time
}

// CardAction is one interactive button on an OutboundCard.
type CardAction struct {
	Label  string
	Style  string // primary | danger | default
	TaskID string
	Action string // approve | reject | proposal_accept | proposal_dismiss
	Scope  string // once | session | project
}

// OutboundCard is a structured message/card pushed to a paired user.
type OutboundCard struct {
	Title    string
	BodyMD   string
	Severity string
	Actions  []CardAction
}

// ApprovalCallback is emitted when a paired user clicks a card button.
type ApprovalCallback struct {
	Platform  string
	UserID    string
	ChatID    string
	TaskID    string
	Action    string // approve | reject | proposal_accept | proposal_dismiss
	Scope     string // once | session | project
	MessageID string
}

// DriverStatus summarizes the live connection state of one platform driver.
type DriverStatus struct {
	Platform  string    `json:"platform"`
	Connected bool      `json:"connected"`
	LastError string    `json:"last_error,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Driver is the minimal platform adapter contract. Each platform driver owns
// its own transport (WebSocket long-connection, Stream, long-polling, or
// encrypted callback) and translates frames into InboundMessage /
// ApprovalCallback.
type Driver interface {
	Name() string
	Start(ctx context.Context, onMsg func(InboundMessage), onAction func(ApprovalCallback)) error
	SendText(ctx context.Context, chatID, text string) (msgID string, err error)
	SendCard(ctx context.Context, chatID string, card OutboundCard) (msgID string, err error)
	UpdateCard(ctx context.Context, chatID, msgID string, card OutboundCard) error
}

// ApprovalRequest describes a pending tier-2 approval surfaced to mobile.
type ApprovalRequest struct {
	TaskID   string
	Title    string
	Summary  string
	NodeName string
	Tier     string
}

// AskProgress carries throttled progress updates back to the mobile chat.
type AskProgress struct {
	Phase string
	Note  string
}

// RuntimeSink decouples Gateway from askengine/core so unit tests and
// alternative hosts can plug in cleanly without circular imports.
type RuntimeSink interface {
	// Ask submits a user turn in sessionID and returns the final reply text.
	// onProgress may be called zero or more times while the turn is running.
	Ask(ctx context.Context, sessionID, text string, attachments []string, onProgress func(AskProgress)) (string, error)
	// ResolveApproval applies an owner's approve/reject decision for taskID.
	ResolveApproval(ctx context.Context, taskID, action, scope string) (string, error)
	// StatusSummary returns a compact markdown status summary for /status.
	StatusSummary(ctx context.Context) (string, error)
	// NodesSummary returns a compact markdown list of mesh nodes for /nodes.
	NodesSummary(ctx context.Context) (string, error)
	// CancelSession cancels any running turn/task in sessionID for /cancel.
	CancelSession(ctx context.Context, sessionID string) (string, error)
	// TranscribeAudio optionally converts a downloaded audio file into text.
	TranscribeAudio(ctx context.Context, audioPath string) (string, error)
}

// newHTTPClient returns an HTTP client honoring OpenPanda's proxy policy.
func newHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:               security.ProxyForRequest,
			MaxIdleConns:        16,
			IdleConnTimeout:     60 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		},
	}
}

// validateChannelWSURL requires wss:// for remote hosts and allows ws:// only
// for explicit loopback test endpoints.
func validateChannelWSURL(driver, raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("%s returned invalid websocket url", driver)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "wss" {
		return nil
	}
	if scheme == "ws" {
		host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("%s websocket url must use wss (got %q)", driver, u.Scheme)
}

// dispatchBounded runs fn on a worker slot bounded by sem, recovering panics so
// one malformed callback cannot bring down the daemon. Returns false if ctx
// ended while waiting for a slot.
func dispatchBounded(ctx context.Context, sem chan struct{}, fn func()) bool {
	if fn == nil {
		return true
	}
	select {
	case sem <- struct{}{}:
		go func() {
			defer func() {
				_ = recover()
				<-sem
			}()
			fn()
		}()
		return true
	case <-ctx.Done():
		return false
	}
}
