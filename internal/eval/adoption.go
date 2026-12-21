// SPDX-License-Identifier: AGPL-3.0-or-later

package eval

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The closed action vocabulary of proactive_feedback_events.action. Anything
// outside it is refused at the write, so the rate cannot silently absorb a
// spelling nobody defined.
const (
	ActionAdopted   = "adopted"
	ActionEdited    = "edited"
	ActionDismissed = "dismissed"
	ActionUndone    = "undone"
	ActionMissed    = "missed"
)

// The feedback channels that write proactive_feedback_events rows.
const (
	SourceCardResolve       = "card_resolve"
	SourceDraftEdit         = "draft_edit"
	SourceMissedOpportunity = "missed_opportunity"
)

// SyntheticSource labels a row written by the local self-test rather than by
// real user behaviour. proactive_feedback_events has no dedicated flag
// column, so the source is the label — and every summary excludes it from the
// rate, counts it separately, and refuses to call a gate measured while it is
// all the sample there is.
const SyntheticSource = "selftest"

// AdoptionRateThreshold is the design's falsifiable bar for proactive work:
// at least 40% of the cards a user actually decided on must be adopted.
const AdoptionRateThreshold = 0.40

// DefaultAdoptionWindow is the window a summary uses when the caller names
// none: the design's two weeks of continuous real use.
const DefaultAdoptionWindow = 14 * 24 * time.Hour

// Gate verdicts shared by the blind-eval and adoption summaries. A gate that
// was never measured is not a gate that passed.
const (
	GateUnmeasured = "unmeasured"
	GatePassed     = "passed"
	GateFailed     = "failed"
)

// AdoptionEvent is one row of proactive_feedback_events.
type AdoptionEvent struct {
	ID           string  `json:"id"`
	CardID       string  `json:"card_id"`
	Source       string  `json:"source"`
	Action       string  `json:"action"`
	EditDistance float64 `json:"edit_distance"`
	CreatedAt    int64   `json:"created_at"`
}

// AdoptionSummary is the adoption rate over one time window, always carrying
// the raw counts it was computed from. Rate is meaningless without
// Denominator, so Text never prints one without the other.
type AdoptionSummary struct {
	Window        time.Duration `json:"window_nanos"`
	SinceUnix     int64         `json:"since_unix"`
	UntilUnix     int64         `json:"until_unix"`
	Adopted       int           `json:"adopted"`
	Edited        int           `json:"edited"`
	Dismissed     int           `json:"dismissed"`
	Undone        int           `json:"undone"`
	Missed        int           `json:"missed"`
	SyntheticRows int           `json:"synthetic_rows"`
	Denominator   int           `json:"denominator"`
	Rate          float64       `json:"rate"`
	Threshold     float64       `json:"threshold"`
	Measured      bool          `json:"measured"`
	MeetsGate     bool          `json:"meets_gate"`
	Gate          string        `json:"gate"`
}

// AdoptionStore records and summarizes per-event proactive feedback in
// SQLite (proactive_feedback_events). proactive_policy keeps aggregated
// weights only; this table is what makes a rate over a window derivable.
type AdoptionStore struct {
	db  *sql.DB
	now func() time.Time
}

func NewAdoptionStore(db *sql.DB) *AdoptionStore {
	return &AdoptionStore{db: db, now: time.Now}
}

func validAction(action string) bool {
	switch action {
	case ActionAdopted, ActionEdited, ActionDismissed, ActionUndone, ActionMissed:
		return true
	}
	return false
}

