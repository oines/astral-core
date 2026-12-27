package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	core "github.com/oines/astral-core"
)

// Exercise RLS through a separate, non-owning role even if the test cluster
// was installed by a superuser. The PG17 CI service supplies role management.
func runtimePool(t *testing.T) *sql.DB {
	t.Helper()
	admin := testPool(t)
	var super bool
	if err := admin.QueryRow("SELECT rolsuper FROM pg_roles WHERE rolname=current_user").Scan(&super); err != nil {
		t.Fatal(err)
	}
	if !super {
		t.Skip("requires role administration in the disposable test database")
	}
	role := "astral_test_" + strings.ToLower(rand.Text())
	if _, err := admin.Exec("CREATE ROLE " + role + " NOLOGIN NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("REVOKE ALL ON ALL TABLES IN SCHEMA astral_core FROM " + role + "; REVOKE USAGE ON SCHEMA astral_core FROM " + role + "; DROP ROLE " + role); err != nil {
			t.Error(err)
		}
	})
	if _, err := admin.Exec("GRANT USAGE ON SCHEMA astral_core TO " + role + "; GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA astral_core TO " + role + "; REVOKE INSERT,UPDATE,DELETE ON astral_core.format FROM " + role); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(os.Getenv("ASTRAL_TEST_POSTGRES"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams["role"] = role
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	var current string
	if err := db.QueryRow("SELECT current_user").Scan(&current); err != nil || current != role {
		t.Fatalf("runtime user %q: %v", current, err)
	}
	return db
}

func TestSharedTablesWithRuntimeRole(t *testing.T) {
	db := runtimePool(t)
	ctx := t.Context()
	ns := t.TempDir()
	a, b := openStore(t, db, ns), openStore(t, db, ns+"b")
	body := strings.Repeat("same large body", 1024)
	for _, s := range []*Store{a, b} {
		committed(t, s, "same", initial("same", body))
		for i, mode := range []core.ForkMode{core.ForkShared, core.ForkDetached} {
			if _, err := s.Fork(ctx, core.ForkRequest{Mode: mode, SourceRolloutID: "same", SourceID: "same", TargetID: fmt.Sprint("child", i), HeadID: "message"}); err != nil {
				t.Fatal(err)
			}
		}
		verifyBodies(t, s, 1)
	}
	// Deliberately omit WHERE on one query. The policy must still limit it
	// to this namespace, then deny all unbound reads through the same pool.
	if err := a.read(ctx, func(tx scopedTx) error {
		var n int
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM astral_core.sessions").Scan(&n); err != nil {
			return err
		}
		if n != 3 {
			return fmt.Errorf("unscoped query saw %d sessions", n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	err := a.write(ctx, func(tx scopedTx) error {
		_, err := tx.Exec(ctx, "INSERT INTO astral_core.rollouts(namespace_key,id,seq) VALUES($1,'forbidden',1)", b.key)
		return err
	})
	var dbErr *pgconn.PgError
	if !errors.As(err, &dbErr) || dbErr.Code != "42501" {
		t.Fatalf("wrong-scope write: %v", err)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM astral_core.sessions").Scan(&n); err != nil || n != 0 {
		t.Fatalf("namespace leaked through the pool: %d %v", n, err)
	}
	if _, err := a.DeleteBranch(ctx, core.BranchDeleteRequest{SessionID: "child0"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := DeleteNamespace(ctx, db, ns); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := openStore(t, db, ns).LoadState(ctx, "same"); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("removed namespace visible", err)
	}
	metadata, err := b.ReadSessionMetadata(ctx, []string{"same", "child0", "child1"})
	if err != nil || len(metadata) != 3 {
		t.Fatalf("missing peers: %v %v", metadata, err)
	}
	for id, m := range metadata {
		if m.Err != nil || m.HeadID != "message" || m.Selection.ID != "model" {
			t.Fatalf("%s: %+v", id, m)
		}
	}
	verifyBodies(t, b, 1)
}

func TestSessionMetadataStaysNarrowAndIsolatesBadRows(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, testPool(t), t.TempDir())
	c := initial("s", strings.Repeat("large image", 5000))
	config := c.Entries[1].Configuration
	config.SystemPrompt = strings.Repeat("system", 8192)
	config.Selection.Options.ProviderOptions = map[string]json.RawMessage{"vendor": json.RawMessage(`{"value":"` + strings.Repeat("1", 8192) + `"}`)}
	c.Entries[2].Time = time.Unix(1700000001, 123456789).UTC()
	committed(t, s, "s", c)
	failure := &core.RunRecord{ID: "run", Status: "failed", Error: strings.Repeat("failure ", 2000)}
	committed(t, s, "s", batch("s", 1, core.Entry{ID: "failed", Kind: core.EntryRun, Run: failure}))
	committed(t, s, "healthy", initial("healthy", "ok"))
	verifyBodies(t, s, 4)

	// No context or prompt fetch is needed. Removing those bytes makes
	// the corresponding full-record reads fail, without breaking metadata.
	removeBody := func(data string) {
		t.Helper()
		if err := s.write(ctx, func(tx scopedTx) error {
			tag, err := tx.Exec(ctx, "DELETE FROM astral_core.payloads WHERE namespace_key=$1 AND data=$2", tx.key, []byte(data))
			if err == nil && tag.RowsAffected() != 1 {
				return fmt.Errorf("removed %d payloads", tag.RowsAffected())
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	removeBody(config.SystemPrompt)
	removeBody(c.Entries[2].Message.Content[0].Text)
	if _, err := s.Get(ctx, "s", "message"); !errors.Is(err, core.ErrCorrupt) {
		t.Fatal(err)
	}
	read := func() core.SessionMetadata {
		t.Helper()
		all, err := s.ReadSessionMetadata(ctx, []string{"s", "s", "missing", "healthy"})
		if err != nil || len(all) != 2 || all["healthy"].Err != nil || all["healthy"].Selection.ID != "model" {
			t.Fatalf("metadata: %+v %v", all, err)
		}
		return all["s"]
	}
	m := read()
	if m.Err != nil || m.RolloutID != "s" || m.Version != 2 || m.HeadID != "message" || m.ConfigurationID != "config" || !m.HeadTime.Equal(c.Entries[2].Time) || !reflect.DeepEqual(m.Selection, config.Selection) || !reflect.DeepEqual(m.LastRun, failure) {
		t.Fatalf("metadata mismatch: %v", m.Err)
	}
	removeBody(failure.Error)
	if m := read(); !errors.Is(m.Err, core.ErrCorrupt) {
		t.Fatalf("missing reference: %v", m.Err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.ReadSessionMetadata(cancelled, []string{"s"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestLegacySchemasBlockInstallation(t *testing.T) {
	db := testPool(t)
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "CREATE SCHEMA astral_core_"+strings.Repeat("a", 48)); err != nil {
		t.Fatal(err)
	}
	if err := install(ctx, tx); !errors.Is(err, core.ErrUnsupportedFormat) {
		t.Fatal("pre-release data was ignored", err)
	}
}

func (s *Store) read(ctx context.Context, fn func(scopedTx) error) error {
	return s.transaction(ctx, s.begin(pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}), fn)
}

// Close the test socket immediately after the writes containing this body.
// The backend may or may not have seen COMMIT. Replaying the identical
// commit must converge to exactly one durable receipt in either case.
type cutWire struct {
	net.Conn
	armed *atomic.Bool
}

const cutMarker = "lost-publication-ack-test-body"

func (w cutWire) Write(b []byte) (int, error) {
	n, err := w.Conn.Write(b)
	if bytes.Contains(b[:n], []byte(cutMarker)) && w.armed.CompareAndSwap(true, false) {
		_ = w.Conn.Close()
	}
	return n, err
}

func TestInterruptedBatchReleasesPoolAndReplaysReceipt(t *testing.T) {
	admin := testPool(t)
	cfg, err := pgx.ParseConfig(os.Getenv("ASTRAL_TEST_POSTGRES"))
	if err != nil {
		t.Fatal(err)
	}
	dial := cfg.DialFunc
	var armed atomic.Bool
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return cutWire{c, &armed}, nil
	}
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	ctx := t.Context()
	s, peer := openStore(t, db, t.TempDir()), openStore(t, db, t.TempDir())
	committed(t, s, "same", initial("same", "start"))
	committed(t, peer, "same", initial("same", "other"))
	message := core.User(cutMarker)
	next := batch("same", 1, core.Entry{ID: "appended", Kind: core.EntryMessage, ParentID: "message", Message: &message})

	// Hold the rollout lock until the client's initial BEGIN/lock batch
	// times out. A reused connection must never see an abandoned transaction.
	tx, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SELECT set_config('astral.namespace_key',$1,true)", s.hexKey); err != nil {
		t.Fatal(err)
	}
	var seq int64
	if err = tx.QueryRowContext(ctx, "SELECT seq FROM astral_core.rollouts WHERE namespace_key=$1 AND id='same' FOR UPDATE", s.key).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	_, err = s.Commit(short, "same", next)
	cancel()
	if err == nil || short.Err() != context.DeadlineExceeded {
		t.Fatalf("lock timeout: %v", err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupCommit(ctx, "same", next.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("timed out commit survived: %v", err)
	}

	// The TCP fixture uses sslmode=disable or a private Unix socket. Do
	// not downgrade a caller's encrypted connection to inspect a marker.
	if cfg.TLSConfig != nil {
		t.Skip("response-loss fixture needs a plaintext disposable test socket")
	}
	armed.Store(true)
	if _, err := s.Commit(ctx, "same", next); err == nil || armed.Load() {
		t.Fatalf("expected response loss: %v", err)
	}
	if state, err := peer.LoadState(ctx, "same"); err != nil || state.Version != 1 {
		t.Fatalf("peer state %d: %v", state.Version, err)
	}
	a := committed(t, s, "same", next)
	b := committed(t, s, "same", next)
	if a != b || a.Version != 2 {
		t.Fatalf("divergent receipts: %+v %+v", a, b)
	}
}
