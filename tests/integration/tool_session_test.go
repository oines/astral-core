package integration_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	core "github.com/oines/astral-core"
	"github.com/oines/astral-core/store/memory"
)

func TestToolSessionIsScopedAndExplicit(t *testing.T) {
	ctx := context.Background()
	if _, ok := core.ToolSessionFromContext(ctx); ok {
		t.Fatal("tool handle outside Execute")
	}
	var view core.ToolSession
	m := model(func(_ context.Context, n int, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
		if n == 1 || n == 5 {
			return calls(call("defer", "defer", `{"value":"later"}`)), nil
		}
		return answer("done"), nil
	})
	cfg := testConfig(m, memory.New())
	cfg.Tools = []core.Tool{tool("defer", func(ctx context.Context, inv core.Invocation, _ func(core.ToolProgress)) (core.ToolExecution, error) {
		var ok bool
		view, ok = core.ToolSessionFromContext(ctx)
		if !ok {
			t.Error("missing tool session")
		}
		if _, raw := view.(*core.Session); raw {
			t.Error("tool can access the entire Session")
		}
		return core.ToolExecution{Result: &core.ToolResult{Content: core.Text("queued")}}, nil
	})}
	s := newSession(t, newSessions(t, cfg), core.SessionOptions{})
	waitOK(t, start(t, s, "start"))
	if _, err := view.InjectContext(ctx, core.Input{ID: "notice", Contexts: []core.Message{core.User("passive fact")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := view.FollowUp(ctx, core.Input{ID: "later", Message: core.User("second job")}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if r, err := view.Steer(ctx, core.Input{ID: "now", Message: core.User("first job")}); err != nil || r.State != core.InputPending {
			t.Fatalf("bad receipt: %v, %v", r, err)
		}
	}
	if s.Snapshot().Running || len(m.observed()) != 2 {
		t.Fatal("posting input implicitly activated the Session")
	}
	run, err := view.Continue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	waitOK(t, run)
	requests := m.observed()
	if len(requests) != 4 || !strings.Contains(requestText(requests[2]), "passive fact") || strings.Count(requestText(requests[2]), "first job") != 1 || strings.Contains(requestText(requests[2]), "second job") || strings.Count(requestText(requests[3]), "second job") != 1 {
		t.Fatal("bad ordering or duplicate delivery")
	}
	if _, err := view.Continue(ctx); !errors.Is(err, core.ErrNotContinuable) {
		t.Fatalf("continued idle session: %v", err)
	}
	old := view
	s.Cancel()
	if _, err := old.Steer(ctx, core.Input{ID: "late", Message: core.User("late")}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled handle accepted input: %v", err)
	}
	waitOK(t, start(t, s, "new work"))
	if _, err := old.Continue(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("stale handle was reactivated")
	}
	if _, err := view.InjectContext(ctx, core.Input{ID: "new", Contexts: []core.Message{core.User("fresh")}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := view.Continue(ctx); !errors.Is(err, core.ErrClosed) {
		t.Fatalf("closed Session: %v", err)
	}
}

func TestToolSessionContinueDuringMaintenance(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	var view core.ToolSession
	m := model(func(ctx context.Context, n int, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
		switch n {
		case 1:
			return calls(call("later", "later", `{"value":"work"}`)), nil
		case 3:
			close(entered)
			select {
			case <-ctx.Done():
				return core.Reply{}, ctx.Err()
			case <-release:
			}
			return answer("summary"), nil
		default:
			return answer("end"), nil
		}
	})
	cfg := testConfig(m, memory.New())
	cfg.Compaction = core.CompactionPolicy{KeepRecentTokens: 1}
	cfg.Tools = []core.Tool{tool("later", func(ctx context.Context, _ core.Invocation, _ func(core.ToolProgress)) (core.ToolExecution, error) {
		view, _ = core.ToolSessionFromContext(ctx)
		return core.ToolExecution{Result: &core.ToolResult{Content: core.Text("started")}}, nil
	})}
	s := newSession(t, newSessions(t, cfg), core.SessionOptions{})
	waitOK(t, start(t, s, strings.Repeat("history ", 200)))
	compacted := make(chan error, 1)
	go func() { _, err := s.Compact(ctx, ""); compacted <- err }()
	select {
	case <-entered:
	case err := <-compacted:
		t.Fatalf("expected blocked compaction: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := view.Steer(ctx, core.Input{ID: "notify", Message: core.User("notification")}); err != nil {
		t.Fatal(err)
	}
	// A continuation waiting for the maintenance boundary remains cancellable.
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	if _, err := view.Continue(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unexpected blocked result: %v", err)
	}
	go func() { time.Sleep(10 * time.Millisecond); close(release) }()
	r, err := view.Continue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	waitOK(t, r)
	if err := <-compacted; err != nil {
		t.Fatal(err)
	}
	if reqs := m.observed(); len(reqs) != 4 || !strings.Contains(requestText(reqs[3]), "notification") {
		t.Fatal("stranded input")
	}
}
