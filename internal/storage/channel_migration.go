// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// migrateV85 adds durable tables for the mobile IM channel gateway:
// paired owner allowlist bindings, one-time 6-digit pairing codes, external
// chat-to-session routing, and inbound message deduplication.
func migrateV85(tx MigrationExec) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS channel_bindings (
			binding_id       TEXT PRIMARY KEY,
			platform         TEXT NOT NULL,
			external_user_id TEXT NOT NULL,
			external_chat_id TEXT NOT NULL DEFAULT '',
			display_name     TEXT NOT NULL DEFAULT '',
			paired_at        INTEGER NOT NULL,
			revoked_at       INTEGER NOT NULL DEFAULT 0,
			UNIQUE(platform, external_user_id)
		)`,
		`CREATE INDEX IF NOT EXISTS channel_bindings_active
			ON channel_bindings(platform, revoked_at)`,
		`CREATE TABLE IF NOT EXISTS channel_pairing_codes (
			code          TEXT PRIMARY KEY,
			platform_hint TEXT NOT NULL DEFAULT '',
			created_at    INTEGER NOT NULL,
			expires_at    INTEGER NOT NULL,
			consumed_at   INTEGER NOT NULL DEFAULT 0,
			consumed_by   TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS channel_sessions (
			platform         TEXT NOT NULL,
			external_chat_id TEXT NOT NULL,
			session_id       TEXT NOT NULL,
			updated_at       INTEGER NOT NULL,
			PRIMARY KEY (platform, external_chat_id)
		)`,
		`CREATE TABLE IF NOT EXISTS channel_delivery_dedup (
			platform        TEXT NOT NULL,
			external_msg_id TEXT NOT NULL,
			received_at     INTEGER NOT NULL,
			PRIMARY KEY (platform, external_msg_id)
		)`,
		`CREATE INDEX IF NOT EXISTS channel_delivery_dedup_age
			ON channel_delivery_dedup(received_at)`,
	}
	for _, q := range stmts {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return nil
}
