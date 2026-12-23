// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// migrateV104 extends commitment_ledger so commitments can be extracted from
// conversations and mail, carry direction (I owe vs. they owe), track waiting
// for the other side, and be deduplicated/dead-lettered durably.
//
// status gains proposed, waiting_other, overdue and dismissed while keeping
// draft/confirmed/cancelled/fulfilled. source_kind is the provenance class
// (chat, imap_readonly, ...). evidence_ref points to the source record. The
// dedupe_hash is unique per active commitment so repeated extraction sweeps of
// the same message do not insert duplicates.
func migrateV104(tx MigrationExec) error {
	stmts := []string{
		`ALTER TABLE commitment_ledger ADD COLUMN direction TEXT NOT NULL DEFAULT 'i_owe'`,
		`ALTER TABLE commitment_ledger ADD COLUMN source_kind TEXT NOT NULL DEFAULT 'manual'`,
		`ALTER TABLE commitment_ledger ADD COLUMN source_ref TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE commitment_ledger ADD COLUMN evidence_ref TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE commitment_ledger ADD COLUMN confidence REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE commitment_ledger ADD COLUMN dedupe_hash TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE commitment_ledger ADD COLUMN waiting_since INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE commitment_ledger ADD COLUMN last_followup_at INTEGER NOT NULL DEFAULT 0`,
		`CREATE INDEX IF NOT EXISTS idx_commitment_ledger_direction ON commitment_ledger(direction, status, due_at)`,
		`CREATE INDEX IF NOT EXISTS idx_commitment_ledger_source ON commitment_ledger(source_kind, source_ref)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_commitment_ledger_dedupe ON commitment_ledger(dedupe_hash) WHERE dedupe_hash != ''`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
