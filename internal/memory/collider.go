// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// ColliderProposalStatus tracks the lifecycle of one collision evaluation.
const (
	ColliderStatusSilent    = "silent"
	ColliderStatusPending   = "pending"
	ColliderStatusPushed    = "pushed"
	ColliderStatusAccepted  = "accepted"
	ColliderStatusDismissed = "dismissed"
)

const (
	defaultMaxDailyCollisions = 2
	defaultMinConfidence      = 0.85
)

// CollisionResult is the output of one cheap model collision call.
// Silence is the default state: a genuine insight must clear MinConfidence and
// set Silent=false. Per , surfaced thoughts carry trigger basis, counterexample,
// confidence, and what happens if wrong.
type CollisionResult struct {
	Silent          bool
	UnresolvedID    string
	TriggerFragment string
	InsightMD       string
	Counterexample  string
	IfWrongImpact   string
	Confidence      float64
}

// ColliderModel abstracts the cheap LLM call that collides UNRESOLVED.md items
// against unfiltered recent fragments.
type ColliderModel interface {
	Collide(ctx context.Context, unresolved []UnresolvedItem, unfilteredFragments []string) (CollisionResult, error)
}

// ColliderProposal is one durable row in collider_proposals (Schema V87).
// Proposals are NEVER auto-executed; they surface to the WebUI proposal queue
// and optionally push a restrained opening card to paired mobile channels.
type ColliderProposal struct {
	ProposalID      string  `json:"proposal_id"`
	UnresolvedID    string  `json:"unresolved_id,omitempty"`
	TriggerFragment string  `json:"trigger_fragment,omitempty"`
	InsightMD       string  `json:"insight_md,omitempty"`
	Confidence      float64 `json:"confidence"`
	Status          string  `json:"status"`
	PushedAt        int64   `json:"pushed_at,omitempty"`
	CreatedAt       int64   `json:"created_at"`
}

// Collider implements the minimal honest presence layer:
//   - Unfiltered inputs × UNRESOLVED.md gravity field
//   - Hard daily budget cap (default <= 2 model calls / 24h)
//   - High expression bar (silence is default; proposals never auto-execute)
type Collider struct {
	db                 *sql.DB
	unresolved         *UnresolvedStore
	model              ColliderModel
	maxDailyCollisions int
	minConfidence      atomic.Uint64
	now                func() time.Time

	// OnSpeak, when set, is called ONLY when a collision clears the expression
	// gate (Silent=false && Confidence>=minConfidence). Typically wired to push
	// a restrained card via internal/channel.Gateway.
	OnSpeak func(ctx context.Context, p ColliderProposal) error
}

// ColliderOptions configures a Collider instance.
type ColliderOptions struct {
	MaxDailyCollisions int
	MinConfidence      float64
	OnSpeak            func(ctx context.Context, p ColliderProposal) error
}

// NewCollider constructs a presence Collider backed by SQLite and UNRESOLVED.md.
func NewCollider(db *sql.DB, unresolved *UnresolvedStore, model ColliderModel, opts ColliderOptions) *Collider {
	maxDaily := opts.MaxDailyCollisions
	if maxDaily <= 0 {
		maxDaily = defaultMaxDailyCollisions
	}
	minConf := opts.MinConfidence
	if minConf <= 0 || minConf > 1 {
		minConf = defaultMinConfidence
	}
	c := &Collider{
		db:                 db,
		unresolved:         unresolved,
		model:              model,
		maxDailyCollisions: maxDaily,
		now:                time.Now,
		OnSpeak:            opts.OnSpeak,
	}
	c.minConfidence.Store(math.Float64bits(minConf))
	return c
}

// SetMinConfidence adjusts ONLY the expression threshold (e.g. raised by the
// weekly idea quality gate ) without touching Collider inputs or UNRESOLVED.
func (c *Collider) SetMinConfidence(minConf float64) {
	if minConf >= 0.5 && minConf <= 0.99 {
		c.minConfidence.Store(math.Float64bits(minConf))
	}
}

