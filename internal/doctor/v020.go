// SPDX-License-Identifier: AGPL-3.0-or-later

package doctor

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/browser"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/work"
)

// checkV020Assistant inspects v0.2.0 runtime surfaces using the same sources of
// truth as execution: ego-browser discovery, proactive budget/429 silence state,
// single-brain lease status, immutable memory event hash-chain integrity,
// mounted external Obsidian vaults, and configured RSS worldview feeds.
func checkV020Assistant(cfg *config.Config) []Check {
	var out []Check

	if bin, err := work.DiscoverEgoBinary(); err == nil {
		out = append(out, pass("doctor.ego.ok", "path", bin))
	} else if chrome := browser.FindChrome(); chrome != "" {
		out = append(out, pass("doctor.ego.fallback", "cdp", chrome))
	} else {
		out = append(out, pass("doctor.ego.fallback"))
	}

	if cfg != nil {
		// External Obsidian vault mounts check.
		if len(cfg.Assistant.VaultMounts) > 0 {
			badPath := ""
			var badErr error
			for _, vm := range cfg.Assistant.VaultMounts {
				p := strings.TrimSpace(vm.Path)
				if p == "" {
					continue
				}
				info, err := os.Stat(p)
				if err != nil {
					badPath, badErr = p, err
					break
				}
				if !info.IsDir() {
					badPath, badErr = p, fmt.Errorf("not a directory")
					break
				}
			}
			if badErr != nil {
				out = append(out, fail("doctor.vaults.fail", "path", badPath, "err", badErr.Error()))
			} else {
				out = append(out, pass("doctor.vaults.ok", "count", strconv.Itoa(len(cfg.Assistant.VaultMounts))))
			}
		}

		// Macro worldview RSS/Atom feeds check.
		if len(cfg.Assistant.RSSFeeds) > 0 {
			out = append(out, pass("doctor.rss.ok", "count", strconv.Itoa(len(cfg.Assistant.RSSFeeds))))
		}
	}

	if cfg == nil || cfg.Storage.DBPath == "" {
		return out
	}
	db, err := sql.Open("sqlite",
		fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(2000)", escapeURIPath(cfg.Storage.DBPath)))
	if err != nil {
		return out
	}
	defer db.Close()

	out = append(out, autonomyChecks(cfg, db)...)
	out = append(out, commitmentChecks(cfg, db)...)

	// Proactive budget / 429 silence check.
	nowUnix := time.Now().Unix()
	var pausedUntil int64
	var pauseReason string
	if err := db.QueryRow(`SELECT paused_until, pause_reason FROM budget_buckets WHERE paused_until > ? ORDER BY paused_until DESC LIMIT 1`, nowUnix).Scan(&pausedUntil, &pauseReason); err == nil {
		out = append(out, fail("doctor.budget.paused", "reason", pauseReason))
	} else {
		var orgUsed, workUsed int64
		_ = db.QueryRow(`SELECT used_today_tokens FROM budget_buckets WHERE bucket='organize'`).Scan(&orgUsed)
		_ = db.QueryRow(`SELECT used_today_tokens FROM budget_buckets WHERE bucket='work'`).Scan(&workUsed)
		out = append(out, pass("doctor.budget.ok", "org", fmt.Sprintf("%d tok", orgUsed), "work", fmt.Sprintf("%d tok", workUsed)))
	}

	// Single-brain lease check.
	var owner, mode string
	var epoch int64
	if err := db.QueryRow(`SELECT owner_node, epoch, failover_mode FROM brain_lease WHERE lease_id = 'primary'`).Scan(&owner, &epoch, &mode); err == nil {
		out = append(out, pass("doctor.brain.ok", "owner", owner, "epoch", strconv.FormatInt(epoch, 10), "mode", mode))
	} else {
		out = append(out, pass("doctor.brain.uninit"))
	}

	// Immutable memory_events hash-chain integrity check.
	var tbl string
	if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='memory_events'`).Scan(&tbl); err == nil && tbl == "memory_events" {
		vctx, vcancel := context.WithTimeout(context.Background(), 5*time.Second)
		count, verr := memory.NewLongTermStore(db).VerifyChain(vctx)
		vcancel()
		if verr != nil {
			out = append(out, fail("doctor.memchain.fail", "err", verr.Error()))
		} else {
			out = append(out, pass("doctor.memchain.ok", "count", strconv.Itoa(count)))
		}
	}

	// Cross-subnet memory & Vault replication health check.
	var orphanCount, outboxCount, cursorCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM brain_orphan_segments`).Scan(&orphanCount)
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_sync_outbox WHERE flushed_at = 0 AND idempotency_key NOT LIKE 'relay:%'`).Scan(&outboxCount)
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_sync_cursors`).Scan(&cursorCount)
	if orphanCount > 0 {
		out = append(out, fail("doctor.memsync.orphans", "count", strconv.Itoa(orphanCount)))
	} else if outboxCount > 0 {
		out = append(out, pass("doctor.memsync.outbox", "count", strconv.Itoa(outboxCount)))
	} else if cursorCount > 0 || (cfg != nil && len(cfg.Assistant.EffectiveBrainPeers()) > 0) {
		peers := cursorCount
		if cfg != nil && len(cfg.Assistant.EffectiveBrainPeers()) > peers {
			peers = len(cfg.Assistant.EffectiveBrainPeers())
		}
		out = append(out, pass("doctor.memsync.ok", "peers", strconv.Itoa(peers)))
	}
	return out
}

