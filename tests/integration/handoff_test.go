package integration_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/oines/astral-core"
	"github.com/oines/astral-core/store/memory"
)

func TestHandoffContinuesWithSteeringAndNoReceipt(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(map[bool]string{true: "default", false: "clear"}[keep], func(t *testing.T) {
			ctx := context.Background()
			var session *core.Session
			var counter atomic.Int32
			m := model(func(_ context.Context, n int, r core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
				switch n {
				case 1:
					return calls(call("echo", "echo", `{"value":"recent result"}`)), nil
				case 2:
					if _, err := steer(session, ctx, core.User("new instruction")); err != nil {
						t.Error(err)
					}
					args := `{"summary":"active objective"}`
					if !keep {
						args = `{"summary":"active objective","keep_recent":false}`
					}
					return calls(call("checkpoint", "handoff", args)), nil
				}
				return answer("finished"), nil
			})
			m.estimator = func(r core.Request) (int, error) { return 8000, nil }
			m.spec.ContextWindow = 10000
			c := testConfig(m, memory.New())
			c.Tools = []core.Tool{echoTool(&counter)}
			c.Compaction = core.CompactionPolicy{Handoff: &core.HandoffPolicy{BoundaryNotice: "custom boundary"}}
			c.CollectContextReadOnly = func(_ context.Context, b core.ContextBoundary) ([]core.Message, error) {
				if b.Reason == "after_compact" {
					return []core.Message{core.User("latest environment")}, nil
				}
				return nil, nil
			}
			f := newSessions(t, c)
			session = newSession(t, f, core.SessionOptions{})
			result := waitOK(t, start(t, session, "original user input"))
			reqs := m.observed()
			if len(reqs) != 3 || counter.Load() != 1 || result.LastMessage.Content[0].Text != "finished" {
				t.Fatalf("requests=%d executions=%d", len(reqs), counter.Load())
			}
			if !strings.HasPrefix(reqs[0].Tools[1].Description, "Hand off your work to your future self.") || reqs[0].Messages[0].ContextKind != core.HandoffReminderKind {
				t.Fatal("tool or initial reminder missing")
			}
			last := reqs[2].Messages
			const completed = "End of retained history. Your handoff has already completed successfully. Continue from the current state without repeating it."
			if keep && last[len(last)-3].ContextKind != "compaction.history_end" {
				t.Fatal("missing handoff completion notice before new context")
			}
			if strings.Contains(last[1].Content[0].Text, "verbatim recent history from before the handoff") != keep {
				t.Fatal("incorrect recent history marker")
			}
			if last[0].Content[0].Text != "active objective" || !strings.HasPrefix(last[1].Content[0].Text, "custom boundary") ||
				last[len(last)-2].Content[0].Text != "latest environment" || last[len(last)-1].Content[0].Text != "new instruction" ||
				strings.Contains(requestText(reqs[2]), "recent result") != keep {
				t.Fatalf("handoff result: %+v", last)
			}
			for i, m := range last {
				if m.ContextKind == "compaction.history_end" && (!keep || i != len(last)-3 || m.Content[0].Text != completed) {
					t.Fatal("unexpected handoff end notice or position")
				}
				if m.ContextKind == core.HandoffReminderKind || m.ToolCallID == "checkpoint" || m.Name == "handoff" {
					t.Fatal("receipt or stale reminder was retained")
				}
				for _, tc := range m.ToolCalls() {
					if tc.Name == "handoff" {
						t.Fatal("handoff arguments retained")
					}
				}
			}
			for _, attempt := range allAttempts(t, session) {
				if attempt.Purpose != "generation" || attempt.RunID != result.RunID {
					t.Fatal("unexpected separate run or summary")
				}
				if _, err := session.Attempts().Request(ctx, attempt.ID); err != nil {
					t.Fatal(err)
				}
			}
			before, err := session.ReadContext(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err = session.Close(ctx); err != nil {
				t.Fatal(err)
			}
			reopened, err := f.OpenSession(ctx, session.ID())
			if err != nil {
				t.Fatal(err)
			}
			after, err := reopened.ReadContext(ctx)
			if err != nil || !reflect.DeepEqual(before.Request.Messages, after.Request.Messages) {
				t.Fatalf("replay drift: %v", err)
			}
			waitOK(t, start(t, reopened, "after restart"))
			if !strings.Contains(requestText(m.observed()[3]), "<context_status>") {
				t.Fatal("new cycle failed to reset reminders")
			}
		})
	}
}

