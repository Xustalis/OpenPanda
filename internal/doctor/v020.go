// SPDX-License-Identifier: AGPL-3.0-or-later

package doctor

import (
	"database/sql"
	"fmt"
	"strconv"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/work"
)

// checkV020Assistant inspects v0.2.0 runtime surfaces using the same sources of
// truth as execution: ego-browser discovery, proactive budget/429 silence state,
// and single-brain lease status.
func checkV020Assistant(cfg *config.Config) []Check {
	var out []Check

	if bin, err := work.DiscoverEgoBinary(); err == nil {
		out = append(out, pass("doctor.ego.ok", "path", bin))
	} else {
		out = append(out, pass("doctor.ego.fallback"))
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
	return out
}
