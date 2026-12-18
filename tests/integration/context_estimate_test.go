package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	core "github.com/oines/astral-core"
	"github.com/oines/astral-core/store/memory"
)

func TestUsageAnchorSurvivesReopenForkAndPassiveTail(t *testing.T) {
	eachStore(t, func(t *testing.T, store core.Store) {
		ctx := context.Background()
		cached, written := 600, 100
		m := model(func(context.Context, int, core.Request, func(core.ModelEvent)) (core.Reply, error) {
			reply := answer("answer")
			reply.Usage = core.Usage{Available: true, InputTokens: 1000, OutputTokens: 75, CachedInputTokens: &cached, CacheWriteTokens: &written}
			return reply, nil
		})
		var rejectOld atomic.Bool
		m.estimator = func(r core.Request) (int, error) {
			if rejectOld.Load() && strings.Contains(requestText(r), "old-history") {
				return 0, errors.New("old covered messages were estimated again")
			}
			return contentEstimate(r)
		}
		c := testConfig(m, store)
		c.SystemPrompt = "rules already included in reported input"
		s := newSession(t, newSessions(t, c), core.SessionOptions{})
		waitOK(t, start(t, s, strings.Repeat("old-history", 1000)))
		rejectOld.Store(true)
		check := func(session *core.Session, want int) {
			t.Helper()
			view, err := session.InspectContext(ctx)
			if err != nil || view.EstimatedInput != want {
				t.Fatalf("input=%d want=%d err=%v", view.EstimatedInput, want, err)
			}
		}
		check(s, 1075) // Cache breakdowns must not be added again.
		entry, err := s.History().Get(ctx, s.Head())
		if err != nil || entry.Generation == nil {
			t.Fatalf("missing successful attempt provenance: %+v %v", entry, err)
		}
		request, err := s.Attempts().Get(ctx, entry.Generation.AttemptID)
		if err != nil || request.Purpose != "generation" || request.Outcome == nil || request.Outcome.EntryID != entry.ID || request.Outcome.Reply != nil {
			t.Fatalf("assistant refers to the wrong request: %+v %v", request, err)
		}
		for _, mode := range []core.ForkMode{core.ForkShared, core.ForkDetached} {
			id := "shared-usage"
			if mode == core.ForkDetached {
				id = "detached-usage"
			}
			child, err := s.Fork(ctx, s.Head(), core.ForkOptions{ID: id, Mode: mode})
			if err != nil {
				t.Fatal(err)
			}
			check(child, 1075)
			child.Close(ctx)
		}
		if err := s.Close(ctx); err != nil {
			t.Fatal(err)
		}
		reopened, err := core.OpenSession(ctx, c, s.ID())
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close(ctx)
		check(reopened, 1075)
		tail := snapshotMessage("新增观察")
		if _, err := inject(reopened, ctx, []core.Message{tail}); err != nil {
			t.Fatal(err)
		}
		count, _ := contentEstimate(core.Request{Messages: []core.Message{tail}})
		check(reopened, 1075+count-10)
		if len(m.observed()) != 1 {
			t.Fatal("passive maintenance generated an answer")
		}
	})
}

func TestUsageAnchorInvalidatesForConfigurationModelAndCompaction(t *testing.T) {
	for _, change := range []string{"configuration", "revision", "context window", "model", "compaction"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			m := model(func(_ context.Context, _ int, r core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
				reply := answer("answer")
				reply.Usage = core.Usage{Available: true, InputTokens: 1000, OutputTokens: 75}
				if r.SystemPrompt == "summary" {
					reply = answer("compressed")
					reply.Usage = core.Usage{Available: true, InputTokens: 90000, OutputTokens: 10}
				}
				return reply, nil
			})
			m.estimator = contentEstimate
			other := model(m.generate)
			other.spec.ID = "other"
			other.estimator = contentEstimate
			c := testConfig(m, memory.New())
			c.ResolveModel = func(_ context.Context, selection core.ModelSelection) (core.ResolvedModel, error) {
				return core.ResolvedModel{Model: other, Options: selection.Options}, nil
			}
			c.Compaction = core.CompactionPolicy{Disabled: true, SystemPrompt: "summary", KeepRecentTokens: 1}
			s := newSession(t, newSessions(t, c), core.SessionOptions{})
			waitOK(t, start(t, s, strings.Repeat("old", 1000)))
			switch change {
			case "configuration":
				config := s.Configuration()
				config.SystemPrompt = "changed rules"
				if err := s.Configure(ctx, config); err != nil {
					t.Fatal(err)
				}
			case "revision":
				m.spec.Revision = "new-wire-contract"
			case "context window":
				m.spec.ContextWindow--
			case "model":
				if err := s.SelectModel(ctx, core.ModelSelection{ID: "other"}); err != nil {
					t.Fatal(err)
				}
			case "compaction":
				if _, err := s.Compact(ctx, ""); err != nil {
					t.Fatal(err)
				}
			}
			view, err := s.InspectContext(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want, _ := contentEstimate(view.Request)
			if view.EstimatedInput != want {
				t.Fatalf("stale usage retained: got %d want %d", view.EstimatedInput, want)
			}
		})
	}
}

