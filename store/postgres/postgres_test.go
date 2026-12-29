package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/oines/astral-core"
)

func testPool(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("ASTRAL_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set ASTRAL_TEST_POSTGRES to test with a disposable PostgreSQL database")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := Initialize(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return db
}

func openStore(t *testing.T, db *sql.DB, name string) *Store {
	t.Helper()
	s, err := Open(t.Context(), db, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Close()
		if err := DeleteNamespace(context.Background(), db, name); err != nil {
			t.Error(err)
		}
	})
	return s
}

func initial(id, body string) core.Commit {
	msg := core.User(body)
	return batch(id, 0,
		core.Entry{ID: "created", Kind: core.EntryCreated, Created: &core.CreationRecord{FormatVersion: core.FormatVersion, SessionID: id, RolloutID: id}},
		core.Entry{ID: "config", Kind: core.EntryConfiguration, Configuration: &core.Configuration{Selection: core.ModelSelection{ID: "model"}}},
		core.Entry{ID: "message", Kind: core.EntryMessage, ParentID: "config", Message: &msg})
}

func batch(id string, version uint64, entries ...core.Entry) core.Commit {
	for i := range entries {
		e := &entries[i]
		e.Time = time.Unix(1700000000+int64(version), 0).UTC()
		e.SessionID = id
		e.Version = version + 1
	}
	return core.Commit{ID: fmt.Sprint("c", version), ExpectedVersion: version, Entries: entries}
}

func committed(t *testing.T, s *Store, id string, c core.Commit) core.Receipt {
	t.Helper()
	r, err := s.Commit(t.Context(), id, c)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func verifyBodies(t *testing.T, s *Store, count int) {
	t.Helper()
	var n int
	var balanced bool
	err := s.read(t.Context(), func(tx scopedTx) error {
		return tx.QueryRow(t.Context(), `WITH owners AS (
		SELECT hashes FROM astral_core.entries WHERE namespace_key=$1 UNION ALL SELECT hashes FROM astral_core.sessions WHERE namespace_key=$1
		UNION ALL SELECT hashes FROM astral_core.attempts WHERE namespace_key=$1
	), totals AS (SELECT unnest(hashes) AS hash,count(*) AS n FROM owners GROUP BY 1),
	live AS (SELECT hash,refs FROM astral_core.payloads WHERE namespace_key=$1)
	SELECT count(*),NOT EXISTS(SELECT FROM totals FULL JOIN live USING(hash) WHERE n IS DISTINCT FROM refs)
	FROM live`, tx.key).Scan(&n, &balanced)
	})
	if err != nil || !balanced || n != count {
		t.Fatalf("body count=%d want %d, balanced=%v: %v", n, count, balanced, err)
	}
}

func TestNamespaceAndPoolOwnership(t *testing.T) {
	db := testPool(t)
	db.SetMaxOpenConns(1)
	ctx := t.Context()
	var before, after string
	if err := db.QueryRow("SHOW search_path").Scan(&before); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir() + strings.Repeat("山", 80)
	names := []string{root + `';"A`, root + `';"B`}
	stores := []*Store{openStore(t, db, names[0]), openStore(t, db, names[1])}
	for i, s := range stores {
		committed(t, s, "same", initial("same", names[i]))
	}
	for i := range 12 {
		index := i % 2
		s := stores[index]
		rec, err := s.Get(ctx, "same", "message")
		if err != nil || rec.Entry.Message.Content[0].Text != names[index] {
			t.Fatalf("namespace changed under pool reuse: %v", err)
		}
	}
	if err := stores[0].DeleteSession(ctx, "same"); err != nil {
		t.Fatal(err)
	}
	if err := stores[0].Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := stores[0].LoadState(ctx, "same"); !errors.Is(err, core.ErrClosed) {
		t.Fatalf("closed handle: %v", err)
	}
	reopened := openStore(t, db, names[1])
	if _, err := reopened.LoadState(ctx, "same"); err != nil {
		t.Fatal("sibling lost state", err)
	}
	if err := db.QueryRow("SHOW search_path").Scan(&after); err != nil || after != before {
		t.Fatalf("path before=%q after=%q: %v", before, after, err)
	}
	// Never publish a format change into the shared test installation.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("UPDATE astral_core.format SET schema_version=99"); err != nil {
		t.Fatal(err)
	}
	if err := checkFormat(ctx, tx); !errors.Is(err, core.ErrUnsupportedFormat) {
		t.Fatalf("unrecognized database accepted: %v", err)
	}
	if _, err := Open(ctx, db, ""); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("empty namespace: %v", err)
	}
}

