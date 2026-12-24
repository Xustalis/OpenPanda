// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// MigrationExec is the statement surface a migration body needs: Exec, Query,
// QueryRow — nothing else is used by any of the migrateVN functions. It
// exists so a migration can run inside an explicit BEGIN IMMEDIATE
// transaction driven on the raw *sql.DB (see runMigration), which db.Begin()
// cannot produce (it only issues a plain BEGIN).
type MigrationExec interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// Migrate applies pending schema migrations and advances PRAGMA user_version.
// It is safe to call repeatedly: already-applied versions are skipped.
//
// Migrations are defined in migrations.go. Each migration runs in its own
// BEGIN IMMEDIATE transaction and updates user_version on success, so a
// partially failed run can be retried without double-applying earlier steps —
// and two handles migrating the same file serialize on the reserved lock
// instead of colliding at commit.
//
// A database whose user_version is ahead of this binary's migration list is
// an error, not a no-op: running an old binary against a newer schema would
// silently corrupt assumptions the newer schema already made.
func Migrate(db *sql.DB) error {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("migrate: read user_version: %w", err)
	}
	latest := 0
	for _, m := range migrations {
		if m.Version <= latest {
			return fmt.Errorf("migrate: version %d out of order after %d", m.Version, latest)
		}
		latest = m.Version
	}
	if version > latest {
		return fmt.Errorf("migrate: database schema version %d is newer than this binary's highest migration (%d) — upgrade the panda binary before starting it on this data directory", version, latest)
	}

	for _, m := range migrations {
		if m.Version <= version {
			continue
		}
		if m.Version == v020MigrationVersion {
			if err := backupBeforeV020(db, version); err != nil {
				return fmt.Errorf("migrate v%d %s: %w", m.Version, m.Name, err)
			}
		}
		if err := runMigration(db, m); err != nil {
			return fmt.Errorf("migrate v%d %s: %w", m.Version, m.Name, err)
		}
	}
	return nil
}

// LatestVersion returns the highest schema version this binary can migrate
// to — the value Migrate stamps into user_version after a fully applied run.
// The self-updater compares a staged release's LatestVersion against the data
// directory's user_version before swapping binaries, so an update can never
// install a build that would refuse to open the database at startup.
func LatestVersion() int {
	latest := 0
	for _, m := range migrations {
		latest = max(latest, m.Version)
	}
	return latest
}

// migrationTx adapts a pinned *sql.Conn to the MigrationExec surface. The
// migration's BEGIN, its body statements and its COMMIT must all land on the
// same connection — on a pooled *sql.DB each Exec can pick a different conn,
// which would run body statements outside the tx (autocommit) or block on the
// write lock the BEGIN's conn already holds.
type migrationTx struct{ conn *sql.Conn }

func (t migrationTx) Exec(query string, args ...any) (sql.Result, error) {
	return t.conn.ExecContext(context.Background(), query, args...)
}

func (t migrationTx) Query(query string, args ...any) (*sql.Rows, error) {
	return t.conn.QueryContext(context.Background(), query, args...)
}

func (t migrationTx) QueryRow(query string, args ...any) *sql.Row {
	return t.conn.QueryRowContext(context.Background(), query, args...)
}

func runMigration(db *sql.DB, m Migration) error {
	ctx := context.Background()
	// Pin one connection for the whole transaction: the BEGIN, every Apply
	// statement and the COMMIT are bound to it by contract, whatever size the
	// pool is configured to.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire conn: %w", err)
	}
	defer conn.Close()

	// BEGIN IMMEDIATE acquires the reserved write lock before the first
	// statement runs, so concurrent handles migrating the same file queue up
	// instead of discovering each other at commit — where a deferred
	// transaction's lock upgrade fails instantly under WAL and cannot be
	// retried. A single heavy migration (e.g. phase0_baseline or v0.2.0
	// backfill under -race or slow flash storage) can hold the lock past the
	// default 5s busy_timeout, so retry SQLITE_BUSY for a bounded window.
	if err := beginImmediateWithRetry(ctx, conn, 30*time.Second); err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	// Re-check user_version inside the lock: between Migrate's outer read and
	// this point, another handle may have applied this migration (or a later
	// one). Running it again would fail loudly at best, corrupt at worst.
	var current int
	if err := conn.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&current); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if current >= m.Version {
		if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
			return fmt.Errorf("commit empty tx: %w", err)
		}
		committed = true
		return nil
	}

	if err := m.Apply(migrationTx{conn}); err != nil {
		return err
	}

	// user_version is an int from the compiled-in migration table — no
	// placeholder syntax exists for PRAGMA assignments, and there is no
	// request-controlled input to inject here.
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, m.Version)); err != nil {
		return fmt.Errorf("set user_version %d: %w", m.Version, err)
	}

	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	committed = true
	return nil
}

func beginImmediateWithRetry(ctx context.Context, conn *sql.Conn, maxWait time.Duration) error {
	deadline := time.Now().Add(maxWait)
	for {
		_, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`)
		if err == nil {
			return nil
		}
		if !isSQLiteBusy(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked")
}
