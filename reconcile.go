package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// RecordChanges lists reviewed changes to the records table. Each name may
// occur only once, in exactly one list.
type RecordChanges struct {
	Forget   []string // applied names no longer registered
	Baseline []string // pending versioned migrations to record in batch zero
	Accept   []string // applied versioned migrations whose checksums should be refreshed
}

// Reconcile applies only the requested bookkeeping changes in one transaction
// under the configured migration lock. It runs no migration bodies. Callers
// must verify that the schema already matches the reviewed declarations.
// ClickHouse lacks transactional record updates and returns errors.ErrUnsupported.
func (m *Migrator) Reconcile(ctx context.Context, changes RecordChanges) error {
	if m.d.transactionMode() == transactionModeNone {
		return fmt.Errorf("migrate: reconcile on %s: %w", m.d.name(), errors.ErrUnsupported)
	}
	return m.locked(ctx, func(conn *sql.Conn) error {
		// MySQL implicitly commits DDL, even for an existing records table.
		if _, err := conn.ExecContext(ctx, m.d.ensureTableSQL(m.cfg.table)); err != nil {
			return fmt.Errorf("migrate: create records table: %w", err)
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("migrate: begin reconciliation: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		records, err := m.readRecords(ctx, tx)
		if err != nil {
			return err
		}
		stmts, err := m.reconcileStatements(records, changes)
		if err != nil {
			return err
		}
		for _, stmt := range stmts {
			res, err := tx.ExecContext(ctx, stmt.sql, stmt.args...)
			if err != nil {
				return fmt.Errorf("migrate: reconcile records: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("migrate: reconcile affected records: %w", err)
			}
			if n != 1 {
				return fmt.Errorf("migrate: reconciliation changed %d records, expected one", n)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migrate: commit reconciliation: %w", err)
		}
		return nil
	})
}

func (m *Migrator) reconcileStatements(records []record, changes RecordChanges) ([]statement, error) {
	applied := make(map[string]record, len(records))
	for _, r := range records {
		applied[r.version] = r
	}
	seen := make(map[string]bool)
	for _, names := range [][]string{changes.Forget, changes.Baseline, changes.Accept} {
		for _, name := range names {
			if seen[name] {
				return nil, fmt.Errorf("migrate: repeated reconciliation target %q", name)
			}
			seen[name] = true
		}
	}
	var stmts []statement
	for _, name := range changes.Forget {
		if _, ok := applied[name]; !ok || m.cfg.collection.get(name) != nil {
			return nil, fmt.Errorf("migrate: forget %q requires an unregistered applied migration", name)
		}
		stmts = append(stmts, statement{sql: m.d.recordDeleteSQL(m.cfg.table, "version"), args: []any{name}})
	}
	for _, name := range changes.Baseline {
		mig := m.cfg.collection.get(name)
		if _, ok := applied[name]; ok || mig == nil || mig.repeatable {
			return nil, fmt.Errorf("migrate: baseline %q requires a pending versioned migration", name)
		}
		stmt, err := m.insertRecord(mig, 0)
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, stmt)
	}
	for _, name := range changes.Accept {
		mig := m.cfg.collection.get(name)
		r, ok := applied[name]
		if !ok || mig == nil || mig.repeatable || r.batch == repeatableBatch {
			return nil, fmt.Errorf("migrate: accept %q requires an applied versioned migration", name)
		}
		sum, err := mig.checksum(m.d)
		if err != nil {
			return nil, err
		}
		if sum != strings.TrimSpace(r.checksum) {
			stmts = append(stmts, statement{sql: m.d.recordRepairSQL(m.cfg.table), args: []any{sum, name}})
		}
	}
	return stmts, nil
}