func TestHandoffReminderThresholdsAndDisable(t *testing.T) {
	var used atomic.Int64
	m := model(func(context.Context, int, core.Request, func(core.ModelEvent)) (core.Reply, error) {
		return answer("ok"), nil
	})
	m.spec.ContextWindow = 384000
	m.estimator = func(core.Request) (int, error) { return int(used.Load()), nil }
	c := testConfig(m, memory.New())
	policy := &core.HandoffPolicy{ToolDescription: "my handoff", Reminders: []core.ContextReminder{
		{Threshold: .8, Prompt: "{{used_tokens}}/{{context_window}} {{usage_percent}} {{remaining_tokens}} {{compaction_threshold}} {{tokens_until_compaction}}"},
		{Threshold: .45, Prompt: "skipped"}, {Threshold: .9, Prompt: "urgent"},
	}}
	c.Compaction.ResolveHandoff = func(context.Context) (*core.HandoffPolicy, error) { return policy, nil }
	f := newSessions(t, c)
	s := newSession(t, f, core.SessionOptions{})
	ctx := context.Background()
	for i, n := range []int64{280986, 280985, 280986, 320000, 321000} {
		used.Store(n)
		if i == 2 {
			if err := s.Close(ctx); err != nil {
				t.Fatal(err)
			}
			var err error
			s, err = f.OpenSession(ctx, s.ID())
			if err != nil {
				t.Fatal(err)
			}
		}
		if i == 4 {
			policy = nil
		}
		waitOK(t, start(t, s, "next"))
		r := m.observed()[i]
		if i == 4 {
			view, err := s.InspectContext(ctx)
			if err != nil || len(view.Request.Tools) != 0 || strings.Contains(requestText(view.Request), "280986") {
				t.Fatal("inspection included disabled handoff state")
			}
			if len(r.Tools) != 0 || strings.Contains(requestText(r), "280986") || strings.Contains(requestText(r), "urgent") {
				t.Fatal("handoff remained after disable")
			}
			continue
		}
		if r.Tools[0].Description != "my handoff" || r.Messages[0].Role != core.RoleUser || r.Messages[0].Content[0].Text != "280986/384000 73.2 103014 351232 70246" ||
			strings.Count(requestText(r), "280986") != 1 || strings.Contains(requestText(r), "skipped") || strings.Contains(requestText(r), "urgent") != (i == 3) ||
			r.Messages[len(r.Messages)-1].Content[0].Text != "next" {
			t.Fatalf("unexpected reminder(s): %s", requestText(r))
		}
	}
}

