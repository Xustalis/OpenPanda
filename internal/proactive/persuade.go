// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"github.com/Xustalis/OpenPanda/internal/eval"
	"github.com/Xustalis/OpenPanda/internal/security"
	"regexp"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/google/uuid"
)

var (
	ErrPersuasionNotApplicable = errors.New("proactive/persuade: persuasion applies only to private entries")
	ErrPersuasionNotFound      = errors.New("proactive/persuade: persuasion proposal not found")
)

var (
	redactEmailRe   = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	redactPhoneRe   = regexp.MustCompile(`\b1[3-9]\d{9}\b|\b\d{3}[-.\s]\d{3,4}[-.\s]\d{4}\b`)
	redactAmountRe  = regexp.MustCompile(`[¥$€£]\s?\d[\d,]*(?:\.\d+)?|\d[\d,]*(?:\.\d+)?\s?(?:元|万元|美元|USD|CNY)`)
	redactAcctRe    = regexp.MustCompile(`\b\d{10,20}\b`)
	redactNameRe    = regexp.MustCompile(`(?:姓名|联系人|收件人|医生|患者)[:：]\s*[^\s,，。；;]{2,8}`)
	redactAddressRe = regexp.MustCompile(`(?:[\p{Han}]{2,8}(?:省|市|区|县|路|街|大道)[^\s,，。；;]{1,24}(?:\d+号(?:楼|院|单元|室)?)|\b\d{1,5}\s+[A-Z][a-z]+(?:\s+[A-Z][a-z]+)*\s+(?:St|Street|Ave|Avenue|Rd|Road|Blvd|Ln|Lane|Dr|Drive)\b)`)
)

// Persuasion represents a pending proposal asking the user for explicit consent
// before sharing a deterministically redacted copy of a private matter with a
// helpful mesh peer.
type Persuasion struct {
	PersuasionID    string `json:"persuasion_id"`
	EntryID         string `json:"entry_id"`
	PeerID          string `json:"peer_id"`
	PeerName        string `json:"peer_name"`
	Reason          string `json:"reason"`
	ProposedSummary string `json:"proposed_summary"`
	Digest          string `json:"digest"`
	Redacted        bool   `json:"redacted"`
}

// Persuader manages the consent-first persuasion flow for private entries.
type Persuader struct {
	store  *memory.LongTermStore
	sender func(ctx context.Context, peerID, summary string) error

	db *sql.DB
}

func NewPersuader(db *sql.DB, sender func(ctx context.Context, peerID, summary string) error) *Persuader {
	return &Persuader{
		store:  memory.NewLongTermStore(db),
		sender: sender,
		db:     db,
	}
}

// DeterministicRedact removes emails, phone numbers, currency amounts, and long
// account numbers using deterministic regex rules (zero LLM calls).
func DeterministicRedact(s string) string {
	out := redactEmailRe.ReplaceAllString(s, "[已脱敏邮箱]")
	out = redactPhoneRe.ReplaceAllString(out, "[已脱敏电话]")
	out = redactAmountRe.ReplaceAllString(out, "[已脱敏金额]")
	out = redactAcctRe.ReplaceAllString(out, "[已脱敏账号]")
	out = redactNameRe.ReplaceAllString(out, "[已脱敏姓名]")
	out = redactAddressRe.ReplaceAllString(out, "[已脱敏地址]")
	return strings.TrimSpace(out)
}

// Propose builds a persuasion proposal for a private entry without sending
// anything over the network. Non-private (e.g. shared) entries are rejected.
func (p *Persuader) Propose(ctx context.Context, entryID, peerID, peerName string) (Persuasion, error) {
	e, err := p.store.GetEntry(ctx, entryID)
	if err != nil {
		return Persuasion{}, err
	}
	if e.Visibility != memory.VisibilityPrivate {
		return Persuasion{}, ErrPersuasionNotApplicable
	}
	peerID = strings.TrimSpace(peerID)
	if peerID == "" || e.Status != memory.EntryStatusActive {
		return Persuasion{}, ErrPersuasionNotApplicable
	}
	if strings.TrimSpace(peerName) == "" {
		peerName = peerID
	}
	prop := preview("prs-"+uuid.NewString(), peerID, e)
	prop.Reason = fmt.Sprintf("请核对接收设备 @%s 和分享预览，再决定是否发送。", peerName)
	now := time.Now().Unix()
	if _, err := p.db.ExecContext(ctx, `DELETE FROM peer_consents WHERE expires_at<=?`, now); err != nil {
		return Persuasion{}, err
	}
	_, err = p.db.ExecContext(ctx, `INSERT INTO peer_consents(id,entry_id,peer_id,digest,expires_at) VALUES(?,?,?,?,?)`, prop.PersuasionID, e.EntryID, peerID, prop.Digest, now+900)
	return prop, err
}

// Only the local approval UI receives the digest. The model cannot authorize a send.
func preview(id, peer string, e memory.Entry) Persuasion {
	summary := DeterministicRedact(security.Redact(e.Content))
	digest := sha256.Sum256([]byte(fmt.Sprintf("%q/%q/%q/%q/%q", id, e.EntryID, peer, e.Content, summary)))
	return Persuasion{PersuasionID: id, EntryID: e.EntryID, PeerID: peer, PeerName: peer, ProposedSummary: summary, Redacted: true, Digest: fmt.Sprintf("%x", digest)}
}

