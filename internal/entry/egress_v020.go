// SPDX-License-Identifier: AGPL-3.0-or-later

package entry

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// EgressHooks connects entry.Client outbound calls to v0.2.0 S0/S1 privacy
// redaction, the SQLite egress_ledger, three independent budget buckets, and
// the 24-hour foreground HTTP 429 background silence circuit breaker.
type EgressHooks struct {
	Ledger    *security.EgressLedger
	Budgets   *proactive.BudgetManager
	Bucket    string // defaults to proactive.BucketForeground
	ModelSlot string // defaults to "primary"
	Source    string // defaults to "conversation"
	Purpose   string // defaults to "llm_call"
	RedactS1  bool   // enable local reversible S1 PII redaction + S0 scrubbing
}

type egressMeta struct {
	sensitivity security.Sensitivity
	redacted    bool
}

// SetEgressHooks installs v0.2.0 privacy, egress-ledger, and budget hooks on c.
// Safe to call concurrently; passing nil disables the hooks.
func (c *Client) SetEgressHooks(h *EgressHooks) {
	if c == nil {
		return
	}
	c.egress.Store(h)
}

// sanitizeOutboundRequest sanitizes BOTH the system prompt AND every turn
// (plain Content as well as structured ContentBlock text/tool_result content)
// using one request-scoped RedactionSession so placeholder indices never collide
// across turns and concurrent requests never share mutable state.
func (c *Client) sanitizeOutboundRequest(system string, turns []Turn) (sanSystem string, sanTurns []Turn, mapping map[string]string, meta egressMeta) {
	meta = egressMeta{sensitivity: security.SensitivityS2}
	h := c.egress.Load()
	if h == nil || !h.RedactS1 {
		return system, turns, nil, meta
	}
	sess := security.NewRedactionSession()
	sanSystem = sess.SanitizeOutbound(system)

	if len(turns) > 0 {
		sanTurns = make([]Turn, len(turns))
		for i, t := range turns {
			cp := t
			if cp.Content != "" {
				cp.Content = sess.SanitizeOutbound(cp.Content)
			}
			if len(cp.Blocks) > 0 {
				cp.Blocks = make([]ContentBlock, len(t.Blocks))
				for j, blk := range t.Blocks {
					bcp := blk
					if bcp.Text != "" {
						bcp.Text = sess.SanitizeOutbound(bcp.Text)
					}
					if bcp.Content != "" {
						bcp.Content = sess.SanitizeOutbound(bcp.Content)
					}
					if len(bcp.Input) > 0 {
						bcp.Input = sanitizeMapOutbound(sess, bcp.Input)
					}
					cp.Blocks[j] = bcp
				}
			}
			sanTurns[i] = cp
		}
	}
	return sanSystem, sanTurns, sess.Mapping(), egressMeta{
		sensitivity: sess.HighestSensitivity(),
		redacted:    sess.Redacted(),
	}
}

func sanitizeMapOutbound(sess *security.RedactionSession, in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = sanitizeAnyOutbound(sess, v)
	}
	return out
}

func sanitizeAnyOutbound(sess *security.RedactionSession, v any) any {
	switch tv := v.(type) {
	case string:
		return sess.SanitizeOutbound(tv)
	case map[string]any:
		return sanitizeMapOutbound(sess, tv)
	case []any:
		cp := make([]any, len(tv))
		for i, item := range tv {
			cp[i] = sanitizeAnyOutbound(sess, item)
		}
		return cp
	default:
		return v
	}
}

// restoreResponsePlaceholders restores reversible S1 placeholders in BOTH prose
// response text and structured tool call arguments so tools never receive raw
// placeholders like 〈手机号1〉.
func restoreResponsePlaceholders(resp *Response, mapping map[string]string) {
	if resp == nil || len(mapping) == 0 {
		return
	}
	if resp.Text != "" {
		resp.Text = security.RestorePlaceholders(resp.Text, mapping)
	}
	for i := range resp.ToolUses {
		if len(resp.ToolUses[i].Input) > 0 {
			resp.ToolUses[i].Input = restoreMapPlaceholders(resp.ToolUses[i].Input, mapping)
		}
	}
}

func restoreMapPlaceholders(in map[string]any, mapping map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = restoreAnyPlaceholders(v, mapping)
	}
	return out
}

func restoreAnyPlaceholders(v any, mapping map[string]string) any {
	switch tv := v.(type) {
	case string:
		return security.RestorePlaceholders(tv, mapping)
	case map[string]any:
		return restoreMapPlaceholders(tv, mapping)
	case []any:
		cp := make([]any, len(tv))
		for i, item := range tv {
			cp[i] = restoreAnyPlaceholders(item, mapping)
		}
		return cp
	default:
		return v
	}
}

func (c *Client) recordEgressCall(delta Usage, meta egressMeta) {
	h := c.egress.Load()
	if h == nil {
		return
	}
	total := delta.Total()
	if total <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if h.Ledger != nil {
		slot := h.ModelSlot
		if slot == "" {
			slot = "primary"
		}
		src := h.Source
		if src == "" {
			src = "conversation"
		}
		purpose := h.Purpose
		if purpose == "" {
			purpose = "llm_call"
		}
		prov := c.provider
		if prov == "" {
			prov = c.model
		}
		_ = h.Ledger.Record(ctx, security.EgressEntry{
			Source:           src,
			Sensitivity:      meta.sensitivity,
			ModelSlot:        slot,
			Provider:         prov,
			Tokens:           total,
			RedactionApplied: meta.redacted,
			Purpose:          purpose,
		})
	}
	if h.Budgets != nil {
		bucket := h.Bucket
		if bucket == "" {
			bucket = proactive.BucketForeground
		}
		_ = h.Budgets.Consume(ctx, bucket, total)
		if bucket == proactive.BucketForeground {
			_ = h.Budgets.RecordProbeSuccess(ctx)
		}
	}
}

func (c *Client) checkRateLimitError(ctx context.Context, err error) {
	if err == nil {
		return
	}
	h := c.egress.Load()
	if h == nil || h.Budgets == nil {
		return
	}
	status := 0
	var re *retryableError
	if errors.As(err, &re) {
		status = re.status
	}
	var se *statusError
	if status == 0 && errors.As(err, &se) {
		status = se.status
	}
	bucket := h.Bucket
	if bucket != "" && bucket != proactive.BucketForeground {
		return
	}
	bctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	switch {
	case status == http.StatusTooManyRequests:
		_ = h.Budgets.TriggerForeground429(bctx, "http_429")
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		_ = h.Budgets.RecordProviderFailure(bctx, proactive.FailureKindAuthInvalid, "http_auth_error")
	case status >= 500:
		_ = h.Budgets.RecordProviderFailure(bctx, proactive.FailureKindProviderOutage, "http_5xx_outage")
	}
}
