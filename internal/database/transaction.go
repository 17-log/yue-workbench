package database

import (
	"context"
	"database/sql"
)

type Dialect uint8

const (
	SQLite Dialect = iota
	PostgreSQL
)

// Lock serializes operations on the same resource across server instances.
// SQLite obtains its write lock with BEGIN IMMEDIATE instead.
func (d Dialect) Lock(ctx context.Context, tx *sql.Tx, namespace, key string) error {
	if d != PostgreSQL {
		return nil
	}
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, namespace+":"+key)
	return err
}

// ForUpdate appends a PostgreSQL row lock to a single-row read before mutation.
func (d Dialect) ForUpdate(query string) string {
	if d == PostgreSQL {
		return query + " FOR UPDATE"
	}
	return query
}
