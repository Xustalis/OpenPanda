// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"database/sql"
	"sync"
	"time"
)

// empiricalAgentMultiplier computes a bounded Bayesian-smoothed reliability
// multiplier [0.75, 1.25] from recent harness_attempt_result task_events rows
// for agent. Cold-start agents (< 3 runs) return 1.0 so static capability
// routing wins until enough real evidence exists. A short TTL snapshot cache
// avoids re-scanning task_events once per candidate inside rankAgents.
func empiricalAgentMultiplier(db *sql.DB) func(name string) float64 {
	if db == nil {
		return nil
	}
	type agentCounts struct{ runs, wins int }
	var (
		mu          sync.Mutex
		cachedAt    time.Time
		nextRetryAt time.Time
		snapshot    map[string]agentCounts
	)
	const (
		cacheTTL     = 5 * time.Second
		errorBackoff = 5 * time.Second
	)
	return func(name string) float64 {
		if name == "" {
			return 1.0
		}
		now := time.Now()
		mu.Lock()
		snap := snapshot
		stale := (snap == nil || now.Sub(cachedAt) >= cacheTTL) && !now.Before(nextRetryAt)
		mu.Unlock()
		if stale {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			rows, err := db.QueryContext(ctx,
				`SELECT json_extract(data_json, '$.agent'),
				        COUNT(*),
				        COALESCE(SUM(CASE WHEN COALESCE(json_extract(data_json, '$.ok'), 0) = 1 THEN 1 ELSE 0 END), 0)
				 FROM (
				   SELECT data_json FROM task_events
				   WHERE type = 'harness_attempt_result'
				     AND ts >= ?
				     AND (
				       COALESCE(json_extract(data_json, '$.ok'), 0) = 1
				       OR (
				         COALESCE(json_extract(data_json, '$.cancelled'), 0) != 1
				         AND NOT (
				           COALESCE(json_extract(data_json, '$.exit_code'), 0) = 124
				           AND COALESCE(json_extract(data_json, '$.fuse_tripped'), 0) != 1
				           AND LOWER(COALESCE(json_extract(data_json, '$.reason'), '')) NOT LIKE '%agent tool-call budget exhausted%'
				         )
				         AND LOWER(COALESCE(json_extract(data_json, '$.reason'), '')) NOT LIKE '%error_max_turns%'
				         AND LOWER(COALESCE(json_extract(data_json, '$.reason'), '')) NOT LIKE '%turn cap%'
				         AND LOWER(COALESCE(json_extract(data_json, '$.reason'), '')) NOT LIKE '%max_turns%'
				         AND LOWER(COALESCE(json_extract(data_json, '$.reason'), '')) NOT LIKE '%context canceled%'
				         AND LOWER(COALESCE(json_extract(data_json, '$.reason'), '')) NOT LIKE '%context deadline exceeded%'
				       )
				     )
				   ORDER BY id DESC LIMIT 500
				 )
				 GROUP BY json_extract(data_json, '$.agent')`,
				now.AddDate(0, 0, -30).Unix(),
			)
			fresh := make(map[string]agentCounts)
			if err == nil {
				for rows.Next() {
					var ag sql.NullString
					var runs, wins int
					if rows.Scan(&ag, &runs, &wins) == nil && ag.Valid && ag.String != "" {
						fresh[ag.String] = agentCounts{runs: runs, wins: wins}
					}
				}
				err = rows.Err()
				_ = rows.Close()
			}
			cancel()
			if err == nil {
				mu.Lock()
				snapshot = fresh
				cachedAt = now
				nextRetryAt = time.Time{}
				snap = fresh
				mu.Unlock()
			} else {
				mu.Lock()
				nextRetryAt = now.Add(errorBackoff)
				snap = snapshot
				mu.Unlock()
			}
		}
		c := snap[name]
		if c.runs < 3 {
			return 1.0
		}
		rate := float64(c.wins+3) / float64(c.runs+6) // Beta(3,3) prior centered at 0.5
		// Map [0,1] smoothly onto [0.75, 1.25].
		return 0.75 + rate*0.50
	}
}
