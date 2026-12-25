package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// Open initializes the application schema in the configured database. PostgreSQL
// and the standalone demonstration database have separate storage locations.
func Open(ctx context.Context, postgresURL, sqliteFile, schema string, upgrades ...string) (*sql.DB, Dialect, error) {
	var db *sql.DB
	var err error
	dialect := SQLite
	if postgresURL != "" {
		dialect = PostgreSQL
		cfg, parseErr := pgx.ParseConfig(postgresURL)
		if parseErr != nil {
			return nil, dialect, errors.New("invalid YUE_DATABASE_URL")
		}
		db = stdlib.OpenDB(*cfg)
		db.SetMaxOpenConns(32)
		db.SetMaxIdleConns(8)
		db.SetConnMaxLifetime(30 * time.Minute)
		db.SetConnMaxIdleTime(10 * time.Minute)
	} else {
		db, err = openSQLite(sqliteFile)
		if err != nil {
			return nil, dialect, err
		}
	}
	if err = db.PingContext(ctx); err != nil {
		db.Close()
		if dialect == PostgreSQL {
			return nil, dialect, errors.New("cannot connect to PostgreSQL, check YUE_DATABASE_URL and database availability")
		}
		return nil, dialect, err
	}
	if err = migrate(ctx, db, dialect, schema, upgrades); err != nil {
		db.Close()
		return nil, dialect, err
	}
	return db, dialect, nil
}

func openSQLite(file string) (*sql.DB, error) {
	db, err := sqlitePool(file, false)
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}

// OpenSQLiteReadPool opens query-only WAL connections with deferred transactions.
func OpenSQLiteReadPool(file string) (*sql.DB, error) {
	db, err := sqlitePool(file, true)
	if err != nil {
		return nil, err
	}
	poolSize := max(4, runtime.NumCPU())
	db.SetMaxOpenConns(poolSize)
	db.SetMaxIdleConns(poolSize)
	db.SetConnMaxIdleTime(5 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func sqlitePool(file string, readOnly bool) (*sql.DB, error) {
	file, err := filepath.Abs(file)
	if err != nil {
		return nil, err
	}
	address := url.URL{Scheme: "file", Path: filepath.ToSlash(file)}
	if !strings.HasPrefix(address.Path, "/") {
		address.Path = "/" + address.Path
	}
	q := address.Query()
	for _, pragma := range []string{"busy_timeout(8000)", "foreign_keys(ON)", "journal_mode(WAL)"} {
		q.Add("_pragma", pragma)
	}
	if readOnly {
		q.Add("_pragma", "query_only(ON)")
	} else {
		q.Add("_pragma", "synchronous(FULL)")
		q.Set("_txlock", "immediate")
	}
	address.RawQuery = q.Encode()
	return sql.Open("sqlite", address.String())
}

func migrate(ctx context.Context, db *sql.DB, dialect Dialect, schema string, upgrades []string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = dialect.Lock(ctx, tx, "schema", "yue-workbench"); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS yue_schema_migrations(version INT PRIMARY KEY, applied_at BIGINT NOT NULL)`); err != nil {
		return err
	}
	var version int
	if err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM yue_schema_migrations`).Scan(&version); err != nil {
		return err
	}
	latest := len(upgrades) + 1
	if version > latest {
		return fmt.Errorf("database schema %d requires a newer YUE server", version)
	}
	if version == latest {
		return tx.Commit()
	}
	if version == 0 {
		if err := bootstrap(ctx, tx, dialect, schema); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO yue_schema_migrations(version,applied_at) VALUES(1,$1)`, time.Now().Unix()); err != nil {
			return err
		}
		version = 1
	}
	for version < latest {
		if _, err = tx.ExecContext(ctx, adaptSchema(dialect, upgrades[version-1])); err != nil {
			return fmt.Errorf("migrate database to schema %d: %w", version+1, err)
		}
		version++
		if _, err = tx.ExecContext(ctx, `INSERT INTO yue_schema_migrations(version,applied_at) VALUES($1,$2)`, version, time.Now().Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func adaptSchema(dialect Dialect, schema string) string {
	if dialect == PostgreSQL {
		return strings.NewReplacer("INTEGER", "BIGINT", " BLOB", " BYTEA").Replace(schema)
	}
	return schema
}
func bootstrap(ctx context.Context, tx *sql.Tx, dialect Dialect, schema string) error {
	var err error
	if _, err = tx.ExecContext(ctx, adaptSchema(dialect, schema)); err != nil {
		return fmt.Errorf("create database schema: %w", err)
	}
	if dialect == PostgreSQL {
		// Existing reads use insertion order to resolve second-resolution timestamp
		// ties. Use standard identity columns for those orderings on PostgreSQL.
		for _, table := range []string{"audit", "skill_versions", "task_events", "tasks", "usage_requests", "wallet_entries"} {
			if _, err = tx.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN IF NOT EXISTS rowid BIGINT GENERATED ALWAYS AS IDENTITY"); err != nil {
				return fmt.Errorf("create insertion order on %s: %w", table, err)
			}
		}
	} else {
		for _, table := range []string{"wallets", "member_caps"} {
			var present int
			if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info($1) WHERE name='version'", table).Scan(&present); err != nil {
				return err
			}
			if present == 0 {
				if _, err = tx.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN version INTEGER NOT NULL DEFAULT 1"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
