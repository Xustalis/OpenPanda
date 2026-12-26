// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/google/uuid"
)

const (
	// maxDiscoveryFailures caps consecutive planner failures for the same
	// candidate before dead-lettering it so poison entries cannot retry forever.
	maxDiscoveryFailures = 3
)

// DiscoveryRunner is daemon-only. It consumes existing records, never free-form
// chat or arbitrary files. Only configured slots may turn them into proposals.
type DiscoveryRunner struct {
	DB         *sql.DB
	Unresolved *memory.UnresolvedStore
	LongTerm   *memory.LongTermStore
	Embedder   memory.Embedder
	Router     func() *ModelRouter
	Executor   *Executor
	Gate       *TempoGate
	Primary    func() bool
}

// Re-read the source after inference, so a dismissal or edit cancels dispatch.
const discoverySQL = `WITH sources(kind,id,body,stamp,priority) AS (
 SELECT 'commitment_due',commitment_id,summary,updated_at,0 FROM commitment_ledger
  WHERE status='confirmed' AND due_at>?1 AND due_at<=?2
 UNION ALL SELECT 'commitment_due',commitment_id,summary,MAX(updated_at,last_followup_at),0 FROM commitment_ledger
  WHERE status='waiting_other' AND waiting_since>0 AND waiting_since<=?1 - 259200
    AND (last_followup_at=0 OR last_followup_at<=?1 - 86400)
 UNION ALL SELECT 'commitment_due',commitment_id,summary,MAX(updated_at,last_followup_at),0 FROM commitment_ledger
  WHERE status='overdue'
    AND (last_followup_at=0 OR last_followup_at<=?1 - 86400)
 UNION ALL SELECT 'collision',proposal_id,insight_md,created_at,1 FROM collider_proposals
  WHERE status IN ('pending','pushed') AND created_at>=?3
 UNION ALL SELECT CASE WHEN kind='campaign_pave' THEN 'stagnant_campaign' ELSE 'signal' END,
  card_id,title||char(10)||summary,created_at,2 FROM proactive_cards
  WHERE kind IN ('campaign_pave','emergent_discovery','strategic_horizon') AND status='pending' AND expires_at>?1
    AND (snoozed_until=0 OR snoozed_until<=?1)
 UNION ALL SELECT 'user_wish',intent_id,
  title||char(10)||COALESCE(north_star_md,'')||char(10)||COALESCE(done_criteria,'')||char(10)||COALESCE(current_phase,''),
  updated_at,1 FROM intents
  WHERE kind IN ('concern','campaign') AND owner IN ('user','joint')
   AND status IN ('active','advancing','dormant','review_due')
   AND (status='review_due' OR next_review_at=0 OR next_review_at<=?2 OR updated_at>=?1 - 86400)
 UNION ALL SELECT 'todo_due','todo:'||id,
  title||char(10)||COALESCE(description,''),updated_at,1 FROM todos
  WHERE status IN ('pending','paused') AND due_at>0
   AND due_at>=?1 - 86400 AND due_at<=?1 + 172800
 UNION ALL SELECT 'recurring_failure','fail:'||COALESCE(NULLIF(project,''),'default'),
  'Recurring task failures ('||COUNT(*)||') in project '||COALESCE(NULLIF(project,''),'default')||': '||GROUP_CONCAT(title, '; '),
  MAX(updated_at),1 FROM tasks
  WHERE state='failed' AND updated_at>=?3
  GROUP BY COALESCE(NULLIF(project,''),'default')
  HAVING COUNT(*)>=2
) SELECT kind,id,body,stamp FROM sources WHERE body!='' AND NOT EXISTS(
 SELECT 1 FROM memory_entries WHERE visibility='private' AND status='active' AND length(content)>=6 AND instr(body,content)>0)`

type discovery struct {
	kind     TriggerKind
	id, body string
	stamp    int64
}

func isTransientDiscoveryErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrTempoOff) || errors.Is(err, ErrSlotUnavailable) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var status interface{ HTTPStatusCode() int }
	if errors.As(err, &status) && status.HTTPStatusCode() == 429 {
		return true
	}
	return false
}

func (r DiscoveryRunner) RunOnce(ctx context.Context) (bool, error) {
	if r.DB == nil || r.Router == nil || r.Executor == nil {
		return false, nil
	}
	if r.Primary != nil && !r.Primary() {
		return false, nil
	}
	router := r.Router()
	if router == nil || !router.cfg.IsEnabled() || (len(router.cfg.Slots) == 0 && len(router.cfg.ModelPools) == 0) {
		return false, nil
	}
	now := router.now()
	loop := NewLoopStore(r.DB)
	loop.now = router.now
	// Lightweight liveness marker so diagnostics can distinguish "the loop is
	// not running" from "the loop ran and nothing was eligible". Stored in the
	// existing partner_jobs table; holder carries the tick's Unix time.
	_, _ = r.DB.ExecContext(ctx,
		`INSERT INTO partner_jobs(job_key,holder,expires_at) VALUES(?,?,?) ON CONFLICT(job_key) DO UPDATE SET holder=excluded.holder, expires_at=excluded.expires_at`,
		"discovery:tick", strconv.FormatInt(now.Unix(), 10), now.Add(10*time.Minute).Unix())
	if paused, err := loop.IsGlobalPaused(ctx); err != nil || paused {
		return false, err
	}

	// Push eligible trigger kinds down into SQL so unconfigured, tempo-blocked,
	// or user-suppressed kinds never occupy the LIMIT window and starve valid
	// candidates. planEligibility is the same helper Explain() uses, so the
	// diagnostic can never disagree with what the loop actually admits.
	statuses := planEligibility(ctx, r.DB, router.cfg, r.Gate, now)
	var eligibleKinds []TriggerKind
	for _, st := range statuses {
		if !st.TempoOK || !st.Scheduled || !st.PolicyOK {
			continue
		}
		if _, _, ok := router.For(st.Purpose); !ok {
			continue
		}
		eligibleKinds = append(eligibleKinds, st.Kind)
	}
	if len(eligibleKinds) == 0 {
		return false, nil
	}
	sort.Slice(eligibleKinds, func(i, j int) bool { return eligibleKinds[i] < eligibleKinds[j] })

	args := []any{now.Unix(), now.Add(24 * time.Hour).Unix(), now.Add(-DefaultSpeculativeTTL).Unix()}
	placeholders := make([]string, len(eligibleKinds))
	for i, k := range eligibleKinds {
		placeholders[i] = fmt.Sprintf("?%d", len(args)+1)
		args = append(args, string(k))
	}
	rows, err := r.DB.QueryContext(ctx,
		discoverySQL+` AND kind IN (`+strings.Join(placeholders, ",")+`) AND NOT EXISTS (SELECT 1 FROM partner_jobs WHERE job_key='plan:'||kind||':'||id||':'||stamp AND expires_at>?1) ORDER BY priority,stamp,id LIMIT 128`,
		args...)
	if err != nil {
		return false, err
	}
	var candidates []discovery
	for rows.Next() {
		var d discovery
		if err := rows.Scan(&d.kind, &d.id, &d.body, &d.stamp); err != nil {
			rows.Close()
			return false, err
		}
		candidates = append(candidates, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(candidates) > 1 {
		weights := make(map[string]float64, len(candidates))
		for _, d := range candidates {
			pk := "kind:" + discoveryPolicyKind(d.kind)
			if _, ok := weights[pk]; !ok {
				weights[pk] = loop.PolicyWeight(ctx, pk)
			}
		}
		sort.SliceStable(candidates, func(i, j int) bool {
			return weights["kind:"+discoveryPolicyKind(candidates[i].kind)] >
				weights["kind:"+discoveryPolicyKind(candidates[j].kind)]
		})
	}
	var firstErr error
	for _, d := range candidates {
		purpose := triggerPurposes[d.kind]
		key := fmt.Sprintf("plan:%s:%s:%d", d.kind, d.id, d.stamp)
		if security.ClassifySensitivity(d.body) == security.SensitivityS0 {
			// Secrets never enter a proposal or a model request. S1 (PII such
			// as email/phone) stays eligible and is redacted before egress and
			// before the proposal is stored (redactProposalFields).
			_, _ = r.DB.ExecContext(ctx,
				`INSERT INTO partner_jobs(job_key,holder,expires_at) VALUES(?,?,?) ON CONFLICT(job_key) DO UPDATE SET holder=excluded.holder,expires_at=excluded.expires_at WHERE expires_at<=?`,
				key, "skip:sensitivity_s0", now.Add(2*DefaultSpeculativeTTL).Unix(), now.Unix())
			continue
		}
		holder := uuid.NewString()
		res, err := r.DB.ExecContext(ctx, `INSERT INTO partner_jobs(job_key,holder,expires_at) VALUES(?,?,?) ON CONFLICT(job_key) DO UPDATE SET holder=excluded.holder,expires_at=excluded.expires_at WHERE expires_at<=?`, key, holder, now.Add(15*time.Minute).Unix(), now.Unix())
		if err != nil {
			return false, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return false, err
		} else if n == 0 {
			continue
		}
		// External signals, task titles from recurring failures, collider
		// insights, and stagnant campaign cards may all contain external or
		// agent-generated text; only explicit owner intents and confirmed owner
		// commitments are first-party triggers.
		trigger := Trigger{
			Kind:       d.kind,
			Text:       strings.TrimSpace(d.body),
			Tainted:    d.kind == TriggerSignal || d.kind == TriggerRecurringFailure || d.kind == TriggerCollision || d.kind == TriggerStagnantCampaign,
			ProjectKey: r.inferProjectKey(ctx, d),
			Evidence:   []string{key},
		}
		if d.kind == TriggerUserWish {
			trigger.IntentID = d.id
		}
		if d.kind == TriggerSignal || d.kind == TriggerStagnantCampaign {
			trigger.Evidence = append(trigger.Evidence, "card:"+d.id)
		}
		lt := r.LongTerm
		if lt == nil {
			lt = memory.NewLongTermStore(r.DB)
			if r.Embedder != nil {
				lt.WithEmbedder(r.Embedder)
			}
		}
		planner := NewPlanner(r.DB, lt, r.Unresolved, router, router.now).WithTempoGate(r.Gate)
		workCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		// Attach the trigger source so provider/global pauses and per-source
		// tiers apply to the planning call, not only to the polling loop.
		workCtx = security.WithEgressSourceIfAbsent(workCtx, security.EgressSource{Kind: string(d.kind), ID: d.id})
		prop, ok, err := planner.Propose(workCtx, trigger)
		if err != nil {
			cancel()
			if !isTransientDiscoveryErr(err) {
				r.recordFailure(ctx, key, holder, now)
			}
			// Continue trying later candidates so one poison entry cannot block
			// the rest of the queue; return the first error only if none run.
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !ok {
			cancel()
			continue
		}
		live := r.Router()
		if live == nil || !reflect.DeepEqual(live.cfg, router.cfg) || !r.Gate.Allow(purpose) || (r.Primary != nil && !r.Primary()) {
			cancel()
			return false, nil
		}
		if paused, err := loop.IsGlobalPaused(ctx); err != nil || paused {
			cancel()
			return false, err
		}
		var check discovery
		checkArgs := []any{router.now().Unix(), now.Add(24 * time.Hour).Unix(), now.Add(-DefaultSpeculativeTTL).Unix(), string(d.kind), d.id}
		err = r.DB.QueryRowContext(ctx, discoverySQL+` AND kind=?4 AND id=?5`, checkArgs...).Scan(&check.kind, &check.id, &check.body, &check.stamp)
		if errors.Is(err, sql.ErrNoRows) || err == nil && check != d {
			cancel()
			continue
		}
		if err != nil {
			cancel()
			return false, err
		}
		// External observations may only produce drafts if the submitter cannot
		// confine them. Any outstanding decision also needs a person first.
		if len(prop.NeedsUserDecision) > 0 || len(prop.RequiredActions) == 0 || (prop.Tainted && !r.Executor.isolationEnforced()) {
			prop.Level = config.AutonomyLevelDraft
		}
		// A review-only draft carries proposed operations as questions for the
		// owner. It neither requests nor delegates any executable action.
		if prop.Level == config.AutonomyLevelDraft && prop.Tainted {
			for _, action := range prop.RequiredActions {
				prop.NeedsUserDecision = append(prop.NeedsUserDecision, "action:"+action)
			}
			prop.RequiredActions = nil
		}
		prop.ProposalID = fmt.Sprintf("wp-%x", sha256.Sum256([]byte(key)))[:31]
		// Reserve dispatch durably before calling the queue. An ambiguous failure
		// must not lead to another submission on the next daemon restart.
		res, err = r.DB.ExecContext(ctx, `UPDATE partner_jobs SET holder=?,expires_at=? WHERE job_key=? AND holder=?`, prop.ProposalID, now.Add(2*DefaultSpeculativeTTL).Unix(), key, holder)
		if err != nil {
			cancel()
			return false, err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			cancel()
			return false, err
		}
		_, err = r.Executor.Run(workCtx, prop)
		cancel()
		if err != nil {
			if prop.Level == config.AutonomyLevelDraft {
				deadLettered := false
				if !isTransientDiscoveryErr(err) {
					deadLettered = r.recordFailure(ctx, key, prop.ProposalID, now)
				}
				if !deadLettered {
					_, _ = r.DB.ExecContext(ctx, `DELETE FROM partner_jobs WHERE job_key=? AND holder=?`, key, prop.ProposalID)
				}
			}
			return false, err
		}
		// Supersede the consumed proactive_card so the inbox does not show two
		// pending cards for the same item.
		if d.kind == TriggerSignal || d.kind == TriggerStagnantCampaign {
			_, _ = r.DB.ExecContext(ctx,
				`UPDATE proactive_cards SET status='superseded', updated_at=? WHERE card_id=? AND status='pending'`,
				router.now().Unix(), d.id)
		}
		// A user intent that just produced a plan is reviewed for another month
		// instead of replanning on every sweep once the job lease expires.
		if d.kind == TriggerUserWish {
			_, _ = r.DB.ExecContext(ctx,
				`UPDATE intents SET next_review_at=? WHERE intent_id=?`,
				router.now().AddDate(0, 1, 0).Unix(), d.id)
		}
		_, _ = r.DB.ExecContext(ctx, `DELETE FROM partner_jobs WHERE job_key=?`, "plan_fail:"+key)
		return true, nil
	}
	return false, firstErr
}

// recordFailure increments the failure counter for a candidate and dead-letters
// it once maxDiscoveryFailures is reached so poison entries do not retry forever.
// Returns true when the row was transitioned to dead_letter (caller must keep it).
func (r DiscoveryRunner) recordFailure(ctx context.Context, key, holder string, now time.Time) bool {
	failKey := "plan_fail:" + key
	var raw string
	_ = r.DB.QueryRowContext(ctx, `SELECT holder FROM partner_jobs WHERE job_key=?`, failKey).Scan(&raw)
	count, _ := strconv.Atoi(strings.TrimPrefix(raw, "fail:"))
	count++
	_, _ = r.DB.ExecContext(ctx,
		`INSERT INTO partner_jobs(job_key,holder,expires_at) VALUES(?,?,?) ON CONFLICT(job_key) DO UPDATE SET holder=excluded.holder,expires_at=excluded.expires_at`,
		failKey, fmt.Sprintf("fail:%d", count), now.Add(2*DefaultSpeculativeTTL).Unix())
	if count >= maxDiscoveryFailures {
		_, _ = r.DB.ExecContext(ctx,
			`UPDATE partner_jobs SET holder='dead_letter', expires_at=? WHERE job_key=? AND holder=?`,
			now.Add(2*DefaultSpeculativeTTL).Unix(), key, holder)
		return true
	}
	return false
}

// inferProjectKey resolves a project key from the source card metadata or by
// matching active project:<key> memory subjects against the trigger text.
func (r DiscoveryRunner) inferProjectKey(ctx context.Context, d discovery) string {
	if r.DB == nil {
		return ""
	}
	if d.kind == TriggerRecurringFailure {
		if key := strings.TrimSpace(strings.TrimPrefix(d.id, "fail:")); key != "" && key != "default" {
			return key
		}
	}
	if d.kind == TriggerTodoDue {
		if idStr := strings.TrimPrefix(d.id, "todo:"); idStr != "" {
			if id, perr := strconv.ParseInt(idStr, 10, 64); perr == nil {
				var project string
				if err := r.DB.QueryRowContext(ctx, `SELECT COALESCE(project,'') FROM todos WHERE id=?`, id).Scan(&project); err == nil {
					return strings.TrimSpace(project)
				}
			}
		}
	}
	if d.kind == TriggerSignal || d.kind == TriggerStagnantCampaign {
		var whyJSON string
		if err := r.DB.QueryRowContext(ctx, `SELECT why_json FROM proactive_cards WHERE card_id=?`, d.id).Scan(&whyJSON); err == nil && strings.TrimSpace(whyJSON) != "" {
			var why map[string]any
			if json.Unmarshal([]byte(whyJSON), &why) == nil {
				for _, field := range []string{"project_key", "project"} {
					if v, ok := why[field].(string); ok && strings.TrimSpace(v) != "" {
						return strings.TrimSpace(v)
					}
				}
			}
		}
	}
	hay := strings.ToLower(d.body)
	rows, err := r.DB.QueryContext(ctx, `SELECT DISTINCT subject FROM memory_entries WHERE subject LIKE 'project:%' AND status='active' AND visibility!='private' LIMIT 64`)
	if err != nil {
		return ""
	}
	defer rows.Close()
	best := ""
	for rows.Next() {
		var subj string
		if rows.Scan(&subj) != nil {
			continue
		}
		key := strings.TrimSpace(strings.TrimPrefix(subj, "project:"))
		if len(key) < 2 {
			continue
		}
		if containsProjectToken(hay, strings.ToLower(key)) && len(key) > len(best) {
			best = key
		}
	}
	return best
}

// containsProjectToken matches key on ASCII/Unicode word boundaries so short
// project keys like "go", "ai", or "ui" do not match unrelated words ("going").
func containsProjectToken(hay, key string) bool {
	if key == "" {
		return false
	}
	isWord := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
	}
	start := 0
	for {
		idx := strings.Index(hay[start:], key)
		if idx < 0 {
			return false
		}
		abs := start + idx
		leftOK := true
		if abs > 0 {
			r := []rune(hay[:abs])
			leftOK = !isWord(r[len(r)-1])
		}
		rightOK := true
		end := abs + len(key)
		if end < len(hay) {
			r := []rune(hay[end:])
			rightOK = !isWord(r[0])
		}
		if leftOK && rightOK {
			return true
		}
		start = abs + len(key)
	}
}

// discoveryPolicyKind maps a discovery trigger kind to the proactive_policy
// feedback key written when the user resolves cards of that class.
func discoveryPolicyKind(k TriggerKind) string {
	switch k {
	case TriggerStagnantCampaign:
		return "campaign_pave"
	case TriggerCollision:
		return "collider"
	case TriggerSignal:
		return "emergent_discovery"
	default:
		return "speculative_draft"
	}
}
