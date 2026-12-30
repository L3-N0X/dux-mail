// Package repo wraps the Ent client behind domain-shaped queries and
// mutations, and owns database opening/migration. SQLite runs in WAL
// mode with foreign keys on; the driver is CGO-free (modernc.org/sqlite).
package repo

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"sync"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/arqueon/dux-mail/core/ent"

	sqlite "modernc.org/sqlite"
)

var (
	registerFuncsOnce sync.Once
	registerFuncsErr  error
)

func registerSQLiteFuncs() error {
	registerFuncsOnce.Do(func() {
		registerFuncsErr = sqlite.RegisterDeterministicScalarFunction(
			"utf8_lower",
			1,
			func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
				if len(args) == 0 || args[0] == nil {
					return nil, nil
				}
				switch v := args[0].(type) {
				case string:
					return strings.ToLower(v), nil
				case []byte:
					return strings.ToLower(string(v)), nil
				default:
					return strings.ToLower(fmt.Sprint(v)), nil
				}
			},
		)
	})
	return registerFuncsErr
}

// OpenFile opens (creating if needed) the SQLite database at path and
// runs schema migration.
func OpenFile(ctx context.Context, path string) (*ent.Client, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)", path)
	return open(ctx, dsn)
}

// OpenMemory opens an in-memory database (tests).
func OpenMemory(ctx context.Context) (*ent.Client, error) {
	return open(ctx, "file:dankmail?mode=memory&cache=shared&_pragma=foreign_keys(ON)")
}

func open(ctx context.Context, dsn string) (*ent.Client, error) {
	if err := registerSQLiteFuncs(); err != nil {
		return nil, fmt.Errorf("register sqlite funcs: %w", err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if err := addFolderArrival(ctx, db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate folder arrival: %w", err)
	}
	drv := entsql.OpenDB(dialect.SQLite, db)
	client := ent.NewClient(ent.Driver(drv))
	if err := client.Schema.Create(ctx); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := migrateSearch(ctx, db); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("migrate search: %w", err)
	}
	if err := migrateThreadDenorm(ctx, db); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("migrate denorm: %w", err)
	}
	return client, nil
}

// addFolderArrival adds threads.folder_arrival to an existing database before
// ent's auto-migration sees it missing. Ent would rebuild the threads table,
// which SQLite refuses while the denormalization triggers reference it.
func addFolderArrival(ctx context.Context, db *sql.DB) error {
	var columns, present int
	if err := db.QueryRowContext(ctx,
		"SELECT count(*), count(CASE WHEN name = 'folder_arrival' THEN 1 END) FROM pragma_table_info('threads')",
	).Scan(&columns, &present); err != nil {
		return err
	}
	if columns == 0 || present > 0 {
		return nil // fresh database, or already migrated
	}
	_, err := db.ExecContext(ctx, "ALTER TABLE threads ADD COLUMN folder_arrival bool NOT NULL DEFAULT (false)")
	return err
}

// Repo is the domain-facing handle. Query/mutation methods are organized
// per domain in sibling files (threads_queries.go, ops_mutations.go, ...)
// as they land in Anillo 1.
type Repo struct {
	client *ent.Client
}

func New(client *ent.Client) *Repo { return &Repo{client: client} }

// WithTx runs fn inside a transaction, rolling back on error or panic.
func (r *Repo) WithTx(ctx context.Context, fn func(tx *ent.Tx) error) error {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if v := recover(); v != nil {
			_ = tx.Rollback()
			panic(v)
		}
	}()
	if err := fn(tx); err != nil {
		if rerr := tx.Rollback(); rerr != nil {
			err = fmt.Errorf("%w (rollback: %v)", err, rerr)
		}
		return err
	}
	return tx.Commit()
}
