// Package integration exercises migrate against live databases; SQLite always
// runs, the others need their DSN env vars.
package integration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/go-rio/migrate"
)

func appSchema() *migrate.Collection {
	c := migrate.NewCollection()
	c.Add("001_create_users", func(s *migrate.Schema) {
		s.Create("users", func(t *migrate.Table) {
			t.ID()
			t.String("email").Unique()
			t.String("name", 100).Comment("display name")
			t.Enum("role", "admin", "member").Default("member")
			t.Timestamps()
			t.Comment("registered accounts")
		})
	})
	c.Add("002_create_posts", func(s *migrate.Schema) {
		s.Create("posts", func(t *migrate.Table) {
			t.ID()
			t.ForeignID("user_id").Constrained().CascadeOnDelete()
			t.String("title")
			t.Index("user_id", "title")
		})
	})
	return c
}

func dropAll(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, table := range []string{"posts", "users", "schema_migrations"} {
		if _, err := db.Exec("DROP TABLE IF EXISTS " + table); err != nil {
			t.Fatalf("drop %s: %v", table, err)
		}
	}
}

func mustExec(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func count(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func runEndToEnd(t *testing.T, db *sql.DB, dialect migrate.Dialect) {
	ctx := context.Background()
	dropAll(t, db)
	c := appSchema()
	m, err := migrate.New(db, dialect, migrate.WithCollection(c))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := m.Up(ctx); err != nil {
		t.Fatalf("Up: %v", err)
	}

	mustExec(t, db, `INSERT INTO users (email, name) VALUES ('a@x.dev', 'A')`)
	mustExec(t, db, `INSERT INTO users (email, name) VALUES ('b@x.dev', 'B')`)
	if _, err := db.Exec(`INSERT INTO users (email, name) VALUES ('a@x.dev', 'dup')`); err == nil {
		t.Error("duplicate email should violate the unique index")
	}
	if _, err := db.Exec(`INSERT INTO users (email, name, role) VALUES ('c@x.dev', 'C', 'superuser')`); err == nil {
		t.Error("an enum value outside the declared set should be rejected")
	}
	if got := count(t, db, `SELECT COUNT(*) FROM users WHERE role = 'member'`); got != 2 {
		t.Errorf("default role should apply, member count = %d", got)
	}
	mustExec(t, db, `INSERT INTO posts (user_id, title) VALUES (1, 'hello')`)
	mustExec(t, db, `DELETE FROM users WHERE id = 1`)
	if got := count(t, db, `SELECT COUNT(*) FROM posts`); got != 0 {
		t.Errorf("deleting the user should cascade to posts, count = %d", got)
	}

	if err := m.Up(ctx); err != nil {
		t.Fatalf("second Up: %v", err)
	}
	sts, err := m.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(sts) != 2 || !sts[0].Applied || !sts[1].Applied || sts[0].Drifted {
		t.Fatalf("unexpected status: %+v", sts)
	}
	if plans, _ := m.Plan(ctx); len(plans) != 0 {
		t.Errorf("nothing should be pending, got %+v", plans)
	}

	if err := m.Rollback(ctx, 1); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if _, err := db.Exec(`SELECT COUNT(*) FROM posts`); err == nil {
		t.Error("posts should be gone after rolling back 002_create_posts")
	}
	if got := count(t, db, `SELECT COUNT(*) FROM users`); got != 1 {
		t.Error("users must survive rolling back the posts migration")
	}

	if err := m.Up(ctx); err != nil {
		t.Fatalf("re-Up: %v", err)
	}
	if err := m.Reset(ctx); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	for _, table := range []string{"users", "posts"} {
		if _, err := db.Exec("SELECT COUNT(*) FROM " + table); err == nil {
			t.Errorf("%s should not exist after Reset", table)
		}
	}
	if got := count(t, db, `SELECT COUNT(*) FROM schema_migrations`); got != 0 {
		t.Errorf("records should be empty after Reset, got %d", got)
	}
}

func runChecksumFlow(t *testing.T, db *sql.DB, dialect migrate.Dialect) {
	ctx := context.Background()
	dropAll(t, db)

	build := func(length int) *migrate.Collection {
		c := migrate.NewCollection()
		c.Add("001_users", func(s *migrate.Schema) {
			s.Create("users", func(t *migrate.Table) {
				t.ID()
				t.String("email", length)
			})
		})
		return c
	}

	m1, _ := migrate.New(db, dialect, migrate.WithCollection(build(255)))
	if err := m1.Up(ctx); err != nil {
		t.Fatalf("Up: %v", err)
	}

	edited := build(191)
	strict, _ := migrate.New(db, dialect, migrate.WithCollection(edited), migrate.WithStrictChecksum())
	if err := strict.Up(ctx); !errors.Is(err, migrate.ErrChecksumMismatch) {
		t.Fatalf("strict Up = %v, want ErrChecksumMismatch", err)
	}
	sts, _ := strict.Status(ctx)
	if len(sts) != 1 || !sts[0].Drifted {
		t.Fatalf("status should report drift: %+v", sts)
	}

	if err := strict.Repair(ctx); err != nil {
		t.Fatalf("Repair: %v", err)
	}
	if err := strict.Up(ctx); err != nil {
		t.Fatalf("Up after Repair: %v", err)
	}
}

func runDataMigration(t *testing.T, db *sql.DB, dialect migrate.Dialect) {
	ctx := context.Background()
	dropAll(t, db)

	c := migrate.NewCollection()
	c.Add("001_users", func(s *migrate.Schema) {
		s.Create("users", func(t *migrate.Table) {
			t.ID()
			t.String("name")
			t.String("display_name").Nullable()
		})
		s.Run(func(ctx context.Context, db migrate.DB) error {
			if _, err := db.ExecContext(ctx, `INSERT INTO users (name) VALUES ('seed')`); err != nil {
				return err
			}
			_, err := db.ExecContext(ctx, `UPDATE users SET display_name = name WHERE display_name IS NULL`)
			return err
		})
	}, migrate.WithDown(func(s *migrate.Schema) {
		s.Drop("users")
	}))

	m, _ := migrate.New(db, dialect, migrate.WithCollection(c))
	if err := m.Up(ctx); err != nil {
		t.Fatalf("Up: %v", err)
	}
	if got := count(t, db, `SELECT COUNT(*) FROM users WHERE display_name = 'seed'`); got != 1 {
		t.Errorf("data migration should have backfilled, got %d", got)
	}
	if err := m.Rollback(ctx, 1); err != nil {
		t.Fatalf("Rollback via explicit down: %v", err)
	}
}

func runRepeatable(t *testing.T, db *sql.DB, dialect migrate.Dialect) {
	ctx := context.Background()
	dropAll(t, db)
	if _, err := db.Exec("DROP VIEW IF EXISTS adults"); err != nil {
		t.Fatalf("drop view: %v", err)
	}

	// Drop-then-create keeps the repeatable portable to SQLite.
	build := func(minAge int) *migrate.Collection {
		c := migrate.NewCollection()
		c.Add("001_people", func(s *migrate.Schema) {
			s.Create("people", func(t *migrate.Table) {
				t.ID()
				t.String("name")
				t.Integer("age")
			})
		})
		c.AddRepeatable("adults_view", func(s *migrate.Schema) {
			s.Exec("DROP VIEW IF EXISTS adults")
			s.Exec(fmt.Sprintf("CREATE VIEW adults AS SELECT name FROM people WHERE age >= %d", minAge))
		})
		return c
	}

	m18, err := migrate.New(db, dialect, migrate.WithCollection(build(18)))
	if err != nil {
		t.Fatal(err)
	}
	if err := m18.Up(ctx); err != nil {
		t.Fatalf("first Up: %v", err)
	}
	mustExec(t, db, "INSERT INTO people (name, age) VALUES ('kid', 12)")
	mustExec(t, db, "INSERT INTO people (name, age) VALUES ('teen', 19)")
	mustExec(t, db, "INSERT INTO people (name, age) VALUES ('adult', 30)")
	if got := count(t, db, "SELECT COUNT(*) FROM adults"); got != 2 {
		t.Fatalf("view with age >= 18 should see 2 rows, got %d", got)
	}

	if err := m18.Up(ctx); err != nil {
		t.Fatalf("second Up: %v", err)
	}

	m21, err := migrate.New(db, dialect, migrate.WithCollection(build(21)))
	if err != nil {
		t.Fatal(err)
	}
	plans, err := m21.Plan(ctx)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plans) != 1 || plans[0].Name != "adults_view" {
		t.Fatalf("plan should contain just the due repeatable, got %+v", plans)
	}
	if err := m21.Up(ctx); err != nil {
		t.Fatalf("Up after edit: %v", err)
	}
	if got := count(t, db, "SELECT COUNT(*) FROM adults"); got != 1 {
		t.Fatalf("view with age >= 21 should see 1 row, got %d", got)
	}

	// Postgres requires dependent views to be dropped before rollback.
	if _, err := db.Exec("DROP VIEW IF EXISTS adults"); err != nil {
		t.Fatalf("drop dependent view: %v", err)
	}
	if err := m21.Rollback(ctx, 1); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if got := count(t, db, "SELECT COUNT(*) FROM schema_migrations WHERE batch = -1"); got != 1 {
		t.Fatalf("the repeatable record must survive rollbacks, got %d", got)
	}
}

func runBaseline(t *testing.T, db *sql.DB, dialect migrate.Dialect) {
	ctx := context.Background()
	dropAll(t, db)

	c := appSchema()
	m, _ := migrate.New(db, dialect, migrate.WithCollection(c))
	if err := m.Baseline(ctx); err != nil {
		t.Fatalf("Baseline: %v", err)
	}
	if _, err := db.Exec(`SELECT COUNT(*) FROM users`); err == nil {
		t.Fatal("Baseline must not create tables")
	}
	if got := count(t, db, `SELECT COUNT(*) FROM schema_migrations WHERE batch = 0`); got != 2 {
		t.Errorf("baselined records = %d, want 2", got)
	}
	if plans, _ := m.Plan(ctx); len(plans) != 0 {
		t.Errorf("nothing should be pending after Baseline, got %+v", plans)
	}
	if err := m.Up(ctx); err != nil {
		t.Fatalf("Up after Baseline: %v", err)
	}
}

// migrateDescIndex creates posts with a mixed-direction key on
// (created_at DESC, id); the caller verifies what the database recorded.
func migrateDescIndex(t *testing.T, db *sql.DB, dialect migrate.Dialect) {
	t.Helper()
	dropAll(t, db)
	t.Cleanup(func() { dropAll(t, db) })
	c := migrate.NewCollection()
	c.Add("001_create_posts", func(s *migrate.Schema) {
		s.Create("posts", func(t *migrate.Table) {
			t.ID()
			t.TimestampTz("created_at")
			t.Index("created_at", "id").Desc("created_at")
		})
	})
	m, err := migrate.New(db, dialect, migrate.WithCollection(c))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := m.Up(context.Background()); err != nil {
		t.Fatalf("Up: %v", err)
	}
}

// migrateDeferredForeign creates users and posts whose foreign key is
// checked at commit.
func migrateDeferredForeign(t *testing.T, db *sql.DB, dialect migrate.Dialect) {
	t.Helper()
	dropAll(t, db)
	t.Cleanup(func() { dropAll(t, db) })
	c := migrate.NewCollection()
	c.Add("001_create_users_posts", func(s *migrate.Schema) {
		s.Create("users", func(t *migrate.Table) {
			t.ID()
			t.String("name")
		})
		s.Create("posts", func(t *migrate.Table) {
			t.ID()
			t.ForeignID("user_id").Constrained().Deferrable()
		})
	})
	m, err := migrate.New(db, dialect, migrate.WithCollection(c))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := m.Up(context.Background()); err != nil {
		t.Fatalf("Up: %v", err)
	}
}

// insertChildFirst writes a post before its user inside one transaction,
// which only a deferred key allows, then confirms an orphan still fails.
func insertChildFirst(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO posts (id, user_id) VALUES (1, 1)"); err != nil {
		t.Fatalf("child before parent: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO users (id, name) VALUES (1, 'ann')"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if _, err := db.Exec("INSERT INTO posts (id, user_id) VALUES (2, 9)"); err == nil {
		t.Fatal("an orphan must still fail when its statement commits")
	}
}

func runReconcile(t *testing.T, db *sql.DB, dialect migrate.Dialect) {
	ctx := t.Context()
	dropAll(t, db)
	c := migrate.NewCollection()
	c.Add("a", func(s *migrate.Schema) { s.Exec("SELECT 1") })
	c.Add("b", func(s *migrate.Schema) { s.Exec("SELECT 2") })
	c.Add("c", func(s *migrate.Schema) { s.Exec("SELECT 3") })
	m, err := migrate.New(db, dialect, migrate.WithCollection(c), migrate.WithStrictChecksum(), migrate.WithRequiredChecksums())
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Baseline(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "UPDATE schema_migrations SET checksum = '' WHERE version = 'a'")
	mustExec(t, db, "UPDATE schema_migrations SET version = 'old' WHERE version = 'b'")
	if err = m.Up(ctx); !errors.Is(err, migrate.ErrChecksumMismatch) {
		t.Fatalf("missing sum: %v", err)
	}
	if err = m.Reconcile(ctx, migrate.RecordChanges{Forget: []string{"old"}, Baseline: []string{"b"}, Accept: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	st, err := m.Status(ctx)
	if err != nil || len(st) != 3 || !st[0].Applied || !st[1].Applied || st[0].ChecksumMissing || st[1].ChecksumMissing || st[0].Drifted || st[1].Drifted || st[2].Applied {
		t.Fatalf("unexpected reconciled status: %+v %v", st, err)
	}
	if err = m.Up(ctx); err != nil {
		t.Fatal(err)
	}
}