// Record appends one feedback event. editDistance is the normalised distance
// between the prefab draft and what the user kept (0 for a verbatim adoption)
// and is clamped into [0, 1].
func (s *AdoptionStore) Record(ctx context.Context, cardID, source, action string, editDistance float64) (AdoptionEvent, error) {
	a := strings.ToLower(strings.TrimSpace(action))
	if !validAction(a) {
		return AdoptionEvent{}, fmt.Errorf("eval/adoption: invalid action %q (expected adopted, edited, dismissed, undone, or missed)", action)
	}
	if editDistance < 0 {
		editDistance = 0
	} else if editDistance > 1 {
		editDistance = 1
	}
	ev := AdoptionEvent{
		ID:           "pfe-" + uuid.NewString(),
		CardID:       strings.TrimSpace(cardID),
		Source:       strings.TrimSpace(source),
		Action:       a,
		EditDistance: editDistance,
		CreatedAt:    s.now().Unix(),
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO proactive_feedback_events(id, card_id, source, action, edit_distance, created_at)
		 VALUES(?, ?, ?, ?, ?, ?)`,
		ev.ID, ev.CardID, ev.Source, ev.Action, ev.EditDistance, ev.CreatedAt,
	)
	return ev, err
}

// RecordSynthetic appends a self-test row. It is stored with the reserved
// SyntheticSource label, which every summary excludes from the rate.
func (s *AdoptionStore) RecordSynthetic(ctx context.Context, cardID, action string, editDistance float64) (AdoptionEvent, error) {
	return s.Record(ctx, cardID, SyntheticSource, action, editDistance)
}

// DeleteSynthetic removes every self-test row and reports how many went. Real
// rows are never touched.
func (s *AdoptionStore) DeleteSynthetic(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM proactive_feedback_events WHERE source = ?`, SyntheticSource)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Summary computes adopted / (adopted + edited + dismissed + undone) over the
// window. A missed opportunity is a perception failure, not a decision about
// a card, so it is reported but never enters the denominator. A window with
// no real events — empty, or holding only self-test rows — reports the gate as
// unmeasured rather than as passed.
func (s *AdoptionStore) Summary(ctx context.Context, window time.Duration) (AdoptionSummary, error) {
	if window <= 0 {
		window = DefaultAdoptionWindow
	}
	now := s.now()
	rep := AdoptionSummary{
		Window:    window,
		SinceUnix: now.Add(-window).Unix(),
		UntilUnix: now.Unix(),
		Threshold: AdoptionRateThreshold,
		Gate:      GateUnmeasured,
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT action, COUNT(*) FROM proactive_feedback_events
		 WHERE created_at >= ? AND created_at <= ? AND source <> ?
		 GROUP BY action`,
		rep.SinceUnix, rep.UntilUnix, SyntheticSource)
	if err != nil {
		return rep, err
	}
	defer rows.Close()
	for rows.Next() {
		var action string
		var cnt int
		if err := rows.Scan(&action, &cnt); err != nil {
			return rep, err
		}
		switch action {
		case ActionAdopted:
			rep.Adopted = cnt
		case ActionEdited:
			rep.Edited = cnt
		case ActionDismissed:
			rep.Dismissed = cnt
		case ActionUndone:
			rep.Undone = cnt
		case ActionMissed:
			rep.Missed = cnt
		}
	}
	if err := rows.Err(); err != nil {
		return rep, err
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM proactive_feedback_events
		 WHERE created_at >= ? AND created_at <= ? AND source = ?`,
		rep.SinceUnix, rep.UntilUnix, SyntheticSource).Scan(&rep.SyntheticRows); err != nil {
		return rep, err
	}

	rep.Denominator = rep.Adopted + rep.Edited + rep.Dismissed + rep.Undone
	if rep.Denominator > 0 {
		rep.Rate = float64(rep.Adopted) / float64(rep.Denominator)
		rep.Measured = true
		rep.MeetsGate = rep.Rate >= rep.Threshold
		rep.Gate = gateStatus(true, rep.MeetsGate)
	}
	return rep, nil
}

// Text renders the summary for a terminal. The raw counts and the window are
// always printed; a rate is never printed without the sample it came from,
// and an unmeasured gate says so instead of claiming a pass.
func (s AdoptionSummary) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "adoption (last %s): adopted=%d edited=%d dismissed=%d undone=%d missed=%d (n=%d real events, %d synthetic)\n",
		windowLabel(s.Window), s.Adopted, s.Edited, s.Dismissed, s.Undone, s.Missed, s.Denominator, s.SyntheticRows)
	if !s.Measured {
		b.WriteString("  adoption rate: unmeasured (no real events in the window)\n")
		b.WriteString("  gate: unmeasured (a synthetic or empty sample cannot satisfy the gate)\n")
		return b.String()
	}
	fmt.Fprintf(&b, "  adoption rate %.1f%% over n=%d (threshold %.1f%%)\n",
		s.Rate*100, s.Denominator, s.Threshold*100)
	fmt.Fprintf(&b, "  gate: %s\n", s.Gate)
	return b.String()
}

func gateStatus(measured, meets bool) string {
	switch {
	case !measured:
		return GateUnmeasured
	case meets:
		return GatePassed
	default:
		return GateFailed
	}
}

// windowLabel renders a window as whole days when it is one, else as hours.
func windowLabel(d time.Duration) string {
	if d <= 0 {
		return "0h"
	}
	if d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	}
	return fmt.Sprintf("%dh", int(d/time.Hour))
}