func (p *Persuader) Pending(ctx context.Context) ([]Persuasion, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT id,entry_id,peer_id,digest FROM peer_consents WHERE expires_at>? ORDER BY expires_at DESC LIMIT 20`, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	var refs []Persuasion
	for rows.Next() {
		var r Persuasion
		if err := rows.Scan(&r.PersuasionID, &r.EntryID, &r.PeerID, &r.Digest); err != nil {
			rows.Close()
			return nil, err
		}
		refs = append(refs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	pending := []Persuasion{}
	for _, r := range refs {
		e, err := p.store.GetEntry(ctx, r.EntryID)
		if err != nil || e.Visibility != memory.VisibilityPrivate || e.Status != memory.EntryStatusActive {
			continue
		}
		v := preview(r.PersuasionID, r.PeerID, e)
		if v.Digest == r.Digest {
			peerName := p.resolvePeerDisplayName(ctx, r.PeerID)
			v.PeerName = peerName
			v.Reason = fmt.Sprintf("请核对接收设备 @%s 和脱敏预览后再确认发送。", peerName)
			pending = append(pending, v)
		}
	}
	return pending, nil
}

func (p *Persuader) resolvePeerDisplayName(ctx context.Context, peerID string) string {
	peerID = strings.TrimSpace(peerID)
	if peerID == "" || p.db == nil {
		return peerID
	}
	var name string
	if err := p.db.QueryRowContext(ctx, `SELECT display_name FROM node_profile WHERE node_id=?`, peerID).Scan(&name); err == nil && strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	if err := p.db.QueryRowContext(ctx, `SELECT name FROM employee_cache WHERE id=?`, peerID).Scan(&name); err == nil && strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	return peerID
}

// Confirm consumes an exact, unexpired preview once across all local processes.
func (p *Persuader) Confirm(ctx context.Context, id, digest string) error {
	if p.sender == nil {
		return ErrPeerUnavailable
	}
	var peer, entry string
	err := p.db.QueryRowContext(ctx, `DELETE FROM peer_consents WHERE id=? AND digest=? AND expires_at>? RETURNING peer_id,entry_id`, id, digest, time.Now().Unix()).Scan(&peer, &entry)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPersuasionNotFound
	}
	if err != nil {
		return err
	}
	e, err := p.store.GetEntry(ctx, entry)
	if err != nil {
		return err
	}
	prop := preview(id, peer, e)
	if peer == "" || e.Status != memory.EntryStatusActive || e.Visibility != memory.VisibilityPrivate || prop.Digest != digest {
		return ErrPersuasionNotApplicable
	}
	if err := CheckConfirmedPeerNote(peer, prop.ProposedSummary); err != nil {
		return err
	}
	if err := p.sender(ctx, peer, prop.ProposedSummary); err != nil {
		// Only a definite zero-recipient result is safe to retry after fresh confirmation.
		if errors.Is(err, ErrPeerUnavailable) {
			_, _ = p.db.ExecContext(ctx, `INSERT OR IGNORE INTO peer_consents(id,entry_id,peer_id,digest,expires_at) VALUES(?,?,?,?,?)`, id, entry, peer, digest, time.Now().Unix()+300)
		}
		return err
	}
	return nil
}

var ErrPeerUnavailable = errors.New("no connected recipient")

// CheckConfirmedPeerNote is for explicit operator actions on the local console.
func CheckConfirmedPeerNote(peer, summary string) error {
	const action = "egress.peer_note"
	dec := eval.Evaluate(eval.SessionContext{Domain: eval.DomainActing, Grants: map[string]bool{action: true}}, eval.ProposedOperation{ActionClass: action, Target: peer, Payload: summary})
	if !dec.Allowed || security.ClassifySensitivity(summary) == security.SensitivityS0 {
		return security.ErrS0Blocked
	}
	return memory.AssertNoPrivate([]memory.OutboundRow{{Kind: "peer_note", Visibility: memory.VisibilityPersonalCircle, Content: summary}})
}

// CheckConfirmedPeerGroup is the explicit operator authorization for one
// direct group fan-out. Group content is shared by definition; private and S0
// material are refused before an envelope is built.
func CheckConfirmedPeerGroup(peer, content string) error {
	const action = "egress.peer_group"
	dec := eval.Evaluate(eval.SessionContext{Domain: eval.DomainActing, Grants: map[string]bool{action: true}}, eval.ProposedOperation{ActionClass: action, Target: peer, Payload: content})
	if !dec.Allowed || security.ClassifySensitivity(content) == security.SensitivityS0 {
		return security.ErrS0Blocked
	}
	return memory.AssertNoPrivate([]memory.OutboundRow{{Kind: "peer_group", Visibility: memory.VisibilityShared, Content: content}})
}
func (p *Persuader) Reject(ctx context.Context, id string) error {
	_, err := p.db.ExecContext(ctx, `DELETE FROM peer_consents WHERE id=?`, id)
	return err
}
