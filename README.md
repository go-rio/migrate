# migrate

[![Doc](https://pkg.go.dev/badge/github.com/go-rio/migrate.svg)](https://pkg.go.dev/github.com/go-rio/migrate)
[![Go](https://img.shields.io/github/go-mod/go-version/go-rio/migrate)](https://go.dev/)
[![Release](https://img.shields.io/github/release/go-rio/migrate.svg)](https://github.com/go-rio/migrate/releases)
[![Test](https://github.com/go-rio/migrate/actions/workflows/test.yml/badge.svg)](https://github.com/go-rio/migrate/actions/workflows/test.yml)
[![License](https://img.shields.io/github/license/go-rio/migrate)](https://opensource.org/license/MIT)

Schema migrations written as Go code and compiled into your binary: one
declaration compiles to PostgreSQL, MySQL, SQLite, or single-server
ClickHouse SQL, with automatic rollback, dry-run plans, checksums, and
repeatable migrations. No SQL files to ship, no CLI to install, no
dependencies beyond `database/sql`.

```go
func init() {
	migrate.Add("20260708100000_create_users", func(s *migrate.Schema) {
		s.Create("users", func(t *migrate.Table) {
			t.ID()
			t.String("email").Unique()
			t.Enum("role", "admin", "member").Default("member")
			t.ForeignID("team_id").Constrained().CascadeOnDelete()
			t.Timestamps()
		})
	})
}
```

## Getting started

Requires Go 1.27+.

```bash
go get github.com/go-rio/migrate
```

Register migrations from `init` functions and apply them at startup:

```go
// migrations/20260708100000_create_users.go
package migrations

import "github.com/go-rio/migrate"

func init() {
	migrate.Add("20260708100000_create_users", func(s *migrate.Schema) {
		s.Create("users", func(t *migrate.Table) {
			t.ID()
			t.String("email").Unique()
			t.Timestamps()
		})
	})
}
```

```go
// main.go
package main

import (
	"context"
	"database/sql"
	"log"

	"github.com/go-rio/migrate"
	_ "github.com/jackc/pgx/v5/stdlib" // any database/sql driver

	_ "app/migrations" // registers the migrations
)

func main() {
	db, err := sql.Open("pgx", "postgres://localhost/app")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	m, err := migrate.New(db, migrate.Postgres)
	if err != nil {
		log.Fatal(err)
	}
	if err := m.Up(context.Background()); err != nil {
		log.Fatal(err)
	}
}
```

Dialects are `migrate.Postgres`, `migrate.MySQL`, `migrate.SQLite`, and
`migrate.ClickHouse`. `New` accepts any `*sql.DB` (`rdb.Unwrap()` from the
[rio](https://github.com/go-rio/rio) ORM) and never closes it. Each run
uses one dedicated `*sql.Conn`: lock, DDL, and bookkeeping share a session.

## Features

- **One declaration, four dialects.** PostgreSQL, MySQL, SQLite, and
  single-server ClickHouse; unsupported operations fail at compile time.
- **Automatic rollback.** Structural operations reverse themselves;
  information-discarding ones (drops, raw SQL, Go functions) need an
  explicit `WithDown` or fail with `ErrIrreversible`.
- **Reviewable and tamper-evident.** `Plan` previews pending SQL,
  `Collection.SQL` renders offline, checksums flag applied migrations
  edited afterwards.
- **Serialized and safe.** Advisory locks keep concurrent migrators apart;
  a safety analysis flags risky operations before anything executes.

### Migration files

Keep one file per migration in a `migrations` package, imported for effect
from `main` (`import _ "app/migrations"`). Names order lexically and are
recorded in the database, so start them with a sortable timestamp;
registration panics on duplicate or malformed names at init time.
Declarations must be deterministic — they re-run for planning, checksums,
application, and rollback. `migrate.Add` registers into the package-level
collection; `migrate.NewCollection` with `WithCollection` keeps an explicit
one.

### Columns

```go
s.Create("articles", func(t *migrate.Table) {
	t.ID()                            // auto-incrementing 64-bit primary key
	t.String("slug", 80).Unique()     // VARCHAR(80), defaults to 255
	t.Text("body")                    // unbounded text
	t.Decimal("rating", 3, 1).Nullable()
	t.JSON("meta").Nullable()         // JSONB / JSON / TEXT
	t.UUID("public_id").DefaultExpr("gen_random_uuid()")
	t.Enum("state", "draft", "live")  // native ENUM or CHECK constraint
	t.Timestamps()                    // nullable created_at, updated_at
	t.SoftDeletes()                   // nullable deleted_at
	t.Column("tags", "text[]")        // any dialect type, verbatim
})
```

- Columns are `NOT NULL` unless marked `.Nullable()`.
- `Default` takes portable scalars, including defined types —
  `t.Enum("state", StateDraft, StateLive).Default(StateDraft)` works. SQL
  expressions go through `DefaultExpr`; `UseCurrent()` defaults to the
  current timestamp.
- Relational engines: `.Unique()`, `.Index()`, `.Primary()`,
  `.AutoIncrement()`; ClickHouse rejects these with an alternative.
- Also: `.Unsigned()` (MySQL, ClickHouse), `.StoredAs(expr)` /
  `.VirtualAs(expr)` generated columns, `.Comment(...)`, `.Collation(name)`
  (the dialect's own collation name; ClickHouse rejects it), `.After(...)` /
  `.First()` on MySQL and ClickHouse alterations, `.UseCurrentOnUpdate()`
  (MySQL only).
- Table names may be schema-qualified: `s.Create("analytics.events", ...)`.
- CHECK constraints must be named so they can be dropped later:
  `t.Check("orders_price_positive", "price > 0")`; `t.DropCheck(name)`.

`t.ID()` is `t.BigInteger("id").Unsigned().AutoIncrement()`;
`.AutoIncrement()` compiles per engine:

| Engine | Form |
|---|---|
| PostgreSQL | identity column, `GENERATED BY DEFAULT AS IDENTITY` (not legacy serial) |
| MySQL | `AUTO_INCREMENT` |
| SQLite | `INTEGER PRIMARY KEY AUTOINCREMENT` |
| ClickHouse | unsupported — generate IDs in the application |

### Indexes and foreign keys

```go
t.Index("a", "b")                 // articles_a_b_index
t.Unique("slug").Name("custom")   // custom name
t.Primary("a", "b")               // composite primary key
t.ForeignID("user_id").Constrained()             // → users.id, inferred
t.Foreign("code").References("regions", "code")  // existing column, explicit
```

Referential actions chain: `CascadeOnDelete`, `RestrictOnDelete`,
`NullOnDelete`, and the `OnUpdate` variants; `Deferrable()` checks the key
at commit on PostgreSQL and SQLite, so rows can reference each other within
one transaction (MySQL rejects it). Names follow
`{table}_{columns}_{index|unique|foreign}`, so dropping by columns
(`t.DropIndex("a", "b")`, `t.DropForeign("user_id")`) reconstructs the
created name; `DropIndexByName`/`DropForeignByName` take exact names.
Unsupported index modifier combinations fail at compile time with advice:

```go
t.Index("created_at", "id").Desc("created_at") // mixed-direction key, as keyset paging orders (MySQL 8.0+)
t.Unique("name").Where("deleted_at IS NULL")  // partial index (Postgres, SQLite)
t.Index("payload").Using("gin")               // method (Postgres); btree/hash on MySQL
t.Unique("email").Include("name")             // covering index (Postgres)
t.Unique("email").NullsNotDistinct()          // one NULL at most (Postgres 15+)
t.Index("user_id").Concurrently()             // online build (Postgres)
t.FullText("title", "body")                   // MySQL; Postgres: IndexExpr + gin
t.Spatial("location")                         // MySQL geometry index
t.IndexExpr("users_email_lower_index", "lower(email)")  // name required
t.UniqueExpr("users_email_lower_unique", "lower(email)")
```

A partial unique index is the soft-delete pattern: deleted rows release the
name, live rows still cannot share it. `.Concurrently()` cannot run inside
a transaction — declare the migration `WithoutTransaction()`, which compile
enforces; its rollback drops concurrently too. Other dialects ignore it.

`IndexExpr` expressions render verbatim into the index key list on
PostgreSQL and SQLite: parenthesize PostgreSQL arithmetic yourself
(`"(a + b)"`) and append anything that belongs outside the parentheses,
such as an operator class (`"lower(email) text_pattern_ops"`). MySQL alone
requires every functional key part parenthesized, so each expression gains
one pair there.

MySQL indexes a `Text`, `Binary`, or `JSON` column only by prefix or through
a generated column, so a plain index over one fails at compile time with
both alternatives named; `FullText` is the exception.

#### Named unique constraints

```go
t.UniqueConstraint("uk_inventory_ref", "owner_id", "client_ref") // ON CONFLICT ON CONSTRAINT target
t.DropConstraint("uk_inventory_ref")                             // irreversible
```

Inline in `Create`, `ADD CONSTRAINT` in `Table` (MySQL `DROP CONSTRAINT`
needs 8.0.19+). SQLite alters via `Recreate`, which keeps the name. Partial
and expression uniqueness stay indexes.

### Altering tables

```go
migrate.Add("20260801120000_polish_users", func(s *migrate.Schema) {
	s.Table("users", func(t *migrate.Table) {
		t.String("nickname", 50).Nullable().Index()
		t.RenameColumn("name", "full_name")
		t.DropColumn("legacy_flags")
	})
	s.Rename("groups", "teams")
})
```

Each change compiles to its own statement and reverses individually. Also:
`RenameIndex`, `DropUnique`, `DropFullText`, `DropSpatial`, `DropPrimary`,
`t.Comment(...)`.

To alter a column, restate its complete target definition with `.Change()`:

```go
t.String("name", 500).Nullable().Change()        // widen + allow NULL
t.Integer("age").Change().Using("age::integer")  // Postgres cast for old rows
```

`Change` is a restatement — an omitted default drops any existing one.
MySQL and ClickHouse compile it to `MODIFY COLUMN`; Postgres emits separate
`ALTER COLUMN` statements for type (with the optional `USING`), nullability,
and default; SQLite cannot alter columns — use `Recreate`. Index modifiers,
primary keys, auto-increment, and generated expressions cannot be restated.
The old definition is discarded, so rolling back needs `WithDown`.

### Rebuilding tables

`Recreate` declares the full target table and rebuilds it around the data
(create temporary, copy rows, capture triggers, drop old, rename, rebuild
indexes, recreate triggers) — for whatever `ALTER TABLE` cannot do, which
on SQLite is any constraint change. Postgres and SQLite run the rebuild
inside the migration's transaction, so a failure leaves the original
untouched; MySQL and ClickHouse reject `Recreate` at compile time because
no transaction protects the copy/drop/rename sequence.

```go
s.Recreate("users", func(t *migrate.Table) {
	t.ID()
	t.String("email").Unique()                         // the new constraint
	t.Integer("logins").Default(0).SkipCopy()          // brand-new column
	t.Integer("age").CopyFrom("CAST(age AS INTEGER)")  // retype during copy
})
```

- Columns copy by name; `SkipCopy` marks columns absent from the old table,
  `CopyFrom` substitutes a SELECT expression.
- Combining `Recreate` with `WithoutTransaction` is a compile-time error,
  and rolling back needs `WithDown`.
- Postgres refuses to rebuild a table referenced by foreign keys or views;
  the transaction rolls back cleanly. Use native `ALTER` there.
- Constraint and index names resolve for the final table name, so later
  `DropUnique`/`DropForeign` still work.
- Triggers (created via `Exec`) are captured and recreated verbatim; a
  trigger the new shape breaks fails the replay and rolls back.
- SQLite: with `PRAGMA foreign_keys=ON` and child rows referencing the
  table, run on a connection with enforcement off (the default).

### Raw SQL and data migrations

```go
migrate.Add("20260805090000_backfill",
	func(s *migrate.Schema) {
		s.Exec(`UPDATE users SET plan = 'free' WHERE plan IS NULL`)
		s.Run(func(ctx context.Context, db migrate.DB) error {
			_, err := db.ExecContext(ctx, `UPDATE users SET score = score * 10`)
			return err
		})
	},
	migrate.WithDown(func(s *migrate.Schema) {
		s.Exec(`UPDATE users SET score = score / 10`)
	}),
)
```

`Exec` is checksummed and shows in plans. `Run` is arbitrary Go: it
receives the migration's transaction when there is one (the dedicated
`*sql.Conn` otherwise) and is invisible to checksums; `migrate.DB` is
satisfied by `*sql.Tx`, `*sql.Conn`, and `*sql.DB`. Keep DDL out of `Run`
on MySQL — implicit commits inside an opaque function escape the failure
report. Statements that refuse transactions (`CREATE INDEX CONCURRENTLY`)
need `migrate.WithoutTransaction()`; each statement then commits as it
runs.

### Repeatable migrations

A repeatable migration re-runs whenever its compiled SQL changes — for
views, functions, triggers, and reference data:

```go
migrate.AddRepeatable("active_users_view", func(s *migrate.Schema) {
	s.Exec(`CREATE OR REPLACE VIEW active_users AS
	        SELECT * FROM users WHERE deleted_at IS NULL`)
})
```

Repeatables run after versioned migrations, in name order, and must be
idempotent (`CREATE OR REPLACE`; on SQLite `DROP ... IF EXISTS` then
`CREATE`). `Status` shows a changed one as drifted-pending, `Plan` renders
it, and rollbacks leave repeatables untouched — `Reset` forgets their
records so the next `Up` re-runs them all. A `Run` body is invisible to the
checksum: edit SQL, not Go, to trigger a re-run. Postgres refuses to roll
back a migration whose table a live view depends on; drop the view first.

### Running

| Call | Effect |
|---|---|
| `m.Up(ctx)` | apply pending migrations as one batch, then changed repeatables |
| `m.Rollback(ctx, n)` | undo the n most recently applied migrations |
| `m.RollbackBatch(ctx)` | undo everything the last `Up` applied |
| `m.Reset(ctx)` | undo everything, baselined rows included |
| `m.Status(ctx)` | applied / pending / drifted / unregistered, per migration |
| `m.Plan(ctx)`, `m.PlanRollback(ctx, n)`, `m.PlanRollbackBatch(ctx)` | the SQL that would run, without running it |
| `m.Baseline(ctx)` | record migrations as applied without executing; an optional name bounds it |
| `m.Repair(ctx)` | re-record versioned checksums after a reviewed edit |
| `m.Fresh(ctx)` | **development only**: drop every table, re-run everything |

`Rollback` and `RollbackBatch` skip baselined rows; only `Reset` reverses
them. Run `Up` at startup where the dialect provides a lock, or from a
dedicated deploy step. Options: `WithCollection` (explicit collection
instead of the global registry), `WithTable` (records table and lock
namespace), `WithoutLock`, `WithLockTimeout` (default one minute),
`WithStrictChecksum`, `WithSafety`, `WithLogger`, `WithClock`.

Each applied migration records a checksum of its compiled SQL and arguments
(type-tagged, length-prefixed; pointer arguments hash by value). On drift,
`Up` warns — or fails with `ErrChecksumMismatch` under `WithStrictChecksum`
— `Status` reports it, and `Repair` re-records after review.

### Safety analysis

Before executing anything, the migrator checks declarative operations that
are safe empty but dangerous on a loaded database: destructive drops,
backward-incompatible renames, `NOT NULL` additions without defaults,
column changes that rewrite tables, and Postgres index and foreign-key
builds that lock large tables. On ClickHouse it warns that old rows read a
new non-`Nullable` column's zero value, that type changes rewrite data, and
that a new `CHECK` does not validate historical rows. Creating tables never
warns; `Exec`, `Run`, and engine fragments are manual-review boundaries and
are not parsed. `Plan` attaches findings to each planned migration.

| Mode | Behavior |
|---|---|
| `SafetyWarn` (default) | logs each finding through `WithLogger` and proceeds |
| `WithSafety(migrate.SafetyStrict)` | `Up` fails with `ErrUnsafe` before executing, listing every finding across the run |
| `WithSafety(migrate.SafetyOff)` | disables the analysis |
| `Assured()` (per migration) | marks a reviewed migration; the analysis skips it |

### Dialect differences

| | PostgreSQL | MySQL | SQLite | ClickHouse |
|---|---|---|---|---|
| Execution | full migration transaction | transaction protects DML; DDL commits implicitly | full migration transaction | no transaction; ordered statements on one dedicated connection |
| Built-in lock | session advisory lock | `GET_LOCK`, session-level | single writer + record-first bookkeeping | none; fails with `ErrLockUnsupported` |
| Failure | everything rolls back | error names the prefix committed by implicit DDL | everything rolls back | error names the statement and the possibly-effective prefix |
| `Change()` | per-property `ALTER COLUMN` (+ `USING`) | `MODIFY COLUMN` | compile error — use `Recreate` | `MODIFY COLUMN` |
| Constraint changes | full support | full support | compile error — use `Recreate` | named `CHECK` add/drop only |
| Notable types | `JSONB`, `TIMESTAMPTZ`, `UUID` | `DATETIME(6)`, native `ENUM`, `JSON` | typed affinities, enum via `CHECK` | `DateTime64(6)`, `JSON`, `UUID`, `Enum8/16` |

Failed runs never add a migration record, and there is deliberately no
dirty-state `force` API. Session advisory locks do not survive
transaction-pooling proxies (PgBouncer in transaction mode): point the
migrator at the database directly or through a session-mode pool.

#### ClickHouse

Support targets one ClickHouse 26.0+ server and one local database — no
`ON CLUSTER`, Keeper/ZooKeeper, replicated databases, `Distributed` tables,
or multi-replica consistency. With no built-in lock, every writing method
(`Up`, rollbacks, `Reset`, `Baseline`, `Repair`, `Fresh`) fails with
`ErrLockUnsupported` until the deploy system serializes execution and you
pass `WithoutLock`; `Status`, `Plan`, and `Collection.SQL` need no option.

Every `Create` must declare its storage engine and sorting key:

```go
s.Create("events", func(t *migrate.Table) {
	t.UUID("id")
	t.TimestampTz("occurred_at")
	t.JSON("payload")
	t.ClickHouseEngine("MergeTree() PARTITION BY toYYYYMM(occurred_at) ORDER BY occurred_at")
})
```

`ClickHouseEngine` is the trusted fragment after `ENGINE =` — parameters,
`PARTITION BY`, `ORDER BY`, `PRIMARY KEY`, `SAMPLE BY`, TTL, `SETTINGS`;
omit `ENGINE =`, a table `COMMENT`, and the trailing semicolon. Other
dialects ignore it, so a shared migration still compiles everywhere.

Relational uniqueness cannot be preserved, so ClickHouse rejects
`ID`/`AutoIncrement`, `Primary`/`Unique`, every index builder and index
drop/rename, foreign keys, `UseCurrentOnUpdate`, `Using`, primary-key
alterations, and `Recreate`. Each error names the alternative: sorting keys
in `ClickHouseEngine`, a plain `UInt64` for an unconstrained `ForeignID`,
`Exec("ALTER TABLE ... ADD INDEX ... TYPE ...")` plus `WithDown` for
data-skipping indexes.

| Declaration | ClickHouse type |
|---|---|
| `String`, `Text`, `Binary` | `String` (length is not a constraint) |
| `Char(n)` | `FixedString(n)` |
| `TinyInteger` … `BigInteger` | `Int8` … `Int64`; `Unsigned()` gives `UInt8` … `UInt64` |
| `Boolean`, `Float`, `Double` | `Bool`, `Float32`, `Float64` |
| `Decimal(p,s)`, `Date`, `Time` | `Decimal(p,s)`, `Date`, `Time` |
| `DateTime`, `Timestamp` | `DateTime64(6)` |
| `TimestampTz` | `DateTime64(6, 'UTC')` |
| `JSON`, `UUID` | `JSON`, `UUID` |
| `Enum` | stable positive numbering: `Enum8` to 127 values, `Enum16` to 32767 |
| `Column(name, sqlType)` | the type, verbatim |

`Nullable()` wraps the type in `Nullable(T)`; defaults, `now64(6)`,
`MATERIALIZED`/`ALIAS`, comments, and named `CHECK` constraints compile
natively. The history insert runs last with `async_insert = 0`; record
updates and deletes use `mutations_sync = 1`. A duplicate history version
is a hard error — proof the external serialization guarantee was violated;
after any failure, reconcile schema and history before retrying or
baselining.

## Contributing

Bug reports, questions, and pull requests are welcome; see
[CONTRIBUTING.md](CONTRIBUTING.md) for the test setup, commit conventions,
comment style, and release process.

## Contributors

Thanks to everyone who has [contributed](https://github.com/go-rio/migrate/graphs/contributors).

## License

go-rio/migrate is released under the [MIT License](LICENSE), © 2026-now
TreeNewBee.

### Reconciling a reviewed records table

After consolidating migrations, verify that the live schema already matches
the declarations. `Reconcile` runs no migration bodies. It applies only the
listed changes in one transaction under the configured migration lock on
PostgreSQL, SQLite and MySQL (use a transactional records table). ClickHouse
returns `errors.ErrUnsupported`.

```go
err := m.Reconcile(ctx, migrate.RecordChanges{
    Forget:   []string{"20261004_old_patch"},
    Baseline: []string{"20261001_consolidated"},
    Accept:   []string{"20260930_schema"},
})
```

Forget removes only unregistered applied records. Baseline records pending
versioned migrations with their checksums in batch zero. Accept refreshes
checksums of applied versioned migrations. Repeated names and inconsistent
states fail the whole operation. `Status.ChecksumMissing` distinguishes
legacy blanks from a known checksum. Use `WithRequiredChecksums()` alongside
`WithStrictChecksum()` to make `Up` reject both missing and changed checksums.
