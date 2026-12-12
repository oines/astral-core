package integration_test

import (
	"context"
	"errors"
	"testing"
	"time"

	core "github.com/oines/astral-core"
	"github.com/oines/astral-core/store/memory"
)

func TestIdleTimeoutAllowsLongActiveStreamAndCancelsStalledStream(t *testing.T) {
	t.Run("active stream outlives idle timeout", func(t *testing.T) {
		m := model(func(ctx context.Context, _ int, _ core.Request, emit func(core.ModelEvent)) (core.Reply, error) {
			idx := 0
			for i := 0; i < 8; i++ {
				select {
				case <-ctx.Done():
					return core.Reply{}, ctx.Err()
				case <-time.After(25 * time.Millisecond):
					emit(core.ModelEvent{Type: "text_delta", ContentIndex: &idx, Text: "chunk"})
				}
			}
			return answer("streamed past idle limit"), nil
		})
		c := testConfig(m, memory.New())
		c.Retry = core.RetryPolicy{MaxAttempts: 1, RequestTimeout: 3 * time.Second, IdleTimeout: 100 * time.Millisecond}
		s := newSession(t, newSessions(t, c), core.SessionOptions{})
		result, err := wait(t, start(t, s, "go"))
		if err != nil || result.Status != "completed" {
			t.Fatalf("active stream failed: status=%s err=%v", result.Status, err)
		}
		if len(m.observed()) != 1 {
			t.Fatalf("attempt count=%d want 1", len(m.observed()))
		}
	})

	t.Run("mid-stream stall triggers idle timeout and retries", func(t *testing.T) {
		started := time.Now()
		var firstCtxErr error
		m := model(func(ctx context.Context, n int, _ core.Request, emit func(core.ModelEvent)) (core.Reply, error) {
			if n == 2 {
				return answer("recovered"), nil
			}
			idx := 0
			// Stay active past one idle window, then stall.
			for i := 0; i < 4; i++ {
				select {
				case <-ctx.Done():
					firstCtxErr = ctx.Err()
					return core.Reply{}, ctx.Err()
				case <-time.After(15 * time.Millisecond):
					emit(core.ModelEvent{Type: "text_delta", ContentIndex: &idx, Text: "part"})
				}
			}
			<-ctx.Done()
			firstCtxErr = ctx.Err()
			return core.Reply{}, ctx.Err()
		})
		c := testConfig(m, memory.New())
		c.Retry = core.RetryPolicy{MaxAttempts: 2, RequestTimeout: 5 * time.Second, IdleTimeout: 50 * time.Millisecond, InitialBackoff: time.Millisecond}
		s := newSession(t, newSessions(t, c), core.SessionOptions{})
		result, err := wait(t, start(t, s, "go"))
		if err != nil || result.Status != "completed" {
			t.Fatalf("expected recovery after idle timeout: status=%s err=%v", result.Status, err)
		}
		if len(m.observed()) != 2 {
			t.Fatalf("attempt count=%d want 2", len(m.observed()))
		}
		if !errors.Is(firstCtxErr, context.DeadlineExceeded) {
			t.Fatalf("provider saw ctx.Err()=%v want context.DeadlineExceeded", firstCtxErr)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("stalled stream waited for total RequestTimeout (%v) instead of IdleTimeout", elapsed)
		}
	})

	t.Run("total request timeout still caps endlessly active stream", func(t *testing.T) {
		started := time.Now()
		m := model(func(ctx context.Context, _ int, _ core.Request, emit func(core.ModelEvent)) (core.Reply, error) {
			idx := 0
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return core.Reply{}, ctx.Err()
				case <-ticker.C:
					emit(core.ModelEvent{Type: "text_delta", ContentIndex: &idx, Text: "x"})
				}
			}
		})
		c := testConfig(m, memory.New())
		c.Retry = core.RetryPolicy{MaxAttempts: 1, RequestTimeout: 120 * time.Millisecond, IdleTimeout: 40 * time.Millisecond}
		s := newSession(t, newSessions(t, c), core.SessionOptions{})
		result, err := wait(t, start(t, s, "go"))
		var classified *core.ModelError
		if result.Status != "failed" || !errors.As(err, &classified) || classified.Code != "request_timeout" || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected request_timeout: status=%s err=%v", result.Status, err)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("request exceeded total ceiling too far: %v", elapsed)
		}
	})

	t.Run("idle timeout normalizes provider FinishCancelled into retryable timeout", func(t *testing.T) {
		m := model(func(ctx context.Context, n int, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
			if n == 2 {
				return answer("ok after retry"), nil
			}
			<-ctx.Done()
			reply := answer("partial")
			reply.Message.FinishReason = core.FinishCancelled
			return reply, ctx.Err()
		})
		c := testConfig(m, memory.New())
		c.Retry = core.RetryPolicy{MaxAttempts: 2, RequestTimeout: 5 * time.Second, IdleTimeout: 30 * time.Millisecond, InitialBackoff: time.Millisecond}
		s := newSession(t, newSessions(t, c), core.SessionOptions{})
		result, err := wait(t, start(t, s, "go"))
		if err != nil || result.Status != "completed" || len(m.observed()) != 2 {
			t.Fatalf("timeout with FinishCancelled did not retry cleanly: status=%s attempts=%d err=%v", result.Status, len(m.observed()), err)
		}
	})

	t.Run("parent cancel overrides idle timeout without retry", func(t *testing.T) {
		started := make(chan struct{})
		m := model(func(ctx context.Context, _ int, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
			close(started)
			<-ctx.Done()
			return core.Reply{}, ctx.Err()
		})
		c := testConfig(m, memory.New())
		c.Retry = core.RetryPolicy{MaxAttempts: 3, RequestTimeout: 5 * time.Second, IdleTimeout: 2 * time.Second}
		s := newSession(t, newSessions(t, c), core.SessionOptions{})
		run := start(t, s, "go")
		<-started
		run.Cancel()
		result, err := wait(t, run)
		if result.Status != "cancelled" || !errors.Is(err, context.Canceled) || len(m.observed()) != 1 {
			t.Fatalf("cancel semantics broken: status=%s attempts=%d err=%v", result.Status, len(m.observed()), err)
		}
	})

	t.Run("compaction stream honors idle timeout keepalive and stall detection", func(t *testing.T) {
		seed := model(func(context.Context, int, core.Request, func(core.ModelEvent)) (core.Reply, error) {
			return answer("seeded"), nil
		})
		summary := model(func(ctx context.Context, n int, _ core.Request, emit func(core.ModelEvent)) (core.Reply, error) {
			if n == 1 {
				<-ctx.Done()
				return core.Reply{}, ctx.Err()
			}
			idx := 0
			for i := 0; i < 6; i++ {
				select {
				case <-ctx.Done():
					return core.Reply{}, ctx.Err()
				case <-time.After(25 * time.Millisecond):
					emit(core.ModelEvent{Type: "text_delta", ContentIndex: &idx, Text: "s"})
				}
			}
			return answer("compacted summary"), nil
		})
		summary.spec.ID = "summary"
		c := testConfig(seed, memory.New())
		c.Retry = core.RetryPolicy{MaxAttempts: 2, RequestTimeout: 5 * time.Second, IdleTimeout: 80 * time.Millisecond, InitialBackoff: time.Millisecond}
		c.Compaction = core.CompactionPolicy{ModelID: "summary", KeepRecentTokens: 1}
		c.ResolveModel = func(_ context.Context, selection core.ModelSelection) (core.ResolvedModel, error) {
			return core.ResolvedModel{Model: summary, Options: selection.Options}, nil
		}
		s := newSession(t, newSessions(t, c), core.SessionOptions{})
		waitOK(t, start(t, s, "seed"))
		if _, err := s.Compact(context.Background(), ""); err != nil {
			t.Fatalf("compaction failed: %v", err)
		}
		if len(summary.observed()) != 2 {
			t.Fatalf("summary attempt count=%d want 2", len(summary.observed()))
		}
	})

	t.Run("negative idle timeout is rejected", func(t *testing.T) {
		c := testConfig(model(func(context.Context, int, core.Request, func(core.ModelEvent)) (core.Reply, error) {
			return answer("ok"), nil
		}), memory.New())
		c.Retry = core.RetryPolicy{IdleTimeout: -time.Second}
		if _, err := core.NewSession(context.Background(), c, core.SessionOptions{}); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("negative IdleTimeout err=%v want ErrInvalid", err)
		}
	})
}