func TestMissingAndZeroUsageUseContentEstimate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		usage core.Usage
	}{
		{"missing-report", core.Usage{}},
		{"unavailable-report", core.Usage{InputTokens: 1234}},
		{"reported-zero", core.Usage{Available: true}},
		{"negative-input", core.Usage{Available: true, InputTokens: -1, OutputTokens: 5}},
		{"missing-input", core.Usage{Available: true, InputMissing: true, OutputTokens: 75}},
		{"missing-output", core.Usage{Available: true, InputTokens: 1000, OutputMissing: true}},
		{"missing-both", core.Usage{Available: true, InputMissing: true, OutputMissing: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, store core.Store) {
				ctx := context.Background()
				m := model(func(context.Context, int, core.Request, func(core.ModelEvent)) (core.Reply, error) {
					reply := answer("answer")
					reply.Usage = tc.usage
					return reply, nil
				})
				m.estimator = contentEstimate
				c := testConfig(m, store)
				s := newSession(t, newSessions(t, c), core.SessionOptions{})
				waitOK(t, start(t, s, "hello"))
				check := func(session *core.Session) {
					t.Helper()
					view, err := session.InspectContext(ctx)
					want, _ := contentEstimate(view.Request)
					if err != nil || view.EstimatedInput != want {
						t.Fatalf("input=%d want=%d err=%v", view.EstimatedInput, want, err)
					}
					entry, err := session.History().Get(ctx, session.Head())
					if err != nil || entry.Generation == nil || !reflect.DeepEqual(entry.Usage, tc.usage) {
						t.Fatalf("reply usage changed: %+v err=%v", entry, err)
					}
					attempt, err := session.Attempts().Get(ctx, entry.Generation.AttemptID)
					if err != nil || attempt.Outcome == nil || !reflect.DeepEqual(attempt.Outcome.Usage, tc.usage) {
						t.Fatalf("attempt usage changed: %+v err=%v", attempt, err)
					}
				}
				check(s)
				if err := s.Close(ctx); err != nil {
					t.Fatal(err)
				}
				reopened, err := core.OpenSession(ctx, c, s.ID())
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close(ctx)
				check(reopened)
			})
		})
	}
}

func TestReportedSingleZeroUsageCanAnchorContext(t *testing.T) {
	for _, tc := range []struct {
		name  string
		usage core.Usage
		want  int
	}{
		{"zero-input", core.Usage{Available: true, OutputTokens: 75}, 75},
		{"zero-output", core.Usage{Available: true, InputTokens: 1000}, 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := model(func(context.Context, int, core.Request, func(core.ModelEvent)) (core.Reply, error) {
				reply := answer("answer")
				reply.Usage = tc.usage
				return reply, nil
			})
			m.estimator = contentEstimate
			s := newSession(t, newSessions(t, testConfig(m, memory.New())), core.SessionOptions{})
			waitOK(t, start(t, s, "hello"))
			view, err := s.InspectContext(context.Background())
			if err != nil || view.EstimatedInput != tc.want {
				t.Fatalf("input=%d want=%d err=%v", view.EstimatedInput, tc.want, err)
			}
		})
	}
}

