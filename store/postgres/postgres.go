// Package postgres implements the durable Astral Store on a host-owned
// database/sql pool using pgx/v5/stdlib. Namespace handles share a fixed schema.
// Use a trusted database role. A namespace is a storage boundary, not a grant.
package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	core "github.com/oines/astral-core"
)

//go:embed schema.sql
var schemaSQL string

const schemaVersion = 2

type Store struct {
	pool   *sql.DB
	key    []byte
	hexKey string
	closed atomic.Bool
}

var (
	_ core.Store          = (*Store)(nil)
	_ core.SessionDeleter = (*Store)(nil)
	_ core.BranchDeleter  = (*Store)(nil)
)

// Initialize installs the shared tables once, using deployment credentials.
// Concurrent deploys serialize here. Runtime roles need no DDL permissions.
func Initialize(ctx context.Context, pool *sql.DB) error {
	if pool == nil {
		return core.ErrInvalid
	}
	tx, err := pool.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := install(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func install(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('astral_core',0))"); err != nil {
		return err
	}
	var exists, legacy bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regnamespace('astral_core') IS NOT NULL,
		EXISTS(SELECT FROM pg_namespace WHERE nspname ~ '^astral_core_[0-9a-f]{48}$')`).Scan(&exists, &legacy); err != nil {
		return err
	}
	if legacy {
		return fmt.Errorf("%w: found pre-release per-namespace PostgreSQL schemas, migrate their contents before initializing shared tables", core.ErrUnsupportedFormat)
	}
	if !exists {
		if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO astral_core.format(schema_version,format_version) VALUES ($1,$2)", schemaVersion, core.FormatVersion); err != nil {
			return err
		}
	} else if err := checkFormat(ctx, tx); err != nil {
		return err
	}
	return nil
}

func checkFormat(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	var version, format int
	if err := db.QueryRowContext(ctx, "SELECT schema_version,format_version FROM astral_core.format").Scan(&version, &format); err != nil {
		return err
	}
	if version != schemaVersion || !core.SupportsFormat(format) {
		return core.ErrUnsupportedFormat
	}
	return nil
}

// Open binds one trusted namespace for the lifetime of a handle. The caller
// must authorize that choice and own the pgx/v5/stdlib database pool.
func Open(ctx context.Context, pool *sql.DB, namespace string) (*Store, error) {
	if pool == nil || strings.TrimSpace(namespace) == "" || !utf8.ValidString(namespace) || strings.IndexByte(namespace, 0) >= 0 {
		return nil, core.ErrInvalid
	}
	if err := checkFormat(ctx, pool); err != nil {
		return nil, err
	}
	key := sha256.Sum256([]byte(namespace))
	return &Store{pool: pool, key: key[:], hexKey: hex.EncodeToString(key[:])}, nil
}

// DeleteNamespace permanently removes all history for a namespace. Stop all
// its users first. The operation is atomic and safe to retry.
func DeleteNamespace(ctx context.Context, pool *sql.DB, namespace string) error {
	s, err := Open(ctx, pool, namespace)
	if err != nil {
		return err
	}
	defer s.Close()
	return s.write(ctx, func(tx scopedTx) error {
		var batch pgx.Batch
		batch.Queue("DELETE FROM astral_core.rollouts WHERE namespace_key=$1", tx.key)
		batch.Queue("DELETE FROM astral_core.payloads WHERE namespace_key=$1", tx.key)
		return tx.finish(ctx, &batch)
	})
}

type scopedTx struct {
	pgx.Tx
	key []byte
}

// Close prevents further operations on this handle without closing the pool.
func (s *Store) Close() error { s.closed.Store(true); return nil }

// Commit is sent with the final writes only after all client validation.
// On any error before confirmation the caller still reconciles by receipt.
func (tx scopedTx) finish(ctx context.Context, b *pgx.Batch) error {
	b.Queue("COMMIT").Exec(func(tag pgconn.CommandTag) error {
		if tag.String() != "COMMIT" {
			return pgx.ErrTxCommitRollback
		}
		return nil
	})
	return tx.SendBatch(ctx, b).Close()
}

// Batch.BeginTx keeps the first snapshot or lock query in the same round
// trip as BEGIN. All queries use fixed, qualified names because pgx can
// prepare them before any statements in the batch have been executed.
func (s *Store) begin(opts pgx.TxOptions) *pgx.Batch {
	b := new(pgx.Batch)
	b.BeginTx(opts)
	b.Queue("SELECT set_config('astral.namespace_key',$1,true)", s.hexKey)
	return b
}

func (s *Store) transaction(ctx context.Context, b *pgx.Batch, fn func(scopedTx) error) error {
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
		result := conn.Conn().SendBatch(ctx, b)
		tx := result.Tx()
		defer func() {
			if conn.Conn().PgConn().TxStatus() != 'I' {
				_ = tx.Rollback(ctx)
			}
		}()
		if err := result.Close(); err != nil {
			return err
		}
		if err := fn(scopedTx{tx, s.key}); err != nil {
			return err
		}
		if conn.Conn().PgConn().TxStatus() == 'I' {
			return nil
		}
		return tx.Commit(ctx)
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

func (s *Store) write(ctx context.Context, fn func(scopedTx) error) error {
	return s.transaction(ctx, s.begin(pgx.TxOptions{IsoLevel: pgx.ReadCommitted}), fn)
}
