// SPDX-License-Identifier: AGPL-3.0-or-later

package defense

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	CommitmentStatusProposed     = "proposed"
	CommitmentStatusDraft        = "draft"
	CommitmentStatusConfirmed    = "confirmed"
	CommitmentStatusWaitingOther = "waiting_other"
	CommitmentStatusOverdue      = "overdue"
	CommitmentStatusFulfilled    = "fulfilled"
	CommitmentStatusCancelled    = "cancelled"
	CommitmentStatusDismissed    = "dismissed"
)

const (
	DirectionIOwe    = "i_owe"
	DirectionTheyOwe = "they_owe"
)

// ErrCommitmentInvalidTransition is returned when a state change is not
// allowed by the commitment state machine.
var ErrCommitmentInvalidTransition = errors.New("defense: invalid commitment state transition")

// ErrCommitmentUncertainOutcome is returned when a transition is repeated on
// an already-terminal commitment. Callers should treat it as idempotent
// rather than retrying blindly.
var ErrCommitmentUncertainOutcome = errors.New("defense: commitment already in a terminal state")

// Commitment represents one third-party obligation tracked in commitment_ledger.
type Commitment struct {
	CommitmentID   string  `json:"commitment_id"`
	Counterparty   string  `json:"counterparty"`
	Summary        string  `json:"summary"`
	ActionClass    string  `json:"action_class"`
	GrantID        string  `json:"grant_id,omitempty"`
	Status         string  `json:"status"`
	Direction      string  `json:"direction,omitempty"`
	SourceKind     string  `json:"source_kind,omitempty"`
	SourceRef      string  `json:"source_ref,omitempty"`
	EvidenceRef    string  `json:"evidence_ref,omitempty"`
	Confidence     float64 `json:"confidence,omitempty"`
	DedupeHash     string  `json:"dedupe_hash,omitempty"`
	DueAt          int64   `json:"due_at,omitempty"`
	WaitingSince   int64   `json:"waiting_since,omitempty"`
	LastFollowupAt int64   `json:"last_followup_at,omitempty"`
	Epoch          int64   `json:"epoch,omitempty"`
	CreatedAt      int64   `json:"created_at"`
	UpdatedAt      int64   `json:"updated_at"`
}

const commitmentColumns = `commitment_id, counterparty, summary, action_class, grant_id, status, direction, source_kind, source_ref, evidence_ref, confidence, dedupe_hash, due_at, waiting_since, last_followup_at, epoch, created_at, updated_at`

func scanCommitment(scan func(dest ...any) error) (Commitment, error) {
	var c Commitment
	err := scan(&c.CommitmentID, &c.Counterparty, &c.Summary, &c.ActionClass, &c.GrantID, &c.Status,
		&c.Direction, &c.SourceKind, &c.SourceRef, &c.EvidenceRef, &c.Confidence, &c.DedupeHash,
		&c.DueAt, &c.WaitingSince, &c.LastFollowupAt, &c.Epoch, &c.CreatedAt, &c.UpdatedAt)
	return c, err
}

// CommitmentLedger tracks external commitments so nothing binds the user silently.
// CommitmentAuditFunc records a commitment state transition into the
// security audit chain without importing security from defense.
type CommitmentAuditFunc func(ctx context.Context, what, target, result, detail string)

type CommitmentLedger struct {
	db    *sql.DB
	now   func() time.Time
	epoch int64
	audit CommitmentAuditFunc
}

func NewCommitmentLedger(db *sql.DB) *CommitmentLedger {
	return &CommitmentLedger{db: db, now: time.Now}
}

// WithEpoch returns a shallow copy of this ledger handle pinned to a brain lease epoch fence.
func (l *CommitmentLedger) WithEpoch(epoch int64) *CommitmentLedger {
	if l == nil {
		return nil
	}
	cp := *l
	cp.epoch = epoch
	return &cp
}

// WithAudit attaches an audit trail for commitment state transitions.
func (l *CommitmentLedger) WithAudit(a CommitmentAuditFunc) *CommitmentLedger {
	if l == nil {
		return nil
	}
	cp := *l
	cp.audit = a
	return &cp
}