// RunWindow executes at most one collision evaluation if the 24h budget cap
// has not been reached and both UNRESOLVED.md and fragments are non-empty.
// Enforces ("macro veto"): strips any user-profile blocks so World-Side
// Collider thinking NEVER reads USER.md or RELATIONSHIP.md.
// Returns (proposal, spoke, err).
func (c *Collider) RunWindow(ctx context.Context, unfilteredFragments []string) (*ColliderProposal, bool, error) {
	if c.model == nil || c.unresolved == nil || len(unfilteredFragments) == 0 {
		return nil, false, nil
	}
	// strict separation: drop any fragment accidentally carrying user-profile markers.
	cleanFragments := make([]string, 0, len(unfilteredFragments))
	for _, f := range unfilteredFragments {
		low := strings.ToLower(f)
		if strings.Contains(low, "user.md") || strings.Contains(low, "relationship.md") || strings.Contains(low, "<living_inner_mind") {
			continue
		}
		cleanFragments = append(cleanFragments, f)
	}
	if len(cleanFragments) == 0 {
		return nil, false, nil
	}
	since := c.now().Add(-24 * time.Hour).Unix()
	var spokenUsed, totalCalls int
	if err := c.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(CASE WHEN status != 'silent' THEN 1 ELSE 0 END), 0), COUNT(*)
		 FROM collider_proposals WHERE created_at >= ?`, since,
	).Scan(&spokenUsed, &totalCalls); err != nil {
		return nil, false, err
	}
	// Silent evaluations do not consume the daily insight quota, while a hard
	// safety call ceiling prevents runaway background LLM spend.
	maxEvalCalls := c.maxDailyCollisions * 4
	if maxEvalCalls < 8 {
		maxEvalCalls = 8
	}
	if spokenUsed >= c.maxDailyCollisions || totalCalls >= maxEvalCalls {
		return nil, false, nil
	}

	items, err := c.unresolved.ListActive(0)
	if err != nil || len(items) == 0 {
		return nil, false, err
	}

	res, err := c.model.Collide(ctx, items, cleanFragments)
	if err != nil {
		return nil, false, err
	}

	now := c.now().Unix()
	insight := strings.TrimSpace(res.InsightMD)
	if ce := strings.TrimSpace(res.Counterexample); ce != "" && !strings.Contains(insight, ce) {
		insight += "\n\n**反例 / 边界**：" + ce
	}
	if iw := strings.TrimSpace(res.IfWrongImpact); iw != "" && !strings.Contains(insight, iw) {
		insight += "\n\n**如果错了会怎样**：" + iw
	}
	prop := ColliderProposal{
		ProposalID:      "col_" + uuid.NewString()[:8],
		UnresolvedID:    strings.TrimSpace(res.UnresolvedID),
		TriggerFragment: strings.TrimSpace(res.TriggerFragment),
		InsightMD:       insight,
		Confidence:      res.Confidence,
		Status:          ColliderStatusSilent,
		CreatedAt:       now,
	}

	shouldSpeak := !res.Silent && prop.InsightMD != "" && res.Confidence >= math.Float64frombits(c.minConfidence.Load())
	if shouldSpeak {
		prop.Status = ColliderStatusPending
	}

	_, err = c.db.ExecContext(ctx,
		`INSERT INTO collider_proposals
		 (proposal_id, unresolved_id, trigger_fragment, insight_md, confidence, status, pushed_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, 0, ?)`,
		prop.ProposalID, prop.UnresolvedID, prop.TriggerFragment, prop.InsightMD, prop.Confidence, prop.Status, prop.CreatedAt,
	)
	if err != nil {
		return nil, false, err
	}

	// Natural decay happens alongside the window so unhit items gently sink,
	// while the question that sparked a spoken insight is reinforced instead.
	hitID := ""
	if shouldSpeak {
		hitID = prop.UnresolvedID
	}
	_, _ = c.unresolved.DecayExcept(0.90, hitID)

	if !shouldSpeak {
		return &prop, false, nil
	}

	if c.OnSpeak != nil {
		if err := c.OnSpeak(ctx, prop); err == nil {
			prop.Status = ColliderStatusPushed
			prop.PushedAt = c.now().Unix()
			_, _ = c.db.ExecContext(ctx,
				`UPDATE collider_proposals SET status = ?, pushed_at = ? WHERE proposal_id = ?`,
				prop.Status, prop.PushedAt, prop.ProposalID,
			)
		}
	}
	return &prop, true, nil
}

// ListProposals returns non-silent proposals for the WebUI proposal queue.
func (c *Collider) ListProposals(ctx context.Context, limit int) ([]ColliderProposal, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := c.db.QueryContext(ctx,
		`SELECT proposal_id, unresolved_id, trigger_fragment, insight_md, confidence, status, pushed_at, created_at
		 FROM collider_proposals WHERE status != 'silent' ORDER BY created_at DESC LIMIT ?`, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ColliderProposal
	for rows.Next() {
		var p ColliderProposal
		if err := rows.Scan(&p.ProposalID, &p.UnresolvedID, &p.TriggerFragment, &p.InsightMD,
			&p.Confidence, &p.Status, &p.PushedAt, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpdateProposalStatus marks a proposal accepted or dismissed by the user.
func (c *Collider) UpdateProposalStatus(ctx context.Context, proposalID, status string) error {
	if status != ColliderStatusAccepted && status != ColliderStatusDismissed {
		return fmt.Errorf("collider: invalid status %q", status)
	}
	res, err := c.db.ExecContext(ctx,
		`UPDATE collider_proposals SET status = ? WHERE proposal_id = ?`, status, proposalID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("collider: proposal %q not found", proposalID)
	}
	return nil
}
