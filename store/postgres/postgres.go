// Package postgres implements the durable Astral Store on a host-owned
// database/sql pool using pgx/v5/stdlib. Each namespace owns a distinct schema.
// Use a trusted database role. A namespace is a storage boundary, not a grant.
package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	core "github.com/oines/astral-core"
)

//go:embed schema.sql
var schemaSQL string

const schemaVersion = 1

type Store struct {
	pool   *sql.DB
	schema string
	closed atomic.Bool
}

var (
	_ core.Store          = (*Store)(nil)
	_ core.SessionDeleter = (*Store)(nil)
	_ core.BranchDeleter  = (*Store)(nil)
)

func schemaName(namespace string) string {
	sum := sha256.Sum256([]byte(namespace))
	return fmt.Sprintf("astral_core_%x", sum[:24])
}

// Open initializes a new namespace atomically or checks the existing format.
// The host owns pool and must close it after all users have stopped.
func Open(ctx context.Context, pool *sql.DB, namespace string) (*Store, error) {
	if pool == nil || strings.TrimSpace(namespace) == "" {
		return nil, core.ErrInvalid
	}
	s := &Store{pool: pool, schema: schemaName(namespace)}
	err := s.write(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", s.schema); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT to_regnamespace($1) IS NOT NULL", s.schema).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.Exec(ctx, "CREATE SCHEMA "+s.schema); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, schemaSQL); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "INSERT INTO format VALUES ($1,$2)", schemaVersion, core.FormatVersion)
			return err
		}
		var version, format int
		if err := tx.QueryRow(ctx, "SELECT schema_version,format_version FROM format").Scan(&version, &format); err != nil {
			return err
		}
		if version != schemaVersion || !core.SupportsFormat(format) {
			return core.ErrUnsupportedFormat
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Close prevents further operations on this handle without closing the pool.
func (s *Store) Close() error { s.closed.Store(true); return nil }

// Raw borrows a pgx connection for exactly one transaction. The local path
// cannot leak through the shared pool. Explicit pg_temp last prevents shadowing.
func (s *Store) transaction(ctx context.Context, mode string, fn func(pgx.Tx) error) error {
	if s.closed.Load() {
		return core.ErrClosed
	}
	c, err := s.pool.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	err = c.Raw(func(driver any) error {
		conn, ok := driver.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("%w: postgres requires pgx/v5/stdlib", core.ErrInvalid)
		}
		// Begin and select this transaction's namespace in one round trip.
		begin := "BEGIN ISOLATION LEVEL " + mode + "; SET LOCAL search_path = " + s.schema + ", pg_temp"
		return pgx.BeginTxFunc(ctx, conn.Conn(), pgx.TxOptions{BeginQuery: begin}, fn)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return core.ErrNotFound
	}
	var dbErr *pgconn.PgError
	if errors.As(err, &dbErr) {
		if dbErr.Code == "23505" && (dbErr.ConstraintName == "entries_pkey" || dbErr.ConstraintName == "attempts_pkey") {
			return core.ErrCorrupt
		}
		switch dbErr.Code {
		case "23505", "40001", "40P01":
			return core.ErrConflict
		case "23514":
			return core.ErrCorrupt
		}
	}
	return err
}

func (s *Store) read(ctx context.Context, fn func(pgx.Tx) error) error {
	return s.transaction(ctx, "REPEATABLE READ READ ONLY", fn)
}
func (s *Store) write(ctx context.Context, fn func(pgx.Tx) error) error {
	return s.transaction(ctx, "READ COMMITTED", fn)
}

// Schema reports the physical schema for host-owned monitoring and maintenance.
func (s *Store) Schema() string { return s.schema }