func (l *CommitmentLedger) WithNow(now func() time.Time) *CommitmentLedger {
	if l == nil {
		return nil
	}
	cp := *l
	if now != nil {
		cp.now = now
	}
	return &cp
}

func commitmentDedupeHash(counterparty, summary, direction, sourceRef string) string {
	h := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(counterparty)) + "\n" +
		strings.ToLower(strings.TrimSpace(summary)) + "\n" +
		strings.ToLower(strings.TrimSpace(direction)) + "\n" +
		strings.TrimSpace(sourceRef)))
	return hex.EncodeToString(h[:])
}

func (l *CommitmentLedger) recordAudit(ctx context.Context, what, target, result, detail string) {
	if l == nil || l.audit == nil {
		return
	}
	l.audit(ctx, what, target, result, detail)
}

// RecordExtracted stores a commitment candidate extracted from a conversation
// or mail source. It is idempotent by (counterparty, summary, direction,
// sourceRef): a repeat sweep returns the existing commitment and does not
// create another row. Extracted rows always start in the "proposed" state
// because external content may never bind the user silently.
func (l *CommitmentLedger) RecordExtracted(ctx context.Context, c Commitment) (Commitment, error) {
	if l == nil || l.db == nil {
		return Commitment{}, errors.New("defense: commitment ledger has no database")
	}
	counterparty := strings.TrimSpace(c.Counterparty)
	summary := strings.TrimSpace(c.Summary)
	if counterparty == "" || summary == "" {
		return Commitment{}, errors.New("defense: extracted commitment needs counterparty and summary")
	}
	direction := strings.ToLower(strings.TrimSpace(c.Direction))
	if direction != DirectionTheyOwe {
		direction = DirectionIOwe
	}
	actionClass := strings.TrimSpace(c.ActionClass)
	if actionClass == "" {
		actionClass = "commitment.accept"
	}
	if _, ok := BuiltinActionClasses[actionClass]; !ok {
		return Commitment{}, fmt.Errorf("defense: unknown commitment action class %q", actionClass)
	}
	confidence := c.Confidence
	if confidence <= 0 || confidence > 1 {
		confidence = 0.6
	}
	sourceKind := strings.TrimSpace(c.SourceKind)
	if sourceKind == "" {
		sourceKind = "chat"
	}
	sourceRef := strings.TrimSpace(c.SourceRef)
	dedupe := commitmentDedupeHash(counterparty, summary, direction, sourceRef)
	now := l.now().Unix()

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return Commitment{}, err
	}
	defer func() { _ = tx.Rollback() }()
	effEpoch, err := checkBrainEpochFenceQ(ctx, tx, l.epoch)
	if err != nil {
		return Commitment{}, err
	}

	// Idempotent by dedupe hash: a repeated extraction returns the existing row.
	var existing Commitment
	row := tx.QueryRowContext(ctx, `SELECT `+commitmentColumns+` FROM commitment_ledger WHERE dedupe_hash = ?`, dedupe)
	existing, err = scanCommitment(row.Scan)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Commitment{}, err
	}

	c = Commitment{
		CommitmentID: uuid.NewString(),
		Counterparty: counterparty,
		Summary:      summary,
		ActionClass:  actionClass,
		Status:       CommitmentStatusProposed,
		Direction:    direction,
		SourceKind:   sourceKind,
		SourceRef:    sourceRef,
		EvidenceRef:  strings.TrimSpace(c.EvidenceRef),
		Confidence:   confidence,
		DedupeHash:   dedupe,
		DueAt:        c.DueAt,
		Epoch:        effEpoch,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO commitment_ledger(commitment_id, counterparty, summary, action_class, grant_id, status, direction, source_kind, source_ref, evidence_ref, confidence, dedupe_hash, due_at, waiting_since, last_followup_at, epoch, created_at, updated_at)
		 VALUES(?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?, ?)`,
		c.CommitmentID, c.Counterparty, c.Summary, c.ActionClass, c.Status, c.Direction, c.SourceKind, c.SourceRef, c.EvidenceRef, c.Confidence, c.DedupeHash, c.DueAt, c.Epoch, c.CreatedAt, c.UpdatedAt,
	)
	if err != nil {
		return Commitment{}, err
	}
	if err := tx.Commit(); err != nil {
		return Commitment{}, err
	}
	l.recordAudit(ctx, "commitment.extracted", c.CommitmentID, "proposed", "source="+c.SourceKind)
	return c, nil
}

func (l *CommitmentLedger) RecordDraft(ctx context.Context, counterparty, summary, actionClass string, dueAt int64) (Commitment, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return Commitment{}, err
	}
	defer func() { _ = tx.Rollback() }()
	effEpoch, err := checkBrainEpochFenceQ(ctx, tx, l.epoch)
	if err != nil {
		return Commitment{}, err
	}
	now := l.now().Unix()
	counterparty = strings.TrimSpace(counterparty)
	summary = strings.TrimSpace(summary)
	c := Commitment{
		CommitmentID: uuid.NewString(),
		Counterparty: counterparty,
		Summary:      summary,
		ActionClass:  strings.TrimSpace(actionClass),
		Status:       CommitmentStatusDraft,
		Direction:    DirectionIOwe,
		SourceKind:   "manual",
		DedupeHash:   commitmentDedupeHash(counterparty, summary, DirectionIOwe, ""),
		DueAt:        dueAt,
		Epoch:        effEpoch,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO commitment_ledger(commitment_id, counterparty, summary, action_class, grant_id, status, direction, source_kind, dedupe_hash, due_at, epoch, created_at, updated_at)
		 VALUES(?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.CommitmentID, c.Counterparty, c.Summary, c.ActionClass, c.Status, c.Direction, c.SourceKind, c.DedupeHash, c.DueAt, c.Epoch, c.CreatedAt, c.UpdatedAt,
	); err != nil {
		return Commitment{}, err
	}
	if err := tx.Commit(); err != nil {
		return Commitment{}, err
	}
	return c, nil
}

// Confirm moves draft or proposed to confirmed after validating the optional
// Grant against the commitment's action class.
func (l *CommitmentLedger) Confirm(ctx context.Context, commitmentID, grantID string) error {
	commitmentID = strings.TrimSpace(commitmentID)
	grantID = strings.TrimSpace(grantID)
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := checkBrainEpochFenceQ(ctx, tx, l.epoch); err != nil {
		return err
	}
	now := l.now().Unix()
	var actionClass, status string
	err = tx.QueryRowContext(ctx,
		`SELECT action_class, status FROM commitment_ledger WHERE commitment_id = ?`,
		commitmentID,
	).Scan(&actionClass, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrCommitmentNotFound
	}
	if err != nil {
		return err
	}
	if status != CommitmentStatusDraft && status != CommitmentStatusProposed {
		return ErrCommitmentNotFound
	}
	if grantID != "" {
		var grantClass string
		var revokedAt, expiresAt int64
		err = tx.QueryRowContext(ctx,
			`SELECT action_class, revoked_at, expires_at FROM action_grants WHERE grant_id = ?`,
			grantID,
		).Scan(&grantClass, &revokedAt, &expiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrGrantMismatch
		}
		if err != nil {
			return err
		}
		if revokedAt != 0 || (expiresAt != 0 && expiresAt <= now) || grantClass != actionClass {
			return ErrGrantMismatch
		}
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE commitment_ledger SET status = 'confirmed', grant_id = ?, updated_at = ?
		 WHERE commitment_id = ? AND status IN ('draft','proposed')`,
		grantID, now, commitmentID,
	)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrCommitmentNotFound
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	l.recordAudit(ctx, "commitment.confirmed", commitmentID, "confirmed", "from="+status)
	return nil
}

