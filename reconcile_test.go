package migrate

import (
	"errors"
	"strings"
	"testing"
)

func TestReconcile(t *testing.T) {
	for _, fail := range []bool{false, true} {
		f := newFakeDB()
		f.setRecords(record{version: "archived", batch: 1}, record{version: "001_users", batch: 3})
		m := testMigrator(t, f, Postgres, twoTables(), WithRequiredChecksums())
		if err := m.Up(t.Context()); !errors.Is(err, ErrChecksumMismatch) {
			t.Fatal(err)
		}
		statuses, err := m.Status(t.Context())
		if err != nil || !statuses[0].ChecksumMissing || statuses[1].ChecksumMissing || !statuses[2].ChecksumMissing {
			t.Fatalf("status %+v: %v", statuses, err)
		}
		fault := errors.New("write failed")
		if fail {
			f.fail("UPDATE ", fault)
		}
		err = m.Reconcile(t.Context(), RecordChanges{Forget: []string{"archived"}, Baseline: []string{"002_posts"}, Accept: []string{"001_users"}})
		if (fail && !errors.Is(err, fault)) || (!fail && err != nil) {
			t.Fatal(err)
		}
		log := strings.Join(f.logged(), "|")
		end := "COMMIT"
		if fail {
			end = "ROLLBACK"
		}
		for _, fragment := range []string{"BEGIN", "DELETE FROM", "INSERT INTO", end, "pg_advisory_unlock"} {
			if !strings.Contains(log, fragment) {
				t.Fatalf("missing %q: %s", fragment, log)
			}
		}
		if strings.Contains(log, `CREATE TABLE "posts"`) {
			t.Fatalf("ran migration: %s", log)
		}
	}
}

func TestReconcileRejectsStalePlans(t *testing.T) {
	f := newFakeDB()
	f.setRecords(record{version: "001_users", batch: 1})
	c := twoTables()
	c.AddRepeatable("seed", func(s *Schema) { s.Exec("SELECT 1") })
	m := testMigrator(t, f, Postgres, c)
	for _, bad := range []RecordChanges{
		{Forget: []string{"001_users"}}, {Forget: []string{"gone"}},
		{Baseline: []string{"001_users"}}, {Baseline: []string{"seed"}},
		{Baseline: []string{"002_posts", "002_posts"}}, {Accept: []string{"002_posts"}},
		{Accept: []string{"seed"}}, {Forget: []string{"001_users"}, Accept: []string{"001_users"}},
	} {
		if err := m.Reconcile(t.Context(), bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if len(f.loggedContaining("COMMIT")) != 0 {
		t.Fatal("invalid plan committed")
	}
	if err := testMigrator(t, newFakeDB(), ClickHouse, c, WithoutLock()).Reconcile(t.Context(), RecordChanges{}); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatal(err)
	}
}
