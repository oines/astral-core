package integration_test

import (
	"context"
	"database/sql"
	"os"
	"sync/atomic"
	"testing"

	core "github.com/oines/astral-core"
	"github.com/oines/astral-core/store/postgres"
)

// The temporary directory doubles as a unique namespace shared with crash
// workers. Reopening creates a new pool; only the parent test runs cleanup.
func postgresStore(t *testing.T, namespace string) *postgres.Store {
	t.Helper()
	dsn := os.Getenv("ASTRAL_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set ASTRAL_TEST_POSTGRES to run the PostgreSQL contracts")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := postgres.Initialize(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	st, err := postgres.Open(t.Context(), db, namespace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		st.Close()
		if err := postgres.DeleteNamespace(context.Background(), db, namespace); err != nil {
			t.Error(err)
		}
	})
	return st
}

func durableBackends() []string {
	names := []string{"sqlite"}
	if os.Getenv("ASTRAL_TEST_POSTGRES") != "" {
		names = append(names, "postgres")
	}
	return names
}

// Check the optional list projection against an active approval and then a
// terminal run. Both reads use the same committed history as OpenSession.
func TestPostgresApprovalMetadata(t *testing.T) {
	store := postgresStore(t, t.TempDir())
	var executed atomic.Int32
	c := testConfig(model(func(_ context.Context, n int, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
		if n == 1 {
			return calls(call("change", "echo", `{"value":"ok"}`)), nil
		}
		return answer("done"), nil
	}), store)
	c.Tools = []core.Tool{echoTool(&executed)}
	c.BeforeToolCall = func(ctx context.Context, inv core.ToolContext) (core.ToolDecision, error) {
		decision, err := inv.AwaitApproval(ctx, core.ApprovalRequest{Prompt: "Allow action?"})
		return core.ToolDecision{Block: !decision.Approved}, err
	}
	s := newSession(t, newSessions(t, c), core.SessionOptions{ID: "approved"})
	sub := s.Subscribe(128)
	defer sub.Close()
	run := start(t, s, "go")
	id := waitApproval(t, sub)
	check := func(pending bool) {
		t.Helper()
		m, err := store.ReadSessionMetadata(t.Context(), []string{s.ID()})
		if err != nil || m[s.ID()].Err != nil || m[s.ID()].HasPendingApproval != pending || m[s.ID()].HasUnresolved {
			t.Fatalf("approval metadata: %+v, %v", m, err)
		}
	}
	check(true)
	if err := s.DecideApproval(t.Context(), id, core.ApprovalDecision{Approved: true}); err != nil {
		t.Fatal(err)
	}
	waitOK(t, run)
	check(false)
	if executed.Load() != 1 {
		t.Fatal("unexpected tool count", executed.Load())
	}
}