func TestConcurrentCommitsAndIdempotentReceipts(t *testing.T) {
	db := testPool(t)
	ctx := t.Context()
	ns := t.TempDir()
	st := openStore(t, db, ns)
	const workers = 8
	var wg sync.WaitGroup
	failures := make(chan error, workers)
	for range workers {
		wg.Go(func() {
			s, err := Open(ctx, db, ns)
			if err == nil {
				defer s.Close()
				_, err = s.Commit(ctx, "s", initial("s", "base"))
			}
			failures <- err
		})
	}
	wg.Wait()
	for range workers {
		if err := <-failures; err != nil {
			t.Fatal("concurrent initial commit", err)
		}
	}
	for i := range workers {
		wg.Go(func() {
			msg := core.User(fmt.Sprint("writer", i))
			c := batch("s", 1, core.Entry{ID: "choice", Kind: core.EntryMessage, ParentID: "message", Message: &msg})
			c.ID = fmt.Sprintf("claim-%d", i)
			_, err := st.Commit(ctx, "s", c)
			failures <- err
		})
	}
	wg.Wait()
	var successes int
	for range workers {
		if err := <-failures; err == nil {
			successes++
		} else if !errors.Is(err, core.ErrConflict) {
			t.Fatal(err)
		}
	}
	if successes != 1 {
		t.Fatalf("CAS accepted %d writers", successes)
	}
}

func TestPayloadLastReferenceRacesNewWriter(t *testing.T) {
	db := testPool(t)
	ctx := t.Context()
	ns := t.TempDir()
	first, second := openStore(t, db, ns), openStore(t, db, ns)
	body := strings.Repeat("共享-data", 600)
	committed(t, first, "s0", initial("s0", body))
	for i := range 32 {
		prev, next := fmt.Sprint("s", i), fmt.Sprint("s", i+1)
		start := make(chan struct{})
		result := make(chan error, 2)
		go func() { <-start; result <- first.DeleteSession(ctx, prev) }()
		go func() { <-start; _, err := second.Commit(ctx, next, initial(next, body)); result <- err }()
		close(start)
		for range 2 {
			if err := <-result; err != nil {
				t.Fatal(err)
			}
		}
		got, err := first.Get(ctx, next, "message")
		if err != nil || got.Entry.Message.Content[0].Text != body {
			t.Fatal("missing live payload", err)
		}
		verifyBodies(t, first, 1)
	}
	if err := first.DeleteSession(ctx, "s32"); err != nil {
		t.Fatal(err)
	}
	verifyBodies(t, first, 0)
}

