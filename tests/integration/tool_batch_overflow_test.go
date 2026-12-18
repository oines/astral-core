package integration_test

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/oines/astral-core"
	"github.com/oines/astral-core/store/memory"
)

func batchPressureConfig(st core.Store, size int) (core.Config, *testModel) {
	m := model(func(_ context.Context, n int, req core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
		if req.SystemPrompt == "summarize" {
			return answer("Earlier observations."), nil
		}
		if n == 1 {
			return calls(call("a", "read", `{"value":"1"}`), call("b", "read", `{"value":"2"}`), call("c", "read", `{"value":"3"}`)), nil
		}
		return answer("done"), nil
	})
	m.estimator = contentEstimate
	m.spec.ContextWindow = 6000
	m.spec.MaxOutputTokens = 100
	cfg := testConfig(m, st)
	cfg.Compaction = core.CompactionPolicy{SystemPrompt: "summarize", KeepRecentTokens: 1, ReserveTokens: 100, OutputTokens: 100}
	cfg.Tools = []core.Tool{tool("read", func(_ context.Context, inv core.Invocation, _ func(core.ToolProgress)) (core.ToolExecution, error) {
		r := &core.ToolResult{Artifact: "artifact://" + inv.Call.ID, Content: core.Text(strings.Repeat(inv.Call.ID, size))}
		if inv.Call.ID == "c" {
			r.Content, r.IsError, r.Outcome = core.Text("small error"), true, core.OutcomeFailed
		}
		return core.ToolExecution{Result: r}, nil
	})}
	return cfg, m
}

func TestParallelBatchOutputOmissionSurvivesReplay(t *testing.T) {
	eachStore(t, func(t *testing.T, st core.Store) {
		ctx := context.Background()
		cfg, m := batchPressureConfig(st, 3200)
		const notice = "Use this host's archive to retrieve specific passages."
		cfg.Compaction.ToolBatchOverflowNotice = notice
		var recollected atomic.Int32
		cfg.CollectContext = func(_ context.Context, b core.ContextBoundary) ([]core.Message, error) {
			if b.Reason == "after_compact" {
				recollected.Add(1)
			}
			return nil, nil
		}
		s := newSession(t, newSessions(t, cfg), core.SessionOptions{})
		waitOK(t, start(t, s, "Read three files."))
		sent := m.observed()
		if len(sent) != 3 || sent[1].SystemPrompt != "summarize" || recollected.Load() != 1 {
			t.Fatalf("unexpected model or host retry: requests=%d recollections=%d", len(sent), recollected.Load())
		}
		var tools []core.Message
		for _, msg := range sent[2].Messages {
			if msg.Role == core.RoleTool {
				tools = append(tools, msg)
			}
		}
		if len(tools) != 3 || strings.Count(requestText(sent[2]), notice) != 1 {
			t.Fatalf("wrong tool batch: %+v", tools)
		}
		for i, id := range []string{"a", "b", "c"} {
			msg := tools[i]
			status := "succeeded"
			if id == "c" {
				status = "failed"
			}
			if !msg.IsError || msg.ToolCallID != id || msg.Name != "read" || len(msg.Content) != 1 || !strings.Contains(msg.Content[0].Text, status) || !strings.Contains(msg.Content[0].Text, "artifact://"+id) || len(msg.Content[0].Text) > 200 || strings.Contains(msg.Content[0].Text, "small error") {
				t.Fatalf("missing outcome, identity, or artifact: %+v", msg)
			}
		}
		var assistant, attempt, pre, post string
		for _, e := range entries(s) {
			switch e.Kind {
			case core.EntryMessage:
				if len(e.Message.ToolCalls()) != 0 {
					assistant = e.ID
				}
				if e.Generation != nil {
					attempt = e.Generation.AttemptID
				}
			case core.EntryCompaction:
				if e.Compaction.OmittedToolBatchID != assistant || assistant == "" || e.Compaction.ToolBatchOverflowNotice != notice {
					t.Fatalf("incorrect marker: %+v", e.Compaction)
				}
				pre, post = e.ParentID, e.ID
			}
		}
		results := toolResults(s)
		if len(results) != 3 {
			t.Fatalf("executed %d times", len(results))
		}
		for _, result := range results {
			if result.Artifact == "artifact://c" {
				if !result.IsError || result.Outcome != core.OutcomeFailed || result.Content[0].Text != "small error" {
					t.Fatal("overwrote failed result")
				}
			} else if result.IsError || result.Outcome != core.OutcomeSucceeded || len(result.Content[0].Text) != 3200 {
				t.Fatal("overwrote successful result")
			}
		}
		check := func(s *core.Session, wantOmitted bool) {
			t.Helper()
			v, err := s.ReadContext(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if wantOmitted && (!strings.Contains(v.Request.Messages[1].Content[0].Text, "Omitted tool outputs are marked in place.") || strings.Contains(v.Request.Messages[1].Content[0].Text, "verbatim")) {
				t.Fatal("misleading history boundary after omission")
			}
			got := texts(v.Request.Messages, core.RoleTool)
			if len(got) != 3 || wantOmitted && !reflect.DeepEqual(got, texts(tools, core.RoleTool)) || !wantOmitted && len(got[0]) != 3200 {
				t.Fatalf("wrong projection at %s", s.Head())
			}
		}
		for _, boundary := range []string{pre, post} {
			child, err := s.Fork(ctx, boundary, core.ForkOptions{ID: "child-" + boundary})
			if err != nil {
				t.Fatal(err)
			}
			check(child, boundary == post)
			child.Close(ctx)
		}
		if err := s.Close(ctx); err != nil {
			t.Fatal(err)
		}
		cfg.Compaction.ToolBatchOverflowNotice = "changed"
		reopened, err := core.OpenSession(ctx, cfg, s.ID())
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close(ctx)
		check(reopened, true)
		rebuilt, err := reopened.Attempts().Request(ctx, attempt)
		if err != nil || !reflect.DeepEqual(rebuilt.Messages, sent[2].Messages) {
			t.Fatalf("rebuild changed the frozen model request: %v", err)
		}
		waitOK(t, start(t, reopened, "Continue."))
		check(reopened, true)
		if _, err := reopened.Compact(ctx, ""); err != nil {
			t.Fatal(err)
		}
		view, err := reopened.ReadContext(ctx)
		if err != nil || len(texts(view.Request.Messages, core.RoleTool)) != 0 || strings.Contains(requestText(view.Request), notice) {
			t.Fatalf("marker outlived its batch: %v", err)
		}
	})
}

func TestParallelBatchOnlyOmittedWhenCompactionCannotFit(t *testing.T) {
	for _, tt := range []struct {
		name                string
		history, size       int
		compact, omit, fail bool
	}{
		{"fits", 100, 2150, false, false, false},
		{"fits_after_compaction", 2900, 1900, true, false, false},
		{"overflows", 100, 3200, true, true, false},
		{"sequential", 100, 3200, true, false, true},
		{"still_over_budget", 100, 3200, true, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, m := batchPressureConfig(memory.New(), tt.size)
			switch tt.name {
			case "sequential":
				def := cfg.Tools[0].(core.ToolFunc)
				def.Spec.Sequential = true
				cfg.Tools[0] = def
			case "still_over_budget":
				cfg.Compaction.ToolBatchOverflowNotice = strings.Repeat("x", 6100)
			}
			s := newSession(t, newSessions(t, cfg), core.SessionOptions{})
			_, err := wait(t, start(t, s, strings.Repeat("q", tt.history)))
			sent := m.observed()
			if tt.fail {
				if !errors.Is(err, core.ErrBudget) || len(sent) != 2 || s.State().Branch.CompactionID != "" {
					t.Fatalf("invalid summary or request committed: %v requests=%d", err, len(sent))
				}
				return
			}
			wantCalls := 2
			if tt.compact {
				wantCalls++
			}
			if err != nil || len(sent) != wantCalls {
				t.Fatalf("unexpected compaction: %v requests=%d", err, len(sent))
			}
			result := texts(sent[len(sent)-1].Messages, core.RoleTool)
			if len(result) != 3 {
				t.Fatal("incomplete batch")
			}
			if tt.omit {
				if !strings.Contains(result[0], core.DefaultToolBatchOverflowNotice) || strings.Contains(result[2], "small error") {
					t.Fatal("expected a single neutral batch notice")
				}
			} else if len(result[0]) != tt.size || len(result[1]) != tt.size || result[2] != "small error" {
				t.Fatal("changed a result that fit")
			}
		})
	}
}