// autonomyChecks diagnoses the autonomous work schedule where it is enforced.
// A disabled schedule is a note; a slot that cannot run at its configured
// level, or names a model the registry does not have, is a problem — the
// runtime downgrades or skips exactly those, and says so here.
func autonomyChecks(cfg *config.Config, db *sql.DB) []Check {
	auto := cfg.Assistant.Autonomy
	auto.Normalize()
	var out []Check
	if !auto.IsEnabled() {
		out = append(out, pass("doctor.autonomy.disabled"))
	} else if err := auto.Validate(); err != nil {
		return []Check{fail("doctor.autonomy.invalid", "err", err.Error())}
	}
	if auto.LegacyEnabled {
		out = append(out, pass("doctor.autonomy.legacy_enabled"))
	}
	knownModels := make(map[string]bool, len(cfg.Models)*2)
	for _, m := range cfg.Models {
		if n := strings.TrimSpace(m.Name); n != "" {
			knownModels[strings.ToLower(n)] = true
		}
		if id := strings.TrimSpace(m.Model); id != "" {
			knownModels[strings.ToLower(id)] = true
		}
		if a := strings.TrimSpace(m.Alias()); a != "" {
			knownModels[strings.ToLower(a)] = true
		}
	}
	for poolName, pool := range auto.ModelPools {
		for _, mem := range pool.Members {
			ref := strings.TrimSpace(mem.Model)
			if ref != "" && !knownModels[strings.ToLower(ref)] {
				out = append(out, fail("doctor.autonomy.unknown_model", "purpose", "pool:"+poolName, "model", ref))
			}
		}
	}
	ctx := context.Background()
	grants := defense.NewGrantStore(db)
	for _, slot := range auto.Slots {
		if slot.Pool != nil {
			for _, mem := range slot.Pool.Members {
				ref := strings.TrimSpace(mem.Model)
				if ref != "" && !knownModels[strings.ToLower(ref)] {
					out = append(out, fail("doctor.autonomy.unknown_model", "purpose", slot.Purpose, "model", ref))
				}
			}
		}
		if !slot.ModelKnown(cfg.Models) {
			out = append(out, fail("doctor.autonomy.unknown_model", "purpose", slot.Purpose, "model", slot.Model))
		}
		if !auto.IsEnabled() || strings.ToLower(strings.TrimSpace(slot.Level)) != config.AutonomyLevelExecute {
			continue
		}
		for _, action := range slot.AllowedActions {
			ok, err := grants.HasActiveGrant(ctx, action)
			if err != nil || !ok {
				out = append(out, fail("doctor.autonomy.missing_grant", "purpose", slot.Purpose, "action", action))
				break
			}
		}
	}
	if auto.IsEnabled() && db != nil {
		expl := proactive.ExplainAutonomy(ctx, db, auto, time.Now())
		candidates := 0
		for _, st := range expl.Kinds {
			candidates += st.Candidates
		}
		if candidates == 0 {
			out = append(out, fail("doctor.autonomy.no_candidates"))
		} else {
			out = append(out, pass("doctor.autonomy.no_candidates", "candidates", strconv.Itoa(candidates)))
		}
		draftOnly := len(auto.Slots) > 0
		for _, slot := range auto.Slots {
			if strings.ToLower(strings.TrimSpace(slot.Level)) != config.AutonomyLevelDraft {
				draftOnly = false
				break
			}
		}
		if draftOnly {
			out = append(out, pass("doctor.autonomy.draft_only"))
		}
	}
	out = append(out, egressChecks(db)...)
	return out
}

