// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Xustalis/OpenPanda/internal/plan"
)

// SubPlanProposalStatus tracks the lifecycle of a sub-main node's dynamic
// sub-plan proposal before it is spliced into the parent plan.
const (
	SubPlanStatusPending  = "pending"
	SubPlanStatusApproved = "approved"
	SubPlanStatusRejected = "rejected"
	SubPlanStatusSpliced  = "spliced"
)

var ErrSubPlanNotFound = errors.New("core: sub-plan proposal not found")

// SubPlanProposal is a durable proposal submitted by an executing node
// requesting promotion to sub-main for a dynamic sub-DAG.
type SubPlanProposal struct {
	ProposalID   string    `json:"proposal_id"`
	ParentPlanID string    `json:"parent_plan_id"`
	AnchorStage  string    `json:"anchor_stage"`
	SourceTaskID string    `json:"source_task_id,omitempty"`
	ProposerNode string    `json:"proposer_node,omitempty"`
	SubPlan      plan.Plan `json:"sub_plan"`
	Rationale    string    `json:"rationale,omitempty"`
	Status       string    `json:"status"`
	CreatedAt    int64     `json:"created_at"`
	ResolvedAt   int64     `json:"resolved_at,omitempty"`
}

// SubPlanStore manages sub-main dynamic plan proposals in SQLite (Schema V86).
type SubPlanStore struct {
	db *sql.DB
}

// NewSubPlanStore wraps an already-migrated OpenPanda SQLite handle.
func NewSubPlanStore(db *sql.DB) *SubPlanStore {
	return &SubPlanStore{db: db}
}

// Propose validates the proposed sub-plan and records it in pending state for
// tier-2 owner review (CLI, WebUI, or mobile approval card).
func (s *SubPlanStore) Propose(ctx context.Context, p SubPlanProposal) (SubPlanProposal, error) {
	if strings.TrimSpace(p.ParentPlanID) == "" || strings.TrimSpace(p.AnchorStage) == "" {
		return SubPlanProposal{}, fmt.Errorf("subplan: parent_plan_id and anchor_stage are required")
	}
	if err := plan.Validate(p.SubPlan); err != nil {
		return SubPlanProposal{}, fmt.Errorf("subplan: invalid sub_plan: %w", err)
	}
	if p.ProposalID == "" {
		p.ProposalID = "spp_" + uuid.NewString()[:8]
	}
	p.Status = SubPlanStatusPending
	p.CreatedAt = time.Now().Unix()

	raw, err := json.Marshal(p.SubPlan)
	if err != nil {
		return SubPlanProposal{}, err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO subplan_proposals
		 (proposal_id, parent_plan_id, anchor_stage, source_task_id, proposer_node, plan_json, rationale, status, created_at, resolved_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		p.ProposalID, p.ParentPlanID, p.AnchorStage, p.SourceTaskID, p.ProposerNode,
		string(raw), p.Rationale, p.Status, p.CreatedAt,
	)
	if err != nil {
		return SubPlanProposal{}, err
	}
	return p, nil
}

// Get retrieves one sub-plan proposal by ID.
func (s *SubPlanStore) Get(ctx context.Context, proposalID string) (SubPlanProposal, error) {
	var p SubPlanProposal
	var raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT proposal_id, parent_plan_id, anchor_stage, source_task_id, proposer_node, plan_json, rationale, status, created_at, resolved_at
		 FROM subplan_proposals WHERE proposal_id = ?`, proposalID,
	).Scan(&p.ProposalID, &p.ParentPlanID, &p.AnchorStage, &p.SourceTaskID, &p.ProposerNode,
		&raw, &p.Rationale, &p.Status, &p.CreatedAt, &p.ResolvedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return SubPlanProposal{}, ErrSubPlanNotFound
	}
	if err != nil {
		return SubPlanProposal{}, err
	}
	if err := json.Unmarshal([]byte(raw), &p.SubPlan); err != nil {
		return SubPlanProposal{}, err
	}
	return p, nil
}

// ListPending returns all pending sub-plan proposals for parentPlanID (or all
// plans when parentPlanID is empty).
func (s *SubPlanStore) ListPending(ctx context.Context, parentPlanID string) ([]SubPlanProposal, error) {
	query := `SELECT proposal_id, parent_plan_id, anchor_stage, source_task_id, proposer_node, plan_json, rationale, status, created_at, resolved_at
		 FROM subplan_proposals WHERE status = 'pending'`
	var args []any
	if parentPlanID != "" {
		query += ` AND parent_plan_id = ?`
		args = append(args, parentPlanID)
	}
	query += ` ORDER BY created_at DESC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SubPlanProposal
	for rows.Next() {
		var p SubPlanProposal
		var raw string
		if err := rows.Scan(&p.ProposalID, &p.ParentPlanID, &p.AnchorStage, &p.SourceTaskID, &p.ProposerNode,
			&raw, &p.Rationale, &p.Status, &p.CreatedAt, &p.ResolvedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &p.SubPlan); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ApproveAndSplice transitions a pending proposal to spliced and returns the
// validated merged parent plan.
func (s *SubPlanStore) ApproveAndSplice(ctx context.Context, proposalID string, parent plan.Plan) (plan.Plan, error) {
	p, err := s.Get(ctx, proposalID)
	if err != nil {
		return plan.Plan{}, err
	}
	if p.Status != SubPlanStatusPending {
		return plan.Plan{}, fmt.Errorf("subplan %s is %s, not pending", proposalID, p.Status)
	}
	merged, err := plan.SpliceSubPlan(parent, p.AnchorStage, p.SubPlan)
	if err != nil {
		return plan.Plan{}, err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE subplan_proposals SET status = ?, resolved_at = ? WHERE proposal_id = ? AND status = 'pending'`,
		SubPlanStatusSpliced, time.Now().Unix(), proposalID,
	)
	if err != nil {
		return plan.Plan{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return plan.Plan{}, fmt.Errorf("subplan %s already resolved", proposalID)
	}
	return merged, nil
}

// Reject marks a pending sub-plan proposal as rejected.
func (s *SubPlanStore) Reject(ctx context.Context, proposalID string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE subplan_proposals SET status = ?, resolved_at = ? WHERE proposal_id = ? AND status = 'pending'`,
		SubPlanStatusRejected, time.Now().Unix(), proposalID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrSubPlanNotFound
	}
	return nil
}
