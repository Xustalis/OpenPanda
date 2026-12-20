// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// migrateV97 records which node authored a calendar row. A row replicated
// from a peer keeps that peer's origin so a later change on the authoring
// device can overwrite it, and so a full statement from that device can
// prune rows it no longer lists. An empty origin is a row this database
// authored before the column existed. Such rows stay local.
func migrateV97(tx MigrationExec) error {
	if err := addColumnIfMissingTx(tx, "calendar_events", "origin_peer_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	_, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_calendar_events_origin ON calendar_events(origin_peer_id, updated_at)`)
	return err
}
