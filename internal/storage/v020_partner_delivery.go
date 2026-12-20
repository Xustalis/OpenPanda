// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

func migrateV96(tx MigrationExec) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS peer_consents(id TEXT PRIMARY KEY,entry_id TEXT NOT NULL,peer_id TEXT NOT NULL,digest TEXT NOT NULL,expires_at INTEGER NOT NULL)`,
		`ALTER TABLE calendar_events ADD COLUMN revision INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE calendar_events ADD COLUMN prep_summary TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS social_seen(peer_id TEXT PRIMARY KEY, seen_at INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS partner_jobs(job_key TEXT PRIMARY KEY, holder TEXT NOT NULL, expires_at INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS partner_push(turn_key TEXT PRIMARY KEY,bundle_id TEXT NOT NULL,event_id TEXT NOT NULL,revision INTEGER NOT NULL,created_at INTEGER NOT NULL, sent_at INTEGER NOT NULL DEFAULT 0)`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return nil
}
