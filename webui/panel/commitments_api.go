// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/security"
)

type commitmentView struct {
	defense.Commitment
	DirectionLabel string `json:"direction_label"`
	Waiting        bool   `json:"waiting"`
	WaitingDays    int    `json:"waiting_days"`
	Overdue        bool   `json:"overdue"`
}

func commitmentViewOf(c defense.Commitment, now time.Time) commitmentView {
	view := commitmentView{Commitment: c}
	if strings.EqualFold(c.Direction, defense.DirectionTheyOwe) {
		view.DirectionLabel = "they_owe"
	} else {
		view.DirectionLabel = "i_owe"
	}
	view.Waiting = strings.EqualFold(c.Status, defense.CommitmentStatusWaitingOther)
	if view.Waiting && c.WaitingSince > 0 {
		days := int(now.Sub(time.Unix(c.WaitingSince, 0)).Hours() / 24)
		if days < 0 {
			days = 0
		}
		view.WaitingDays = days
	}
	view.Overdue = strings.EqualFold(c.Status, defense.CommitmentStatusOverdue) || (c.DueAt > 0 && c.DueAt < now.Unix() && (strings.EqualFold(c.Status, defense.CommitmentStatusConfirmed) || strings.EqualFold(c.Status, defense.CommitmentStatusWaitingOther)))
	return view
}

// assistantListCommitments serves GET /api/assistant/commitments — the
// commitment ledger with direction and waiting/overdue projection. Without
// ?status= it lists every non-terminal commitment (proposed, draft,
// confirmed, waiting_other, overdue); ?status=all includes terminal rows.
func (h *handler) assistantListCommitments(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	ctx := r.Context()
	ledger := defense.NewCommitmentLedger(h.db)
	now := time.Now()
	status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	rows, err := loadCommitments(ctx, h.db, ledger, status, now)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	views := make([]commitmentView, 0, len(rows))
	counts := map[string]int{"proposed": 0, "draft": 0, "confirmed": 0, "waiting_other": 0, "overdue": 0, "waiting": 0}
	for _, c := range rows {
		v := commitmentViewOf(c, now)
		views = append(views, v)
		counts[strings.ToLower(c.Status)]++
		if v.Waiting {
			counts["waiting"]++
		}
		if v.Overdue {
			counts["overdue"]++
		}
	}
	writeJSON(w, map[string]any{
		"ok":          true,
		"commitments": views,
		"counts":      counts,
		"statuses":    []string{"all", "proposed", "draft", "confirmed", "waiting_other", "overdue", "waiting", "terminal"},
		"actions":     []string{"confirm", "waiting", "overdue", "fulfill", "cancel", "dismiss"},
		"server_time": now.Unix(),
	})
}

func loadCommitments(ctx context.Context, db *sql.DB, ledger *defense.CommitmentLedger, filter string, now time.Time) ([]defense.Commitment, error) {
	switch filter {
	case "all":
		return ledger.List(ctx, 100)
	case "proposed":
		return queryCommitmentsByStatus(ctx, db, []string{defense.CommitmentStatusProposed})
	case "draft":
		return queryCommitmentsByStatus(ctx, db, []string{defense.CommitmentStatusDraft})
	case "confirmed":
		return queryCommitmentsByStatus(ctx, db, []string{defense.CommitmentStatusConfirmed})
	case "waiting_other", "waiting":
		return queryCommitmentsByStatus(ctx, db, []string{defense.CommitmentStatusWaitingOther})
	case "overdue":
		return queryCommitmentsByStatus(ctx, db, []string{defense.CommitmentStatusOverdue})
	case "terminal":
		return queryCommitmentsByStatus(ctx, db, []string{defense.CommitmentStatusFulfilled, defense.CommitmentStatusCancelled, defense.CommitmentStatusDismissed})
	default:
		// Mark overdue rows lazily so the list shows the state the clock implies.
		_, _ = ledger.MarkOverdue(ctx, now.Unix())
		return ledger.ListOpenAll(ctx, 100)
	}
}