func TestPayloadOwnershipAndFailedPublication(t *testing.T) {
	db := testPool(t)
	s := openStore(t, db, t.TempDir())
	ctx := t.Context()
	body := strings.Repeat("内容🪐", 1000)
	committed(t, s, "s", initial("s", body))
	m := core.User(body)
	m.Content = append(m.Content, core.Text(body)...)
	committed(t, s, "s", batch("s", 1, core.Entry{ID: "other", ParentID: "message", Kind: core.EntryMessage, Message: &m}))
	verifyBodies(t, s, 1)
	r, n, err := s.GetSized(ctx, "s", "other")
	raw, _ := json.Marshal(r.Entry)
	if err != nil || n != len(raw) || !reflect.DeepEqual(r.Entry.Message, &m) {
		t.Fatalf("hydration size %d want %d: %v", n, len(raw), err)
	}
	if _, err = s.Scan(ctx, "s", core.Query{PathHead: "other", MaxBytes: 1000}); !errors.Is(err, core.ErrBudget) {
		t.Fatalf("packed size used for paging: %v", err)
	}
	// Insert a new large body, then fail the entries batch on a duplicate
	// identity. No owner, receipt or checkpoint may survive the rollback.
	bad := core.User(strings.Repeat("rollback", 2048))
	_, err = s.Commit(ctx, "s", batch("s", 2, core.Entry{ID: "message", ParentID: "other", Kind: core.EntryMessage, Message: &bad}))
	if !errors.Is(err, core.ErrCorrupt) {
		t.Fatalf("duplicate entry accepted: %v", err)
	}
	if _, err = s.LookupCommit(ctx, "s", "c2"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("rollback left receipt: %v", err)
	}
	verifyBodies(t, s, 1)
	req := core.ForkRequest{SourceID: "s", SourceRolloutID: "s", TargetID: "clone", HeadID: "other", Mode: core.ForkDetached}
	child, err := s.Fork(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.DeleteSession(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	verifyBodies(t, s, 1)
	again, err := s.Fork(ctx, req)
	if err != nil || !reflect.DeepEqual(child, again) {
		t.Fatal("retry lost detached copy", err)
	}
	clone, err := s.Get(ctx, child.RolloutID, "other")
	if err != nil || !reflect.DeepEqual(clone, r) {
		t.Fatal("detached record depends on deleted parent", err)
	}
	if err = s.DeleteSession(ctx, "clone"); err != nil {
		t.Fatal(err)
	}
	verifyBodies(t, s, 0)
}

func TestPendingPageAndInputRevision(t *testing.T) {
	s := openStore(t, testPool(t), t.TempDir())
	ctx := t.Context()
	committed(t, s, "s", initial("s", "parent"))
	msg := core.User(strings.Repeat("large", 1200))
	input := core.InputRecord{Kind: core.InputSteer, Digest: strings.Repeat("a", 64), Message: &msg}
	a, b := input, input
	a.ID, b.ID = "a", "b"
	committed(t, s, "s", batch("s", 1, core.Entry{ID: "q1", Kind: core.EntryInputQueued, Input: &a}, core.Entry{ID: "q2", Kind: core.EntryInputQueued, Input: &b}))
	original, err := s.LookupInput(ctx, "s", "a")
	if err != nil {
		t.Fatal(err)
	}
	edited := core.User("edited")
	change := a
	change.Message = &edited
	committed(t, s, "s", batch("s", 2, core.Entry{ID: "clear", Kind: core.EntryInputCleared, Input: &a}, core.Entry{ID: "rev", Kind: core.EntryInputRequeued, Input: &change}))
	first, err := s.Pending(ctx, "s", core.PendingQuery{Limit: 1})
	if err != nil || len(first.Records) != 1 || first.Records[0].Entry.ID != "q2" || first.Next == "" {
		t.Fatal("wrong queue order", err)
	}
	next, err := s.Pending(ctx, "s", core.PendingQuery{Cursor: first.Next, InputKind: core.InputSteer})
	if err != nil || len(next.Records) != 1 || next.Records[0].Entry.ID != "rev" || next.Next != "" {
		t.Fatal("wrong queue page", err)
	}
	got, err := s.LookupInput(ctx, "s", "a")
	if err != nil || !got.AcceptedAt.Equal(original.AcceptedAt) || got.Digest != original.Digest || !reflect.DeepEqual(got.Message, &edited) {
		t.Fatal("receipt did not follow revision", err)
	}
	verifyBodies(t, s, 1)
	if err = s.write(ctx, func(tx scopedTx) error {
		_, err := tx.Exec(ctx, "DELETE FROM astral_core.payloads WHERE namespace_key=$1", tx.key)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.LookupInput(ctx, "s", "b"); !errors.Is(err, core.ErrCorrupt) {
		t.Fatal("missing bytes silently accepted", err)
	}
}
