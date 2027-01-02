package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Status describes a registered or recorded migration.
type Status struct {
	Name            string
	Applied         bool      // the database has a record
	Batch           int       // batch it was applied in; 0 also marks baselined rows, -1 repeatable ones
	AppliedAt       time.Time // zero when not applied
	Registered      bool      // the current collection contains the migration
	Repeatable      bool
	Drifted         bool // declaration checksum differs from the record
	ChecksumMissing bool // the applied record contains no checksum
}

// Status returns registered and recorded migrations in name order.
func (m *Migrator) Status(ctx context.Context) ([]Status, error) {
	recs, err := m.loadState(ctx, m.db)
	if err != nil {
		return nil, err
	}
	byVersion := make(map[string]record, len(recs))
	for _, r := range recs {
		byVersion[r.version] = r
	}

	var out []Status
	seen := make(map[string]bool)
	registered := m.cfg.collection.sorted()
	registered = append(registered, m.cfg.collection.repeatables()...)
	for _, mig := range registered {
		st := Status{Name: mig.name, Registered: true, Repeatable: mig.repeatable}
		if r, ok := byVersion[mig.name]; ok {
			st.Applied = true
			st.Batch = r.batch
			st.ChecksumMissing = strings.TrimSpace(r.checksum) == ""
			st.AppliedAt, _ = time.Parse(appliedAtFormat, r.appliedAt)
			if sum := strings.TrimSpace(r.checksum); sum != "" {
				if cur, err := mig.checksum(m.d); err == nil && cur != sum {
					st.Drifted = true
				}
			}
		}
		seen[mig.name] = true
		out = append(out, st)
	}
	for _, r := range recs {
		if seen[r.version] {
			continue
		}
		st := Status{ChecksumMissing: strings.TrimSpace(r.checksum) == "", Name: r.version, Applied: true, Batch: r.batch, Repeatable: r.batch == repeatableBatch}
		st.AppliedAt, _ = time.Parse(appliedAtFormat, r.appliedAt)
		out = append(out, st)
	}
	slices.SortFunc(out, func(a, b Status) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Planned is one migration in a dry-run plan.
type Planned struct {
	Name string
	// Statements contains SQL in execution order; Run appears as a placeholder.
	Statements []string
	// Warnings contains safety findings.
	Warnings []string
}

// Plan renders pending SQL without executing it. Versioned migrations precede
// changed repeatables.
func (m *Migrator) Plan(ctx context.Context) ([]Planned, error) {
	recs, err := m.loadState(ctx, m.db)
	if err != nil {
		return nil, err
	}
	applied := make(map[string]bool, len(recs))
	recorded := make(map[string]string)
	for _, r := range recs {
		applied[r.version] = true
		if r.batch == repeatableBatch {
			recorded[r.version] = strings.TrimSpace(r.checksum)
		}
	}
	var out []Planned
	for _, mig := range m.cfg.collection.sorted() {
		if applied[mig.name] {
			continue
		}
		p, err := m.plannedFor(mig)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	for _, mig := range m.cfg.collection.repeatables() {
		sum, err := mig.checksum(m.d)
		if err != nil {
			return nil, err
		}
		if prev, ok := recorded[mig.name]; ok && prev == sum {
			continue
		}
		p, err := m.plannedFor(mig)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func (m *Migrator) plannedFor(mig *Migration) (Planned, error) {
	stmts, err := mig.compile(m.d, true)
	if err != nil {
		return Planned{}, err
	}
	p := Planned{Name: mig.name, Statements: renderStatements(stmts)}
	if m.cfg.safety != SafetyOff && !mig.assured {
		ops, err := mig.upOps()
		if err != nil {
			return Planned{}, err
		}
		p.Warnings = analyzeSafety(m.d.name(), ops)
	}
	return p, nil
}

// PlanRollback renders Rollback without executing it.
func (m *Migrator) PlanRollback(ctx context.Context, steps int) ([]Planned, error) {
	if steps < 1 {
		return nil, fmt.Errorf("migrate: PlanRollback requires a positive step count, got %d", steps)
	}
	return m.planRollback(ctx, rollbackSpec{steps: steps})
}

// PlanRollbackBatch renders RollbackBatch without executing it.
func (m *Migrator) PlanRollbackBatch(ctx context.Context) ([]Planned, error) {
	return m.planRollback(ctx, rollbackSpec{batch: true})
}

func (m *Migrator) planRollback(ctx context.Context, spec rollbackSpec) ([]Planned, error) {
	var targets []*Migration
	err := func() error {
		conn, err := m.db.Conn(ctx)
		if err != nil {
			return fmt.Errorf("migrate: acquire connection: %w", err)
		}
		defer func() { _ = conn.Close() }()
		targets, err = m.rollbackTargets(ctx, conn, spec)
		return err
	}()
	if err != nil {
		return nil, err
	}
	var out []Planned
	for _, mig := range targets {
		stmts, err := mig.compile(m.d, false)
		if err != nil {
			return nil, err
		}
		out = append(out, Planned{Name: mig.name, Statements: renderStatements(stmts)})
	}
	return out, nil
}

// SQL renders the entire collection offline: versioned migrations first,
// then repeatables.
func (c *Collection) SQL(dialect Dialect) ([]Planned, error) {
	if dialect == nil {
		return nil, errors.New("migrate: dialect must not be nil")
	}
	var out []Planned
	for _, mig := range append(c.sorted(), c.repeatables()...) {
		stmts, err := mig.compile(dialect, true)
		if err != nil {
			return nil, err
		}
		out = append(out, Planned{Name: mig.name, Statements: renderStatements(stmts)})
	}
	return out, nil
}

// Baseline records existing schema without executing migrations. An optional
// name limits versioned migrations; repeatables are always included.
// Rollback skips baselined rows, while Reset includes them.
func (m *Migrator) Baseline(ctx context.Context, upTo ...string) error {
	if len(upTo) > 1 {
		return fmt.Errorf("migrate: Baseline takes at most one target, got %d", len(upTo))
	}
	limit := optional(upTo, "")
	if limit != "" {
		target := m.cfg.collection.get(limit)
		if target == nil {
			return fmt.Errorf("migrate: baseline target %q is not a registered migration", limit)
		}
		if target.repeatable {
			return fmt.Errorf("migrate: baseline target %q is repeatable; the bound must be a versioned migration (repeatables are always baselined)", limit)
		}
	}
	return m.locked(ctx, func(conn *sql.Conn) error {
		recs, err := m.loadState(ctx, conn)
		if err != nil {
			return err
		}
		applied := make(map[string]bool, len(recs))
		for _, r := range recs {
			applied[r.version] = true
		}
		count := 0
		record := func(mig *Migration, batch int) error {
			if applied[mig.name] {
				return nil
			}
			bookkeep, err := m.insertRecord(mig, batch)
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, bookkeep.sql, bookkeep.args...); err != nil {
				return fmt.Errorf("migrate: baseline %q: %w", mig.name, err)
			}
			count++
			return nil
		}
		for _, mig := range m.cfg.collection.sorted() {
			if limit != "" && mig.name > limit {
				break
			}
			if err := record(mig, 0); err != nil {
				return err
			}
		}
		for _, mig := range m.cfg.collection.repeatables() {
			if err := record(mig, repeatableBatch); err != nil {
				return err
			}
		}
		m.cfg.logger.Info("migrate: baselined", "migrations", count)
		return nil
	})
}

// Fresh drops every table and reapplies all migrations. It is a destructive
// development operation and must not be used on production data.
func (m *Migrator) Fresh(ctx context.Context) error {
	err := m.locked(ctx, func(conn *sql.Conn) error {
		tables, err := m.listTables(ctx, conn)
		if err != nil {
			return err
		}
		// A qualified records table may be outside listTables' current schema.
		if !slices.Contains(tables, m.cfg.table) {
			tables = append(tables, m.cfg.table)
		}
		dropped := 0
		var droppedTables []string
		for len(tables) > 0 {
			var remaining []string
			var lastErr error
			for _, table := range tables {
				if _, err := conn.ExecContext(ctx, m.d.freshDropSQL(table)); err != nil {
					lastErr = err
					remaining = append(remaining, table)
					continue
				}
				dropped++
				droppedTables = append(droppedTables, table)
			}
			if len(remaining) == len(tables) {
				return fmt.Errorf("migrate: fresh: drop tables: %w (%s)", lastErr,
					freshProgressNote(droppedTables, remaining))
			}
			tables = remaining
		}
		// A surviving records table would make the following Up a silent no-op.
		if _, err := conn.ExecContext(ctx, m.d.ensureTableSQL(m.cfg.table)); err != nil {
			return fmt.Errorf("migrate: fresh: recreate records table: %w (%s)", err,
				freshProgressNote(droppedTables, nil))
		}
		var stale int
		row := conn.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", m.d.quoteIdent(m.cfg.table)))
		if err := row.Scan(&stale); err != nil {
			return fmt.Errorf("migrate: fresh: verify records table: %w (%s)", err,
				freshProgressNote(droppedTables, nil))
		}
		if stale > 0 {
			return fmt.Errorf("migrate: fresh: records table %q survived the drop with %d records; drop it manually, then retry (%s)",
				m.cfg.table, stale, freshProgressNote(droppedTables, []string{m.cfg.table}))
		}
		m.cfg.logger.Info("migrate: fresh dropped all tables", "tables", dropped)
		return nil
	})
	if err != nil {
		return err
	}
	if err := m.Up(ctx); err != nil {
		return fmt.Errorf("migrate: fresh: the drop phase completed but reapplying migrations failed; the database was not automatically restored to its earlier state: %w", err)
	}
	return nil
}

func (m *Migrator) listTables(ctx context.Context, db DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, m.d.listTablesSQL())
	if err != nil {
		return nil, fmt.Errorf("migrate: list tables: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, fmt.Errorf("migrate: list tables: %w", err)
		}
		tables = append(tables, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("migrate: list tables: %w", err)
	}
	return tables, nil
}

// Repair accepts reviewed checksum drift for versioned migrations.
// Repeatables are unchanged because drift schedules their next run.
func (m *Migrator) Repair(ctx context.Context) error {
	return m.locked(ctx, func(conn *sql.Conn) error {
		recs, err := m.loadState(ctx, conn)
		if err != nil {
			return err
		}
		count := 0
		for _, r := range recs {
			if r.batch == repeatableBatch {
				continue
			}
			mig := m.cfg.collection.get(r.version)
			if mig == nil {
				continue
			}
			sum, err := mig.checksum(m.d)
			if err != nil {
				return err
			}
			if sum == strings.TrimSpace(r.checksum) {
				continue
			}
			query := m.d.recordRepairSQL(m.cfg.table)
			if _, err := conn.ExecContext(ctx, query, sum, r.version); err != nil {
				return fmt.Errorf("migrate: repair %q: %w", r.version, err)
			}
			count++
		}
		m.cfg.logger.Info("migrate: repaired checksums", "migrations", count)
		return nil
	})
}

func renderStatements(stmts []statement) []string {
	out := make([]string, len(stmts))
	for i, s := range stmts {
		switch {
		case s.fn != nil && s.desc != "":
			out[i] = "-- " + s.desc + " (runs at migration time)"
		case s.fn != nil:
			out[i] = "-- Go function: not renderable, runs at migration time"
		case len(s.args) > 0:
			out[i] = fmt.Sprintf("%s\n-- args: %v", s.sql, s.args)
		default:
			out[i] = s.sql
		}
	}
	return out
}

func freshProgressNote(dropped, remaining []string) string {
	if len(dropped) == 0 {
		return fmt.Sprintf("no table was dropped; remaining tables: %q", remaining)
	}
	if len(remaining) == 0 {
		return fmt.Sprintf("tables %q were already dropped and were not restored", dropped)
	}
	return fmt.Sprintf("tables %q were already dropped and were not restored; remaining tables: %q", dropped, remaining)
}