func queryCommitmentsByStatus(ctx context.Context, db *sql.DB, statuses []string) ([]defense.Commitment, error) {
	if len(statuses) == 0 {
		return []defense.Commitment{}, nil
	}
	q := `SELECT commitment_id, counterparty, summary, action_class, grant_id, status, direction, source_kind, source_ref, evidence_ref, confidence, dedupe_hash, due_at, waiting_since, last_followup_at, epoch, created_at, updated_at FROM commitment_ledger WHERE status IN (`
	args := make([]any, 0, len(statuses))
	for i, s := range statuses {
		if i > 0 {
			q += ","
		}
		q += "?"
		args = append(args, s)
	}
	q += `) ORDER BY CASE WHEN due_at > 0 THEN due_at ELSE 9999999999 END ASC, created_at DESC LIMIT 100`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []defense.Commitment
	for rows.Next() {
		var c defense.Commitment
		if err := rows.Scan(&c.CommitmentID, &c.Counterparty, &c.Summary, &c.ActionClass, &c.GrantID, &c.Status, &c.Direction, &c.SourceKind, &c.SourceRef, &c.EvidenceRef, &c.Confidence, &c.DedupeHash, &c.DueAt, &c.WaitingSince, &c.LastFollowupAt, &c.Epoch, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

type commitmentActionRequest struct {
	Action          string `json:"action"`
	ConfirmAndGrant bool   `json:"confirm_and_grant,omitempty"`
}

type createCommitmentRequest struct {
	Counterparty string `json:"counterparty"`
	Summary      string `json:"summary"`
	Direction    string `json:"direction,omitempty"` // i_owe | they_owe
	DueAt        int64  `json:"due_at,omitempty"`
	SourceRef    string `json:"source_ref,omitempty"`
}

// assistantCreateCommitment serves POST /api/assistant/commitments — lets users
// add a manual commitment directly from the Console with optional due date.
func (h *handler) assistantCreateCommitment(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var req createCommitmentRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		writeErr(w, http.StatusBadRequest, errors.New("summary is required"))
		return
	}
	counterparty := strings.TrimSpace(req.Counterparty)
	if counterparty == "" {
		counterparty = "self"
	}
	direction := defense.DirectionIOwe
	if strings.EqualFold(strings.TrimSpace(req.Direction), defense.DirectionTheyOwe) {
		direction = defense.DirectionTheyOwe
	}
	ledger := defense.NewCommitmentLedger(h.db)
	rec, err := ledger.RecordExtracted(r.Context(), defense.Commitment{
		Counterparty: counterparty,
		Summary:      summary,
		ActionClass:  "commitment.accept",
		Direction:    direction,
		SourceKind:   "manual",
		SourceRef:    strings.TrimSpace(req.SourceRef),
		EvidenceRef:  strings.TrimSpace(req.SourceRef),
		Confidence:   1.0,
		DueAt:        req.DueAt,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "commitment": commitmentViewOf(rec, time.Now())})
}

// assistantCommitmentAction serves POST /api/assistant/commitments/{id}/action —
// manual confirmation and lifecycle transitions from the Console. confirm and
// waiting require an active commitment.accept Grant (or any active grant for
// the commitment's action class), matching the tool path.
func (h *handler) assistantCommitmentAction(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeErr(w, http.StatusBadRequest, errors.New("commitment id is required"))
		return
	}
	var req commitmentActionRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	ctx := r.Context()
	ledger := defense.NewCommitmentLedger(h.db)
	switch action {
	case "confirm":
		c, err := ledger.Get(ctx, id)
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		grantID := ""
		if gs, gerr := defense.NewGrantStore(h.db).ListActive(ctx); gerr == nil {
			for _, g := range gs {
				if strings.EqualFold(strings.TrimSpace(g.ActionClass), strings.TrimSpace(c.ActionClass)) {
					grantID = g.GrantID
					break
				}
			}
		}
		if grantID == "" {
			if !req.ConfirmAndGrant {
				// Return structured metadata so the Console can offer an explicit
				// one-click grant + confirm prompt while keeping the kernel strict.
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-OpenPanda-Error", "grant_required")
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":        defense.ErrGrantMismatch.Error(),
					"code":         "grant_required",
					"action_class": c.ActionClass,
				})
				return
			}
			g, gerr := defense.NewGrantStore(h.db).CreateUserGrant(ctx, c.ActionClass, "{}", 0, "user_confirmed")
			if gerr != nil {
				writeErr(w, http.StatusInternalServerError, gerr)
				return
			}
			_ = security.NewAudit(h.db).Record(ctx, security.Entry{
				Who:    "console_user",
				What:   "grant_and_confirm_commitment",
				Target: id,
				Result: "ok",
				Detail: "action_class=" + c.ActionClass + " grant_id=" + g.GrantID,
			})
			grantID = g.GrantID
		}
		if err := ledger.Confirm(ctx, id, grantID); err != nil {
			code := http.StatusConflict
			if errors.Is(err, defense.ErrCommitmentNotFound) {
				code = http.StatusNotFound
			}
			writeErr(w, code, err)
			return
		}
		_ = proactive.NewLoopStore(h.db).RecordImplicitFeedback(ctx, "kind:commitment", "kind", 0.04)
	case "waiting":
		if err := ledger.MarkWaiting(ctx, id); err != nil {
			code := http.StatusConflict
			if errors.Is(err, defense.ErrCommitmentNotFound) {
				code = http.StatusNotFound
			}
			writeErr(w, code, err)
			return
		}
	case "overdue":
		if _, err := ledger.MarkOverdue(ctx, 0); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	case "fulfill":
		if err := ledger.UpdateStatus(ctx, id, defense.CommitmentStatusFulfilled); err != nil {
			writeErr(w, commitmentErrCode(err), err)
			return
		}
	case "cancel":
		if err := ledger.UpdateStatus(ctx, id, defense.CommitmentStatusCancelled); err != nil {
			writeErr(w, commitmentErrCode(err), err)
			return
		}
	case "dismiss":
		if err := ledger.UpdateStatus(ctx, id, defense.CommitmentStatusDismissed); err != nil {
			writeErr(w, commitmentErrCode(err), err)
			return
		}
		_ = proactive.NewLoopStore(h.db).RecordImplicitFeedback(ctx, "kind:commitment", "kind", -0.06)
	default:
		writeErr(w, http.StatusBadRequest, errors.New("unknown commitment action"))
		return
	}
	c, err := ledger.Get(ctx, id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "commitment": commitmentViewOf(c, time.Now())})
}

func commitmentErrCode(err error) int {
	switch {
	case errors.Is(err, defense.ErrCommitmentNotFound):
		return http.StatusNotFound
	case errors.Is(err, defense.ErrCommitmentInvalidTransition), errors.Is(err, defense.ErrGrantMismatch):
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}