// MarkWaiting moves a confirmed commitment to waiting_other: the user has
// done their part and is waiting for the other party's response.
func (l *CommitmentLedger) MarkWaiting(ctx context.Context, commitmentID string) error {
	commitmentID = strings.TrimSpace(commitmentID)
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := checkBrainEpochFenceQ(ctx, tx, l.epoch); err != nil {
		return err
	}
	now := l.now().Unix()
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM commitment_ledger WHERE commitment_id = ?`, commitmentID).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCommitmentNotFound
		}
		return err
	}
	if status != CommitmentStatusConfirmed {
		return ErrCommitmentInvalidTransition
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE commitment_ledger SET status = 'waiting_other', waiting_since = ?, updated_at = ? WHERE commitment_id = ? AND status = 'confirmed'`,
		now, now, commitmentID,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	l.recordAudit(ctx, "commitment.waiting", commitmentID, "waiting_other", "from=confirmed")
	return nil
}

// RecordFollowup stamps a follow-up draft (or sent reminder) so the scheduler
// does not draft follow-ups repeatedly.
func (l *CommitmentLedger) RecordFollowup(ctx context.Context, commitmentID string, at int64) error {
	commitmentID = strings.TrimSpace(commitmentID)
	if at <= 0 {
		at = l.now().Unix()
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := checkBrainEpochFenceQ(ctx, tx, l.epoch); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE commitment_ledger SET last_followup_at = ?, updated_at = ? WHERE commitment_id = ?`,
		at, l.now().Unix(), commitmentID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkOverdue marks confirmed/waiting_other commitments whose due_at has
// passed and that have not been marked overdue yet. It is idempotent and is
// called by discovery/draft scheduling on every sweep.
func (l *CommitmentLedger) MarkOverdue(ctx context.Context, now int64) ([]Commitment, error) {
	if now <= 0 {
		now = l.now().Unix()
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := checkBrainEpochFenceQ(ctx, tx, l.epoch); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx,
		`UPDATE commitment_ledger SET status = 'overdue', updated_at = ?
		 WHERE due_at > 0 AND due_at < ?
		   AND status IN ('confirmed','waiting_other')
		 RETURNING `+commitmentColumns,
		now, now,
	)
	if err != nil {
		return nil, err
	}
	var out []Commitment
	for rows.Next() {
		c, err := scanCommitment(rows.Scan)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, c := range out {
		l.recordAudit(ctx, "commitment.overdue", c.CommitmentID, "overdue", "due_at exceeded")
	}
	return out, nil
}

// ListDueFollowups returns commitments that need a follow-up draft now:
// overdue commitments and waiting_other commitments that have been waiting
// past the given window without a follow-up.
func (l *CommitmentLedger) ListDueFollowups(ctx context.Context, now int64, limit int) ([]Commitment, error) {
	if now <= 0 {
		now = l.now().Unix()
	}
	if limit <= 0 {
		limit = 20
	}
	rows, err := l.db.QueryContext(ctx,
		`SELECT `+commitmentColumns+` FROM commitment_ledger
		 WHERE (status = 'overdue' AND (last_followup_at = 0 OR last_followup_at < ? - 86400))
		    OR (status = 'waiting_other' AND waiting_since > 0 AND waiting_since < ? - 3*86400 AND (last_followup_at = 0 OR last_followup_at < ? - 86400))
		 ORDER BY due_at ASC, created_at ASC LIMIT ?`,
		now, now, now, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Commitment
	for rows.Next() {
		c, err := scanCommitment(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (l *CommitmentLedger) UpdateStatus(ctx context.Context, commitmentID, status string) error {
	status = strings.ToLower(strings.TrimSpace(status))
	switch status {
	case CommitmentStatusDraft, CommitmentStatusConfirmed, CommitmentStatusCancelled, CommitmentStatusFulfilled,
		CommitmentStatusProposed, CommitmentStatusWaitingOther, CommitmentStatusOverdue, CommitmentStatusDismissed:
	default:
		return errors.New("defense: invalid commitment status")
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := checkBrainEpochFenceQ(ctx, tx, l.epoch); err != nil {
		return err
	}
	var current string
	err = tx.QueryRowContext(ctx, `SELECT status FROM commitment_ledger WHERE commitment_id = ?`, strings.TrimSpace(commitmentID)).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrCommitmentNotFound
	}
	if err != nil {
		return err
	}
	if !validCommitmentTransition(current, status) {
		return ErrCommitmentInvalidTransition
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE commitment_ledger SET status = ?, updated_at = ? WHERE commitment_id = ?`,
		status, l.now().Unix(), strings.TrimSpace(commitmentID),
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	l.recordAudit(ctx, "commitment.status", commitmentID, status, "from="+current)
	return nil
}

func validCommitmentTransition(from, to string) bool {
	if from == to {
		return true
	}
	switch from {
	case CommitmentStatusProposed:
		return to == CommitmentStatusDraft || to == CommitmentStatusConfirmed || to == CommitmentStatusDismissed || to == CommitmentStatusCancelled
	case CommitmentStatusDraft:
		return to == CommitmentStatusConfirmed || to == CommitmentStatusCancelled || to == CommitmentStatusDismissed
	case CommitmentStatusConfirmed:
		return to == CommitmentStatusWaitingOther || to == CommitmentStatusOverdue || to == CommitmentStatusFulfilled || to == CommitmentStatusCancelled
	case CommitmentStatusWaitingOther:
		return to == CommitmentStatusOverdue || to == CommitmentStatusFulfilled || to == CommitmentStatusConfirmed || to == CommitmentStatusCancelled
	case CommitmentStatusOverdue:
		return to == CommitmentStatusFulfilled || to == CommitmentStatusCancelled || to == CommitmentStatusWaitingOther
	case CommitmentStatusFulfilled, CommitmentStatusCancelled, CommitmentStatusDismissed:
		return false
	default:
		return false
	}
}

func escapeLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// CancelByMatch cancels every open commitment whose counterparty or summary
// contains needle. It is the deterministic half of "the user cancelled this";
// what the user meant is decided upstream, never by a keyword here.
func (l *CommitmentLedger) CancelByMatch(ctx context.Context, needle string) (int, error) {
	needle = strings.TrimSpace(needle)
	if needle == "" {
		return 0, nil
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := checkBrainEpochFenceQ(ctx, tx, l.epoch); err != nil {
		return 0, err
	}
	pat := "%" + escapeLikePattern(needle) + "%"
	res, err := tx.ExecContext(ctx,
		`UPDATE commitment_ledger SET status = 'cancelled', updated_at = ?
		 WHERE status IN ('draft', 'confirmed', 'proposed', 'waiting_other', 'overdue') AND (counterparty LIKE ? ESCAPE '\' OR summary LIKE ? ESCAPE '\')`,
		l.now().Unix(), pat, pat)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (l *CommitmentLedger) ListOpen(ctx context.Context, limit int) ([]Commitment, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := l.db.QueryContext(ctx,
		`SELECT `+commitmentColumns+` FROM commitment_ledger
		 WHERE status IN ('draft', 'confirmed')
		 ORDER BY CASE WHEN due_at > 0 THEN due_at ELSE 9999999999 END ASC, created_at DESC
		 LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Commitment
	for rows.Next() {
		c, err := scanCommitment(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListOpenAll returns every non-terminal commitment including proposed,
// waiting_other and overdue rows, for inbox/brief surfaces.
func (l *CommitmentLedger) ListOpenAll(ctx context.Context, limit int) ([]Commitment, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := l.db.QueryContext(ctx,
		`SELECT `+commitmentColumns+` FROM commitment_ledger
		 WHERE status IN ('proposed','draft','confirmed','waiting_other','overdue')
		 ORDER BY CASE WHEN due_at > 0 THEN due_at ELSE 9999999999 END ASC, created_at DESC
		 LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Commitment
	for rows.Next() {
		c, err := scanCommitment(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (l *CommitmentLedger) Get(ctx context.Context, commitmentID string) (Commitment, error) {
	row := l.db.QueryRowContext(ctx, `SELECT `+commitmentColumns+` FROM commitment_ledger WHERE commitment_id = ?`, strings.TrimSpace(commitmentID))
	c, err := scanCommitment(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Commitment{}, ErrCommitmentNotFound
	}
	return c, err
}

func (l *CommitmentLedger) List(ctx context.Context, limit int) ([]Commitment, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := l.db.QueryContext(ctx,
		`SELECT `+commitmentColumns+` FROM commitment_ledger ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Commitment
	for rows.Next() {
		c, err := scanCommitment(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