func TestParallelBatchCancellation(t *testing.T) {
	const count = 32
	for _, limit := range []int{0, 114514} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			want := count
			if limit == 0 {
				want = 8
			}
			m := model(func(context.Context, int, core.Request, func(core.ModelEvent)) (core.Reply, error) {
				batch := make([]core.ToolCall, count)
				for i := range count {
					batch[i] = call(strconv.Itoa(i), "wait", `{"value":"x"}`)
				}
				return calls(batch...), nil
			})
			cfg := testConfig(m, memory.New())
			cfg.MaxParallelTools = limit
			var started, stopped atomic.Int32
			ready := make(chan struct{})
			cfg.Tools = []core.Tool{tool("wait", func(ctx context.Context, _ core.Invocation, _ func(core.ToolProgress)) (core.ToolExecution, error) {
				if int(started.Add(1)) == want {
					close(ready)
				}
				<-ctx.Done()
				stopped.Add(1)
				return core.ToolExecution{Result: &core.ToolResult{Outcome: core.OutcomeFailed, IsError: true, Content: core.Text("cancelled")}}, nil
			})}
			s := newSession(t, newSessions(t, cfg), core.SessionOptions{})
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			run, err := prompt(s, ctx, core.User("wait"))
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-ready:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			run.Cancel()
			if _, err := run.Wait(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel: %v", err)
			}
			if int(started.Load()) != want || stopped.Load() != started.Load() || len(toolResults(s)) != count || len(m.observed()) != 1 {
				t.Fatalf("incomplete cancellation or unexpected workers: started=%d stopped=%d", started.Load(), stopped.Load())
			}
		})
	}
}