// commitmentChecks reports the extracted commitment ledger the way the sweep
// and the console see it: overdue items first (their local follow-up drafts
// are already under the journal root), then proposals awaiting confirmation,
// then the open total. An overdue promise is the user's business, not a
// broken installation, so every line is a note (OK=true). When commitments are
// tracked but the schedule routes no model for the pass, one more note says the
// extractor is deterministic-only.
func commitmentChecks(cfg *config.Config, db *sql.DB) []Check {
	if db == nil {
		return nil
	}
	var table string
	if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='commitment_ledger'`).Scan(&table); err != nil || table != "commitment_ledger" {
		return nil
	}
	var open, proposed, overdue int
	if err := db.QueryRow(`SELECT COUNT(*) FROM commitment_ledger WHERE status IN ('proposed','draft','confirmed','waiting_other','overdue')`).Scan(&open); err != nil {
		return nil
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM commitment_ledger WHERE status='proposed'`).Scan(&proposed)
	_ = db.QueryRow(
		`SELECT COUNT(*) FROM commitment_ledger WHERE status='overdue' OR (due_at > 0 AND due_at < ? AND status IN ('confirmed','waiting_other'))`,
		time.Now().Unix()).Scan(&overdue)
	var out []Check
	if overdue > 0 {
		out = append(out, pass("doctor.commitments.overdue", "count", strconv.Itoa(overdue), "open", strconv.Itoa(open)))
	}
	if proposed > 0 {
		out = append(out, pass("doctor.commitments.proposed", "count", strconv.Itoa(proposed)))
	}
	if len(out) == 0 && open > 0 {
		out = append(out, pass("doctor.commitments.open", "count", strconv.Itoa(open)))
	}
	if cfg != nil && open > 0 {
		auto := cfg.Assistant.Autonomy
		auto.Normalize()
		if auto.IsEnabled() && !commitmentModelRoutable(auto) {
			out = append(out, pass("doctor.commitments.deterministic_only"))
		}
	}
	return out
}

// commitmentModelRoutable reports whether the autonomy schedule can route the
// model-assisted commitment pass at all: a slot for ephemeral_recheck, or a
// fast model pool the purpose resolves to. Budgets, active hours and pauses
// are checked live by the router and are not part of this static answer.
func commitmentModelRoutable(auto config.AutonomyConfig) bool {
	if _, ok := auto.Slot("ephemeral_recheck"); ok {
		return true
	}
	if pool, ok := auto.ModelPools["fast"]; ok && len(pool.Members) > 0 {
		return true
	}
	return false
}

// egressChecks surfaces the active egress pause list and per-source privacy
// tiers. A pause or a local_only source is a rule the user set on purpose, so
// it is not a failure — but it explains a refusal that would otherwise look
// like a broken model. The doctor and the gate read the same two tables.
func egressChecks(db *sql.DB) []Check {
	var out []Check
	if db == nil {
		return out
	}
	var paused int
	if err := db.QueryRow("SELECT COUNT(*) FROM egress_pauses WHERE paused = 1").Scan(&paused); err == nil && paused > 0 {
		out = append(out, pass("doctor.egress.paused", "count", strconv.Itoa(paused)))
	}
	var restricted int
	if err := db.QueryRow("SELECT COUNT(*) FROM source_privacy_tiers WHERE tier IN ('strict','local_only')").Scan(&restricted); err == nil && restricted > 0 {
		out = append(out, pass("doctor.egress.tiers", "count", strconv.Itoa(restricted)))
	}
	return out
}
