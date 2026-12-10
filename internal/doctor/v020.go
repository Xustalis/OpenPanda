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

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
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
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_sync_outbox WHERE flushed_at = 0`).Scan(&outboxCount)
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