func TestHandoffRejectsIncompleteAndMixedCalls(t *testing.T) {
	for _, name := range []string{"mixed", "length", "empty", "invalid", "disabled"} {
		t.Run(name, func(t *testing.T) {
			var effects atomic.Int32
			m := model(func(_ context.Context, n int, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
				if n > 1 {
					return answer("done"), nil
				}
				h := call("handoff", "handoff", `{"summary":"partial"}`)
				switch name {
				case "mixed":
					return calls(h, call("other", "echo", `{"value":"foo"}`)), nil
				case "length":
					r := calls(h)
					r.Message.FinishReason = core.FinishLength
					return r, nil
				case "empty":
					h = call("handoff", "handoff", `{"summary":"  "}`)
				case "invalid":
					h = call("handoff", "handoff", `{"summary":"x","keep_recent":42}`)
				}
				return calls(h), nil
			})
			c := testConfig(m, memory.New())
			c.Tools = []core.Tool{echoTool(&effects)}
			if name != "disabled" {
				c.Compaction.Handoff = &core.HandoffPolicy{}
			}
			s := newSession(t, newSessions(t, c), core.SessionOptions{})
			_, err := wait(t, start(t, s, "do not lose"))
			if name == "length" && !errors.Is(err, core.ErrIncompleteResponse) {
				t.Fatalf("error: %v", err)
			}
			view, readErr := s.ReadContext(context.Background())
			if readErr != nil || effects.Load() != 0 || !strings.Contains(requestText(view.Request), "do not lose") || s.State().Branch.CompactionID != "" {
				t.Fatalf("rejected handoff changed history %v", readErr)
			}
			if name != "length" && (err != nil || len(m.observed()) != 2 || !m.observed()[1].Messages[2].IsError) {
				t.Fatalf("expected tool failure followed by normal continuation: %v", err)
			}
			if name == "mixed" {
				results := toolResults(s)
				if len(results) != 2 || results[0].Code != "invalid_tool_batch" || results[1].Code != "invalid_tool_batch" ||
					!strings.Contains(results[1].Content[0].Text, `Tool "handoff" must be called alone.`) {
					t.Fatalf("mixed handoff: %+v", results)
				}
			}
		})
	}
}

func TestSummaryUsesAvailableRoomAndKeepsTruncatedText(t *testing.T) {
	m := model(func(_ context.Context, _ int, r core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
		if r.SystemPrompt != "summary" {
			return answer("latest"), nil
		}
		if r.MaxOutputTokens != 49904 || strings.Contains(requestText(r), "context_status") {
			t.Errorf("unexpected summary request: %d", r.MaxOutputTokens)
		}
		reply := answer("confirmed progress")
		reply.Message.Content = append(reply.Message.Content, core.Content{Type: "reasoning", Text: "private"})
		reply.Message.FinishReason = core.FinishLength
		reply.Usage.OutputTokens = 49904
		return reply, nil
	})
	m.spec.ContextWindow, m.spec.MaxOutputTokens = 384000, 100000
	m.estimator = func(r core.Request) (int, error) {
		if r.SystemPrompt == "summary" || len(r.Tools) > 0 {
			return 330000, nil
		}
		return contentEstimate(r)
	}
	c := testConfig(m, memory.New())
	c.Budget = core.BudgetPolicy{}
	c.Compaction = core.CompactionPolicy{SystemPrompt: "summary", KeepRecentTokens: 1, Handoff: &core.HandoffPolicy{}}
	s := newSession(t, newSessions(t, c), core.SessionOptions{})
	waitOK(t, start(t, s, "old history"))
	summary, err := s.Compact(context.Background(), "")
	if err != nil || summary.Summary != "confirmed progress" || summary.FinishReason != core.FinishLength || summary.Usage.OutputTokens != 49904 ||
		!strings.Contains(summary.BoundaryNotice, "cut off") || len(m.observed()) != 2 {
		t.Fatalf("summary %+v err %v", summary, err)
	}
	for _, attempt := range allAttempts(t, s) {
		if attempt.Purpose == "compaction" {
			request, err := s.Attempts().Request(context.Background(), attempt.ID)
			if err != nil || strings.Contains(requestText(request), "context_status") {
				t.Fatalf("summary replay: %v", err)
			}
		}
	}
	v, err := s.ReadContext(context.Background())
	if err != nil || len(v.Request.Messages) != 4 || v.Request.Messages[3].ContextKind != "compaction.history_end" || v.Request.Messages[1].ContextKind != "compaction.boundary" || strings.Contains(requestText(v.Request), "context_status") {
		t.Fatalf("invalid retained context %v", err)
	}
}