func TestIncompleteUsageKeepsEarlierAnchorAcrossReopenAndFork(t *testing.T) {
	for _, missing := range []string{"input", "output"} {
		t.Run(missing, func(t *testing.T) {
			eachStore(t, func(t *testing.T, store core.Store) {
				ctx := context.Background()
				m := model(func(_ context.Context, n int, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
					reply := answer("answer")
					reply.Usage = core.Usage{Available: true, InputTokens: 1000, OutputTokens: 75}
					if n > 1 {
						reply.Usage = core.Usage{Available: true, InputMissing: missing == "input", OutputMissing: missing == "output", InputTokens: 2000, OutputTokens: 150}
					}
					return reply, nil
				})
				var rejectOld atomic.Bool
				m.estimator = func(r core.Request) (int, error) {
					if rejectOld.Load() && strings.Contains(requestText(r), "old-history") {
						return 0, errors.New("old covered messages were estimated again")
					}
					return contentEstimate(r)
				}
				c := testConfig(m, store)
				s := newSession(t, newSessions(t, c), core.SessionOptions{})
				waitOK(t, start(t, s, strings.Repeat("old-history", 1000)))
				rejectOld.Store(true)
				waitOK(t, start(t, s, "new request"))
				check := func(session *core.Session) {
					t.Helper()
					view, err := session.InspectContext(ctx)
					if err != nil {
						t.Fatal(err)
					}
					tail, _ := contentEstimate(core.Request{Messages: view.Request.Messages[2:]})
					want := 1075 + tail - 10
					if view.EstimatedInput != want {
						t.Fatalf("input=%d want earlier anchor plus tail=%d", view.EstimatedInput, want)
					}
				}
				check(s)
				for _, mode := range []core.ForkMode{core.ForkShared, core.ForkDetached} {
					id := "shared-partial"
					if mode == core.ForkDetached {
						id = "detached-partial"
					}
					child, err := s.Fork(ctx, s.Head(), core.ForkOptions{ID: id, Mode: mode})
					if err != nil {
						t.Fatal(err)
					}
					check(child)
					if err := child.Close(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.Close(ctx); err != nil {
					t.Fatal(err)
				}
				reopened, err := core.OpenSession(ctx, c, s.ID())
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close(ctx)
				check(reopened)
			})
		})
	}
}

func TestUsageMissingFlagsPreserveLegacyJSON(t *testing.T) {
	var usage core.Usage
	if err := json.Unmarshal([]byte(`{"available":true,"input_tokens":1000,"output_tokens":75}`), &usage); err != nil {
		t.Fatal(err)
	}
	if usage.InputMissing || usage.OutputMissing || !usage.Available || usage.InputTokens != 1000 || usage.OutputTokens != 75 {
		t.Fatalf("legacy usage changed: %+v", usage)
	}
	raw, err := json.Marshal(usage)
	if err != nil || strings.Contains(string(raw), "_missing") {
		t.Fatalf("default flags changed the JSON contract: %s err=%v", raw, err)
	}
}

func TestDynamicThresholdSummaryAllowanceAndOutput(t *testing.T) {
	var input atomic.Int64
	input.Store(100)
	m := model(func(context.Context, int, core.Request, func(core.ModelEvent)) (core.Reply, error) {
		return answer("answer"), nil
	})
	m.spec.ContextWindow, m.spec.MaxOutputTokens = 100000, 80000
	m.estimator = func(core.Request) (int, error) { return int(input.Load()), nil }
	summary := model(func(context.Context, int, core.Request, func(core.ModelEvent)) (core.Reply, error) {
		return answer("summary"), nil
	})
	summary.spec.ID, summary.spec.MaxOutputTokens = "summary", 20000
	c := testConfig(m, memory.New())
	c.Budget = core.BudgetPolicy{} // Exercise production defaults.
	c.Compaction = core.CompactionPolicy{ModelID: "summary"}
	c.ResolveModel = func(_ context.Context, selection core.ModelSelection) (core.ResolvedModel, error) {
		return core.ResolvedModel{Model: summary, Options: selection.Options}, nil
	}
	s := newSession(t, newSessions(t, c), core.SessionOptions{})
	waitOK(t, start(t, s, "first"))
	if got := m.observed()[0].MaxOutputTokens; got != 80000 {
		t.Fatalf("default output=%d", got)
	}
	input.Store(100000 - 15000)
	waitOK(t, start(t, s, "at threshold"))
	if len(summary.observed()) != 0 {
		t.Fatal("compaction threshold must be strictly greater")
	}
	if got := m.observed()[1].MaxOutputTokens; got != 10904 {
		t.Fatalf("dynamic output=%d", got)
	}
	input.Add(1)
	waitOK(t, start(t, s, "over threshold"))
	if len(summary.observed()) != 1 || summary.observed()[0].MaxOutputTokens != 20000 {
		t.Fatalf("summary allowance: %+v", summary.observed())
	}
	if got := m.observed()[2].MaxOutputTokens; got != 10903 {
		t.Fatalf("dynamic output after compact=%d", got)
	}
}

func TestDefaultCompactionKeepsTwentyThousandTokensInCompleteGroups(t *testing.T) {
	m := model(func(_ context.Context, _ int, request core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
		if request.SystemPrompt == "summary" {
			return answer("summary"), nil
		}
		return answer(strings.Repeat("a", 6000)), nil
	})
	m.estimator = contentEstimate
	c := testConfig(m, memory.New())
	c.Compaction = core.CompactionPolicy{Disabled: true, SystemPrompt: "summary"}
	s := newSession(t, newSessions(t, c), core.SessionOptions{})
	for i := 0; i < 6; i++ {
		waitOK(t, start(t, s, strings.Repeat("u", 6000)))
	}
	if _, err := s.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	view, err := s.InspectContext(context.Background())
	if err != nil || len(view.Request.Messages) != 7 || view.Request.Messages[6].ContextKind != "compaction.history_end" || view.Request.Messages[0].ContextKind != "summary" || view.Request.Messages[1].ContextKind != "compaction.boundary" {
		t.Fatalf("retention did not keep summary + boundary + four complete 6000-token groups + history end: %d %v", len(view.Request.Messages), err)
	}
}

type outputValidatedModel struct {
	*testModel
	validatedOutput atomic.Int64
}

func (m *outputValidatedModel) ValidateRequest(_ context.Context, request core.Request) error {
	m.validatedOutput.Store(int64(request.MaxOutputTokens))
	if request.MaxOutputTokens < 500 {
		return errors.New("selected reasoning budget requires at least 500 output tokens")
	}
	return nil
}

func TestFinalOutputValidationPrecedesInputCommit(t *testing.T) {
	m := &outputValidatedModel{testModel: model(func(context.Context, int, core.Request, func(core.ModelEvent)) (core.Reply, error) {
		return answer("must not send"), nil
	})}
	m.spec.ContextWindow, m.spec.MaxOutputTokens = 10000, 8000
	m.estimator = func(core.Request) (int, error) { return 5700, nil }
	c := testConfig(m, memory.New())
	c.Budget = core.BudgetPolicy{}
	s := newSession(t, newSessions(t, c), core.SessionOptions{})
	head := s.Head()
	accepted, err := s.Prompt(context.Background(), core.Input{ID: "pending", Message: core.User("go")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = accepted.Run.Wait(context.Background())
	if err == nil || m.validatedOutput.Load() != 204 || len(m.observed()) != 0 || s.Head() != head {
		t.Fatalf("final request validation failed: output=%d sent=%d error=%v", m.validatedOutput.Load(), len(m.observed()), err)
	}
	receipt, err := s.LookupInput(context.Background(), "pending")
	if err != nil || receipt.State != core.InputPending {
		t.Fatalf("input consumed before validation: %+v %v", receipt, err)
	}
}

func TestDecodingChangesReuseReportedUsageWithFixedModel(t *testing.T) {
	ctx := context.Background()
	m := model(func(_ context.Context, _ int, r core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
		if r.SystemPrompt == "summarize" {
			return answer("summary"), nil
		}
		return opaqueUsageReply(), nil
	})
	m.estimator = opaqueContentEstimate
	c := testConfig(m, memory.New())
	c.Compaction = core.CompactionPolicy{Disabled: true, SystemPrompt: "summarize", KeepRecentTokens: 1, OutputTokens: 100}
	c.Selection = core.ModelSelection{ID: m.Spec().ID, Reasoning: &core.ReasoningOptions{Effort: "high"}}
	s := newSession(t, newSessions(t, c), core.SessionOptions{})
	waitOK(t, start(t, s, "work"))
	config := s.Configuration()
	budget := 1024
	temp := 0.7
	config.Selection.Reasoning = &core.ReasoningOptions{BudgetTokens: &budget}
	config.Selection.Options.Temperature = &temp
	if err := s.Configure(ctx, config); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	s, err := newSessions(t, c).OpenSession(ctx, s.ID())
	if err != nil {
		t.Fatal(err)
	}
	view, err := s.InspectContext(ctx)
	if err != nil || view.EstimatedInput != 1075 {
		t.Fatalf("lost reported usage: %d, %v", view.EstimatedInput, err)
	}
	if _, err = inject(s, ctx, []core.Message{snapshotMessage("recent message")}); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Compact(ctx, "")
	if err != nil || rec.InputTokens < 1075 || rec.InputTokens >= 2000 {
		t.Fatalf("summary lost reported usage: %d, %v", rec.InputTokens, err)
	}
}
