// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// migrateV102 adds per-device console sessions so a non-loopback client must
// present a paired device token and the brain can revoke one terminal without
// rotating the shared panel token (docs/design/v0.2.0/security-brain-and-clients.md,
// LAN console auth).
//
// Only the token hash is stored: a database copy cannot be replayed against
// the console. revoked_at = 0 means "not revoked"; expires_at = 0 means "no
// expiry", which is what a paired device gets until the user revokes it.
func migrateV102(tx MigrationExec) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS device_sessions (
			session_id TEXT PRIMARY KEY,
			token_hash TEXT NOT NULL,
			label TEXT NOT NULL DEFAULT '',
			peer_addr TEXT NOT NULL DEFAULT '',
			user_agent TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			last_seen_at INTEGER NOT NULL DEFAULT 0,
			expires_at INTEGER NOT NULL DEFAULT 0,
			revoked_at INTEGER NOT NULL DEFAULT 0,
			revoked_reason TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_device_sessions_token ON device_sessions(token_hash)`,
		`CREATE INDEX IF NOT EXISTS idx_device_sessions_live ON device_sessions(revoked_at, expires_at)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