func TestInterruptedHandoffKeepsWindowAndDoesNotReplayOnContinue(t *testing.T) {
	for _, reason := range []error{context.Canceled, core.ErrBudget} {
		t.Run(reason.Error(), func(t *testing.T) {
			m := model(func(_ context.Context, n int, r core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
				if n == 1 {
					return calls(call("stage", "handoff", `{"summary":"future","keep_recent":false}`)), nil
				}
				if !strings.Contains(requestText(r), "original input") || r.Messages[0].ContextKind == "summary" {
					t.Error("discarded handoff was replayed")
				}
				return answer("recovered"), nil
			})
			c := testConfig(m, memory.New())
			c.Compaction.Handoff = &core.HandoffPolicy{}
			c.CollectContextReadOnly = func(_ context.Context, b core.ContextBoundary) ([]core.Message, error) {
				if b.Reason == "after_compact" {
					return nil, reason
				}
				return nil, nil
			}
			s := newSession(t, newSessions(t, c), core.SessionOptions{})
			if _, err := wait(t, start(t, s, "original input")); !errors.Is(err, reason) {
				t.Fatalf("expected %v, got %v", reason, err)
			}
			if s.State().Branch.CompactionID != "" {
				t.Fatal("accepted uncommitted handoff")
			}
			run, err := s.Continue(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			waitOK(t, run)
			if len(m.observed()) != 2 {
				t.Fatalf("expected one recovery request")
			}
		})
	}
}

func TestReminderIsFrozenAcrossRetryAndFollowsForkBoundary(t *testing.T) {
	ctx := context.Background()
	m := model(func(_ context.Context, n int, r core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
		if n == 2 {
			return core.Reply{}, &core.ModelError{Transient: true, Message: "retry once"}
		}
		return answer("ok"), nil
	})
	m.spec.ContextWindow = 10000
	m.estimator = func(r core.Request) (int, error) {
		if strings.Contains(requestText(r), "large input") {
			return 7000, nil
		}
		return 100, nil
	}
	c := testConfig(m, memory.New())
	c.Compaction = core.CompactionPolicy{Handoff: &core.HandoffPolicy{}}
	c.Retry = core.RetryPolicy{MaxAttempts: 2, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond}
	s := newSession(t, newSessions(t, c), core.SessionOptions{})
	waitOK(t, start(t, s, "first"))
	before := s.Head()
	waitOK(t, start(t, s, "large input"))
	after := s.Head()
	reqs := m.observed()
	if len(reqs) != 3 || !reflect.DeepEqual(reqs[1], reqs[2]) || len(reqs[1].Messages) != 4 ||
		reqs[1].Messages[2].ContextKind != core.HandoffReminderKind || !reflect.DeepEqual(reqs[0].Messages, reqs[1].Messages[:1]) {
		t.Fatal("retry changed the frozen prompt or its prefix")
	}
	for _, head := range []string{before, after} {
		branch, err := s.Fork(ctx, head, core.ForkOptions{ID: "fork-" + head})
		if err != nil {
			t.Fatal(err)
		}
		v, err := branch.InspectContext(ctx)
		if err != nil || len(v.Request.Tools) != 1 || strings.Contains(requestText(v.Request), "<context_status>") != (head == after) {
			t.Fatalf("fork: %v", err)
		}
		waitOK(t, start(t, branch, "large input"))
		last := m.observed()
		if strings.Count(requestText(last[len(last)-1]), "<context_status>") != 1 {
			t.Fatal("fork lost or duplicated threshold")
		}
		if err := branch.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReminderYieldsToAutomaticCompaction(t *testing.T) {
	for _, before := range []int{8200, 8800} {
		m := model(func(_ context.Context, _ int, r core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
			if r.SystemPrompt == "summary" {
				return answer("summary"), nil
			}
			return answer("ok"), nil
		})
		m.spec.ContextWindow = 10000
		m.estimator = func(r core.Request) (int, error) {
			body := requestText(r)
			if strings.Contains(body, "<context_status>") {
				return 8600, nil
			}
			if strings.Contains(body, "earlier") && strings.Contains(body, "new input") {
				return before, nil
			}
			return 100, nil
		}
		c := testConfig(m, memory.New())
		c.Compaction = core.CompactionPolicy{SystemPrompt: "summary", KeepRecentTokens: 1, Handoff: &core.HandoffPolicy{}}
		s := newSession(t, newSessions(t, c), core.SessionOptions{})
		waitOK(t, start(t, s, "earlier"))
		waitOK(t, start(t, s, "new input"))
		reqs := m.observed()
		if len(reqs) != 3 || reqs[1].SystemPrompt != "summary" || !strings.Contains(requestText(reqs[2]), "new input") {
			t.Fatalf("expected one compaction for %d", before)
		}
		for _, r := range reqs {
			if strings.Contains(requestText(r), "<context_status>") {
				t.Fatal("discarded reminder entered the wire request")
			}
		}
		for _, e := range entries(s) {
			if e.Message != nil && e.Message.ContextKind == core.HandoffReminderKind {
				t.Fatal("discarded reminder was persisted")
			}
		}
	}
}

func TestHandoffRespectsAuthorizationAndFrozenDeclaration(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		var enabled atomic.Bool
		enabled.Store(true)
		m := model(func(_ context.Context, n int, r core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
			if n == 1 {
				if len(r.Tools) != 1 || r.Tools[0].Name != "handoff" {
					t.Error("missing declaration")
				}
				enabled.Store(false)
				return calls(call("self", "handoff", `{"summary":"checkpoint","keep_recent":false}`)), nil
			}
			if len(r.Tools) != 0 || (r.Messages[0].ContextKind == "summary") == blocked || strings.Contains(requestText(r), "original input") != blocked {
				t.Errorf("incorrect handoff after disabling: blocked=%t", blocked)
			}
			return answer("done"), nil
		})
		cfg := testConfig(m, memory.New())
		cfg.Compaction.ResolveHandoff = func(context.Context) (*core.HandoffPolicy, error) {
			if !enabled.Load() {
				return nil, nil
			}
			return &core.HandoffPolicy{}, nil
		}
		var authorizations atomic.Int32
		cfg.BeforeToolCall = func(context.Context, core.ToolContext) (core.ToolDecision, error) {
			authorizations.Add(1)
			return core.ToolDecision{Block: blocked, Reason: "host denied handoff"}, nil
		}
		s := newSession(t, newSessions(t, cfg), core.SessionOptions{})
		waitOK(t, start(t, s, "original input"))
		if authorizations.Load() != 1 || len(m.observed()) != 2 {
			t.Fatal("handoff missed authorization or failed to continue")
		}
	}
}

func TestRetainedHistoryEndsBeforeConcurrentObservationAndCorrection(t *testing.T) {
	ctx := context.Background()
	var s *core.Session
	m := model(func(_ context.Context, n int, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
		if n == 1 {
			if _, err := inject(s, ctx, []core.Message{core.User("deployment approval withdrawn")}); err != nil {
				t.Error(err)
			}
			if _, err := steer(s, ctx, core.User("wait, do not deploy")); err != nil {
				t.Error(err)
			}
			return calls(call("self", "handoff", `{"summary":"Release requested."}`)), nil
		}
		return answer("waiting"), nil
	})
	cfg := testConfig(m, memory.New())
	cfg.Compaction.Handoff = &core.HandoffPolicy{}
	cfg.Compaction.HistoryEndNotice = "End of the earlier conversation."
	s = newSession(t, newSessions(t, cfg), core.SessionOptions{})
	waitOK(t, start(t, s, "deploy now"))
	got := m.observed()[1].Messages
	want := []string{"deploy now", cfg.Compaction.HistoryEndNotice, "deployment approval withdrawn", "wait, do not deploy"}
	if len(got) != len(want)+2 || got[3].ContextKind != "compaction.history_end" || got[3].Role != core.RoleUser {
		t.Fatalf("unexpected boundary: %+v", got)
	}
	for i, text := range want {
		if got[i+2].Content[0].Text != text {
			t.Fatalf("message %d = %q, want %q", i, got[i+2].Content[0].Text, text)
		}
	}
}
