// SPDX-License-Identifier: AGPL-3.0-or-later

package entry

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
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
	Policy    *security.EgressPolicy
	Bucket    string // defaults to proactive.BucketForeground
	ModelSlot string // defaults to "primary"
	Source    string // defaults to "conversation"
	Purpose   string // defaults to "llm_call"
	RedactS1  bool   // enable local reversible S1 PII redaction + S0 scrubbing
}

// defaultEgressPolicy is the process-wide gate installed by the daemon/web
// entry points. Per-client hooks (EgressHooks.Policy) win when set.
var defaultEgressPolicy atomic.Pointer[security.EgressPolicy]

// SetDefaultEgressPolicy installs the process-wide egress gate every
// entry.Client consults before an outbound model request. Passing nil clears
// it (tests).
func SetDefaultEgressPolicy(p *security.EgressPolicy) {
	if p == nil {
		defaultEgressPolicy.Store(nil)
		return
	}
	defaultEgressPolicy.Store(p)
}

// checkEgress runs the egress gate for one outbound model call. A refusal is
// returned before any bytes leave the process.
//
// sensitivity is the classification of the payload about to leave, computed
// by the caller from the request text. redacted says whether this path will
// scrub the payload before it is built (the Complete/Stream paths call
// sanitizeOutboundRequest when RedactS1 is on; CompleteBounded does not).
// A strict source is allowed only when the payload is already S2 or this path
// will redact it; S0 is always refused.
func (c *Client) checkEgress(ctx context.Context, sensitivity security.Sensitivity, redacted bool) error {
	var policy *security.EgressPolicy
	var h *EgressHooks
	if c != nil {
		h = c.egress.Load()
		if h != nil {
			policy = h.Policy
		}
	}
	if policy == nil {
		policy = defaultEgressPolicy.Load()
	}
	if policy == nil {
		return nil
	}
	src := security.EgressSourceFrom(ctx)
	source := strings.TrimSpace(src.Kind)
	purpose := ""
	if h != nil {
		if source == "" {
			source = strings.TrimSpace(h.Source)
		}
		purpose = strings.TrimSpace(h.Purpose)
	}
	if source == "" {
		source = "chat"
	}
	if purpose == "" {
		purpose = "llm_call"
	}
	provider := strings.TrimSpace(c.provider)
	if provider == "" {
		provider = strings.TrimSpace(c.model)
	}
	if source == "proactive" {
		if id := strings.TrimSpace(src.ID); id != "" {
			purpose = id
		}
	}
	effSens := sensitivity
	if effSens == "" {
		effSens = src.Sensitivity
	}
	// Wire sensitivity: when this path will scrub the payload before it is
	// built, the bytes that leave are S2 and a strict source may proceed. A
	// path that does not redact keeps the raw classification and is refused.
	if effSens != "" && redacted {
		effSens = security.SensitivityS2
	}
	dec, err := policy.Decide(ctx, security.EgressCall{
		Source:      source,
		Provider:    provider,
		Purpose:     purpose,
		LocalModel:  security.IsLocalModelURL(c.baseURL),
		Sensitivity: effSens,
	})
	if err != nil {
		return err
	}
	if derr := dec.Err(); derr != nil {
		return derr
	}
	return nil
}

// willRedact reports whether this client's active hooks scrub the outbound
// payload (S0 secrets and S1 PII placeholders) before the request is built.
// Only the paths that actually call sanitizeOutboundRequest may claim it.
func (c *Client) willRedact() bool {
	if c == nil {
		return false
	}
	h := c.egress.Load()
	return h != nil && h.RedactS1
}

type egressMeta struct {
	sensitivity security.Sensitivity
	redacted    bool
}

// classifyPayload returns the highest deterministic sensitivity found in the
// system prompt and turns — the value the strict tier needs to know whether
// the unredacted payload contains S1/S0 material. It is a pure scan of the
// outbound text (no mutation); sanitizeOutboundRequest does the real scrubbing.
func classifyPayload(system string, turns []Turn) security.Sensitivity {
	highest := security.SensitivityS2
	bump := func(text string) {
		if text == "" {
			return
		}
		switch security.ClassifySensitivity(text) {
		case security.SensitivityS0:
			highest = security.SensitivityS0
		case security.SensitivityS1:
			if highest != security.SensitivityS0 {
				highest = security.SensitivityS1
			}
		}
	}
	bump(system)
	for _, t := range turns {
		bump(t.Content)
		for _, b := range t.Blocks {
			bump(b.Text)
			bump(b.Content)
			for _, v := range b.Input {
				if s, ok := v.(string); ok {
					bump(s)
				}
			}
		}
	}
	return highest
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

func (c *Client) recordEgressCall(ctx context.Context, delta Usage, meta egressMeta) {
	h := c.egress.Load()
	if h == nil {
		return
	}
	total := delta.Total()
	if total <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()

	if h.Ledger != nil {
		slot := h.ModelSlot
		if slot == "" {
			slot = "primary"
		}
		// The call's own ctx carries the source identity the gate already
		// enforced; without it a call made on behalf of a specific source
		// (mail, calendar, a project) would be booked as generic conversation
		// and the per-source summary could never show it.
		src := strings.TrimSpace(security.EgressSourceFrom(ctx).Kind)
		if src == "" {
			src = h.Source
		}
		if src == "" {
			src = "conversation"
		}
		purpose := strings.TrimSpace(security.EgressSourceFrom(ctx).ID)
		if purpose == "" {
			purpose = h.Purpose
		}
		if purpose == "" {
			purpose = "llm_call"
		}
		prov := c.provider
		if prov == "" {
			prov = c.model
		}
		_ = h.Ledger.Record(writeCtx, security.EgressEntry{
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
		_ = h.Budgets.Consume(writeCtx, bucket, total)
		if bucket == proactive.BucketForeground {
			_ = h.Budgets.RecordProbeSuccess(writeCtx)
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
