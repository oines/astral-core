package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	core "github.com/oines/astral-core"
	"github.com/oines/astral-core/models"
	"github.com/oines/astral-core/models/provider/openai/responses"
	"github.com/oines/astral-core/store/memory"
)

type responsesUsageReply struct {
	text           string
	reasoningOnly  bool
	inputTokens    int
	outputTokens   int
	includeEncrypt bool
}

func newResponsesFixtureServer(t *testing.T, modelName string, next func(call int, isSummary bool, body map[string]any) responsesUsageReply) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var genCalls, summaryCalls atomic.Int32
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		instructions, _ := body["instructions"].(string)
		isSummary := instructions == "summarize"
		mu.Lock()
		var n int
		if isSummary {
			n = int(summaryCalls.Add(1))
		} else {
			n = int(genCalls.Add(1))
		}
		reply := next(n, isSummary, body)
		mu.Unlock()

		var output []any
		if reply.reasoningOnly || reply.includeEncrypt {
			output = append(output, map[string]any{
				"type":              "reasoning",
				"id":                "rs_" + modelName,
				"summary":           []any{map[string]any{"type": "summary_text", "text": "private thought from " + modelName}},
				"encrypted_content": "opaque-" + modelName + "-payload",
			})
		}
		if !reply.reasoningOnly {
			output = append(output, map[string]any{
				"type":   "message",
				"id":     "msg_" + modelName,
				"role":   "assistant",
				"status": "completed",
				"content": []any{map[string]any{
					"type":        "output_text",
					"text":        reply.text,
					"annotations": []any{},
				}},
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     "resp_" + modelName,
			"status": "completed",
			"model":  modelName,
			"output": output,
			"usage": map[string]int{
				"input_tokens":  reply.inputTokens,
				"output_tokens": reply.outputTokens,
			},
		})
	}))
	t.Cleanup(server.Close)
	return server, &genCalls, &summaryCalls
}

func newResponsesModel(t *testing.T, id, modelName, scope, baseURL string, window int, images string) core.Model {
	t.Helper()
	streaming := false
	m, err := responses.New(models.Config{
		Spec: core.ModelSpec{
			ID:              id,
			Revision:        id + "-rev1",
			ContextWindow:   window,
			MaxOutputTokens: 32000,
		},
		Model:       modelName,
		BaseURL:     baseURL,
		Streaming:   &streaming,
		ReplayScope: scope,
		Images:      images,
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Regression test for the production incident:
// Primary model runs -> switches to Secondary model (leaving Secondary native
// reasoning/message items in history) -> switches back to Primary model.
// On Turn 1 back on Primary, Secondary's usage must be discarded, and Primary
// must immediately re-anchor on its own reported usage from Turn 2 onward so
// auto-compaction triggers at ContextWindow - ReserveTokens instead of falling
// back to character heuristics on every turn.
func TestUsageAnchorAndAutoCompactionSurviveModelSwitchWithNativeReplay(t *testing.T) {
	eachStore(t, func(t *testing.T, store core.Store) {
		ctx := context.Background()
		const window = 100000
		const reserve = 16384 // explicit threshold: 83,616

		primaryServer, primaryGen, primarySummary := newResponsesFixtureServer(t, "primary-model", func(call int, isSummary bool, _ map[string]any) responsesUsageReply {
			if isSummary {
				return responsesUsageReply{text: "compacted summary preserving switch history", inputTokens: 81000, outputTokens: 120}
			}
			switch call {
			case 1:
				return responsesUsageReply{text: "primary initial reply", includeEncrypt: true, inputTokens: 50000, outputTokens: 200}
			case 2:
				return responsesUsageReply{text: "primary recovered turn 1", includeEncrypt: true, inputTokens: 80000, outputTokens: 200}
			case 3:
				// Total 83,800 > 83,616 while heuristic text estimate is only a few hundred tokens.
				return responsesUsageReply{text: "primary recovered turn 2", includeEncrypt: true, inputTokens: 83500, outputTokens: 300}
			default:
				return responsesUsageReply{text: "primary reply after compaction", includeEncrypt: true, inputTokens: 12000, outputTokens: 100}
			}
		})
		secondaryServer, secondaryGen, secondarySummary := newResponsesFixtureServer(t, "secondary-model", func(_ int, isSummary bool, _ map[string]any) responsesUsageReply {
			if isSummary {
				t.Error("secondary model unexpectedly summarized")
			}
			return responsesUsageReply{text: "secondary fallback reply", includeEncrypt: true, inputTokens: 42000, outputTokens: 150}
		})

		primary := newResponsesModel(t, "primary", "primary-model", "scope-primary", primaryServer.URL, window, "supported")
		secondary := newResponsesModel(t, "secondary", "secondary-model", "scope-secondary", secondaryServer.URL, window, "supported")

		c := core.Config{
			Store:      store,
			Selection:  core.ModelSelection{ID: "primary"},
			Budget:     core.BudgetPolicy{SafetyMargin: 4096},
			Retry:      core.RetryPolicy{MaxAttempts: 1},
			Compaction: core.CompactionPolicy{SystemPrompt: "summarize", ReserveTokens: reserve, KeepRecentTokens: 1},
			ResolveModel: func(_ context.Context, sel core.ModelSelection) (core.ResolvedModel, error) {
				switch sel.ID {
				case "primary":
					return core.ResolvedModel{Model: primary, Options: sel.Options}, nil
				case "secondary":
					return core.ResolvedModel{Model: secondary, Options: sel.Options}, nil
				default:
					return core.ResolvedModel{}, errors.New("unknown model: " + sel.ID)
				}
			},
			EstimateTokensReadOnly: func(ctx context.Context, m core.Model, r core.Request) (int, error) {
				return m.(interface {
					EstimateTokens(context.Context, core.Request) (int, error)
				}).EstimateTokens(ctx, r)
			},
		}

		s, err := core.NewSession(ctx, c, core.SessionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close(ctx)

		// 1. Primary establishes initial usage anchor.
		waitOK(t, start(t, s, "turn 1 on primary"))
		view, err := s.InspectContext(ctx)
		if err != nil || view.EstimatedInput != 50200 {
			t.Fatalf("turn 1 primary anchor: got %d want 50200 err=%v", view.EstimatedInput, err)
		}

		// 2. Switch to Secondary: Primary's usage must be discarded immediately before Secondary replies.
		if err := s.SelectModel(ctx, core.ModelSelection{ID: "secondary"}); err != nil {
			t.Fatal(err)
		}
		view, err = s.InspectContext(ctx)
		if err != nil || view.EstimatedInput >= 5000 {
			t.Fatalf("secondary reused primary usage before its own reply: got %d err=%v", view.EstimatedInput, err)
		}

		// Secondary replies with its own native reasoning+message; it must anchor immediately despite Primary's native items in history.
		waitOK(t, start(t, s, "turn 2 on secondary"))
		view, err = s.InspectContext(ctx)
		if err != nil || view.EstimatedInput != 42150 {
			t.Fatalf("secondary lost its own anchor with primary native history present: got %d want 42150 err=%v", view.EstimatedInput, err)
		}

		// 3. Switch back to Primary: Secondary's usage must be discarded before Primary's first recovered reply.
		if err := s.SelectModel(ctx, core.ModelSelection{ID: "primary"}); err != nil {
			t.Fatal(err)
		}
		view, err = s.InspectContext(ctx)
		if err != nil || view.EstimatedInput >= 5000 {
			t.Fatalf("primary reused secondary usage before its own recovered reply: got %d err=%v", view.EstimatedInput, err)
		}

		// Primary's first recovered turn establishes a fresh Primary anchor despite Secondary's native message staying in history.
		waitOK(t, start(t, s, "turn 3 back on primary"))
		view, err = s.InspectContext(ctx)
		if err != nil || view.EstimatedInput != 80200 {
			t.Fatalf("primary failed to re-anchor on recovered turn 1: got %d want 80200 err=%v", view.EstimatedInput, err)
		}

		// Reopen session to confirm the remapped anchor survives persistence reload.
		sid := s.ID()
		if err := s.Close(ctx); err != nil {
			t.Fatal(err)
		}
		s, err = core.OpenSession(ctx, c, sid)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close(ctx)
		view, err = s.InspectContext(ctx)
		if err != nil || view.EstimatedInput != 80200 {
			t.Fatalf("remapped primary anchor did not survive reopen: got %d want 80200 err=%v", view.EstimatedInput, err)
		}

		// Primary turn 2 crosses the auto-compaction threshold (83,800 > 83,616) while heuristic remains tiny.
		waitOK(t, start(t, s, "turn 4 pushes reported usage over threshold"))
		if primarySummary.Load() != 0 {
			t.Fatalf("compacted too early before crossing threshold: summaries=%d", primarySummary.Load())
		}
		view, err = s.InspectContext(ctx)
		if err != nil || view.EstimatedInput != 83800 {
			t.Fatalf("primary anchor lost on recovered turn 2: got %d want 83800 err=%v", view.EstimatedInput, err)
		}

		// Next turn must auto-compact BEFORE calling Primary for generation, and compaction must also use the remapped anchor.
		waitOK(t, start(t, s, "turn 5 must trigger automatic compaction"))
		if primarySummary.Load() != 1 || secondarySummary.Load() != 0 || primaryGen.Load() != 4 || secondaryGen.Load() != 1 {
			t.Fatalf("unexpected call counts: primaryGen=%d primarySummary=%d secondaryGen=%d secondarySummary=%d",
				primaryGen.Load(), primarySummary.Load(), secondaryGen.Load(), secondarySummary.Load())
		}
		var record *core.CompactionRecord
		for _, entry := range entries(s) {
			if entry.Compaction != nil {
				record = entry.Compaction
			}
		}
		if record == nil {
			t.Fatal("missing compaction entry after crossing reported usage threshold")
		}
		if record.InputTokens < 80200 {
			t.Fatalf("compaction budget lost remapped primary anchor and fell back to heuristic: input_tokens=%d", record.InputTokens)
		}
		// Post-compaction turn uses fresh reported usage from Primary.
		view, err = s.InspectContext(ctx)
		if err != nil || view.EstimatedInput != 12100 {
			t.Fatalf("post-compaction primary anchor mismatch: got %d want 12100 err=%v", view.EstimatedInput, err)
		}
	})
}

// Regression test: when an earlier foreign assistant message contains ONLY
// native reasoning, ProjectRequest omits the entire message (len(after) < len(before)),
// shifting every later message index left. Both measureContext and draftCompaction
// must remap the anchor index across that omission.
func TestUsageAnchorRemapsWhenProjectionOmitsForeignReasoningMessage(t *testing.T) {
	ctx := context.Background()
	const window = 100000
	const reserve = 16384

	primaryServer, primaryGen, primarySummary := newResponsesFixtureServer(t, "primary-model", func(call int, isSummary bool, _ map[string]any) responsesUsageReply {
		if isSummary {
			return responsesUsageReply{text: "summary after omitted reasoning message", inputTokens: 70200, outputTokens: 100}
		}
		switch call {
		case 1:
			// Selected for compaction summary; fits 70,100 + 13,107 + 4,096 <= 100,000.
			return responsesUsageReply{text: "primary reply 1", includeEncrypt: true, inputTokens: 70000, outputTokens: 100}
		case 2:
			// Retained in tail; 85,100 > 83,616 triggers auto-compaction on the next turn.
			return responsesUsageReply{text: "primary reply 2", includeEncrypt: true, inputTokens: 85000, outputTokens: 100}
		default:
			return responsesUsageReply{text: "primary reply after compact", includeEncrypt: true, inputTokens: 9000, outputTokens: 50}
		}
	})
	secondaryServer, _, _ := newResponsesFixtureServer(t, "secondary-model", func(_ int, _ bool, _ map[string]any) responsesUsageReply {
		return responsesUsageReply{reasoningOnly: true, inputTokens: 10000, outputTokens: 50}
	})

	primary := newResponsesModel(t, "primary", "primary-model", "scope-primary", primaryServer.URL, window, "supported")
	secondary := newResponsesModel(t, "secondary", "secondary-model", "scope-secondary", secondaryServer.URL, window, "supported")

	var rejectFullPrimaryEstimate atomic.Bool
	c := core.Config{
		Store:      memory.New(),
		Selection:  core.ModelSelection{ID: "secondary"},
		Budget:     core.BudgetPolicy{SafetyMargin: 4096},
		Retry:      core.RetryPolicy{MaxAttempts: 1},
		Compaction: core.CompactionPolicy{SystemPrompt: "summarize", ReserveTokens: reserve, KeepRecentTokens: 1},
		ResolveModel: func(_ context.Context, sel core.ModelSelection) (core.ResolvedModel, error) {
			if sel.ID == "primary" {
				return core.ResolvedModel{Model: primary, Options: sel.Options}, nil
			}
			return core.ResolvedModel{Model: secondary, Options: sel.Options}, nil
		},
		EstimateTokensReadOnly: func(ctx context.Context, m core.Model, r core.Request) (int, error) {
			if rejectFullPrimaryEstimate.Load() && m.Spec().ID == "primary" && strings.Contains(requestText(r), "sentinel-old-prompt") {
				return 0, errors.New("covered prefix was re-estimated after message-omitting projection")
			}
			return m.(interface {
				EstimateTokens(context.Context, core.Request) (int, error)
			}).EstimateTokens(ctx, r)
		},
	}

	s := newSession(t, newSessions(t, c), core.SessionOptions{})
	// Secondary emits a reasoning-only assistant message that Primary's projection will completely omit.
	waitOK(t, start(t, s, "sentinel-old-prompt"))

	if err := s.SelectModel(ctx, core.ModelSelection{ID: "primary"}); err != nil {
		t.Fatal(err)
	}
	waitOK(t, start(t, s, "primary turn 1"))

	// Now Primary has an anchor whose raw index was shifted left by the omitted foreign message.
	rejectFullPrimaryEstimate.Store(true)
	view, err := s.InspectContext(ctx)
	if err != nil || view.EstimatedInput != 70100 {
		t.Fatalf("shifted anchor was not remapped on turn 1: got %d want 70100 err=%v", view.EstimatedInput, err)
	}

	// Turn 2 stays anchored without re-estimating the covered prefix and crosses the threshold (85,100 > 83,616).
	waitOK(t, start(t, s, "primary turn 2"))
	view, err = s.InspectContext(ctx)
	if err != nil || view.EstimatedInput != 85100 {
		t.Fatalf("shifted anchor was not remapped on turn 2: got %d want 85100 err=%v", view.EstimatedInput, err)
	}

	// Turn 3 must auto-compact immediately using the shifted anchor AND summarize using Primary turn 1's shifted anchor,
	// never re-estimating "sentinel-old-prompt".
	waitOK(t, start(t, s, "primary turn 3 triggers compact"))
	if primarySummary.Load() != 1 || primaryGen.Load() != 3 {
		t.Fatalf("expected auto-compaction on shifted anchor: gen=%d summary=%d", primaryGen.Load(), primarySummary.Load())
	}
	var record *core.CompactionRecord
	for _, entry := range entries(s) {
		if entry.Compaction != nil {
			record = entry.Compaction
		}
	}
	if record == nil || record.InputTokens < 70100 || record.InputTokens >= 80000 {
		t.Fatalf("compaction lost shifted anchor: %+v", record)
	}
}

// Regression test: a non-vision model replaces historical images with text
// placeholders on every turn (!sameRequestMessages is always true). Its own
// reported usage anchor must survive that projection for inspection, automatic
// compaction, and manual compaction.
func TestUsageAnchorAndAutoCompactionSurviveNonVisionImageProjection(t *testing.T) {
	ctx := context.Background()
	const window = 100000
	const reserve = 16384

	for _, mode := range []string{"auto_compact", "manual_compact"} {
		t.Run(mode, func(t *testing.T) {
			server, genCalls, summaryCalls := newResponsesFixtureServer(t, "text-only-model", func(call int, isSummary bool, _ map[string]any) responsesUsageReply {
				if isSummary {
					return responsesUsageReply{text: "summary after non-vision image history", inputTokens: 70500, outputTokens: 80}
				}
				switch call {
				case 1:
					// Fits compaction budget: 70,200 + 13,107 + 4,096 <= 100,000.
					return responsesUsageReply{text: "handled text-only turn 1", inputTokens: 70000, outputTokens: 200}
				case 2:
					// Crosses auto-compaction threshold (85,200 > 83,616) while heuristic remains tiny.
					return responsesUsageReply{text: "handled text-only turn 2", inputTokens: 85000, outputTokens: 200}
				default:
					return responsesUsageReply{text: "handled post-compact turn", inputTokens: 5000, outputTokens: 60}
				}
			})
			nonVision := newResponsesModel(t, "text-only", "text-only-model", "scope-text", server.URL, window, "unsupported")

			c := core.Config{
				Store:     memory.New(),
				Selection: core.ModelSelection{ID: "text-only"},
				Budget:    core.BudgetPolicy{SafetyMargin: 4096},
				Retry:     core.RetryPolicy{MaxAttempts: 1},
				Compaction: core.CompactionPolicy{
					Disabled:         mode == "manual_compact",
					SystemPrompt:     "summarize",
					ReserveTokens:    reserve,
					KeepRecentTokens: 1,
				},
				ResolveModel: func(_ context.Context, sel core.ModelSelection) (core.ResolvedModel, error) {
					return core.ResolvedModel{Model: nonVision, Options: sel.Options}, nil
				},
				EstimateTokensReadOnly: func(ctx context.Context, m core.Model, r core.Request) (int, error) {
					return m.(interface {
						EstimateTokens(context.Context, core.Request) (int, error)
					}).EstimateTokens(ctx, r)
				},
			}

			s := newSession(t, newSessions(t, c), core.SessionOptions{})
			imageMsg := core.Message{
				Role: core.RoleUser,
				Content: []core.Content{
					{Type: "text", Text: "check this screenshot"},
					{Type: "image", MediaType: "image/png", Data: json.RawMessage(`"eA=="`)},
				},
			}
			res, err := s.Prompt(ctx, core.Input{ID: "img-turn-1", Message: imageMsg})
			if err != nil {
				t.Fatal(err)
			}
			waitOK(t, res.Run)

			view, err := s.InspectContext(ctx)
			if err != nil || view.EstimatedInput != 70200 {
				t.Fatalf("non-vision image projection cleared reported usage anchor: got %d want 70200 err=%v", view.EstimatedInput, err)
			}

			if mode == "manual_compact" {
				if _, err := inject(s, ctx, []core.Message{snapshotMessage("recent tail")}); err != nil {
					t.Fatal(err)
				}
				rec, err := s.Compact(ctx, "")
				if err != nil || rec.InputTokens < 70200 || rec.InputTokens >= 80000 {
					t.Fatalf("manual compaction lost non-vision reported usage anchor: rec=%+v err=%v", rec, err)
				}
				return
			}

			waitOK(t, start(t, s, "turn 2 pushes non-vision reported usage over threshold"))
			view, err = s.InspectContext(ctx)
			if err != nil || view.EstimatedInput != 85200 {
				t.Fatalf("non-vision image projection lost anchor on turn 2: got %d want 85200 err=%v", view.EstimatedInput, err)
			}
			waitOK(t, start(t, s, "turn 3 must auto-compact"))
			if summaryCalls.Load() != 1 || genCalls.Load() != 3 {
				t.Fatalf("non-vision session did not auto-compact using reported anchor: gen=%d summary=%d", genCalls.Load(), summaryCalls.Load())
			}
			var record *core.CompactionRecord
			for _, entry := range entries(s) {
				if entry.Compaction != nil {
					record = entry.Compaction
				}
			}
			if record == nil || record.InputTokens < 70200 || record.InputTokens >= 80000 {
				t.Fatalf("non-vision auto-compaction lost anchor in summary budget: %+v", record)
			}
		})
	}
}

// Safety guards: remapping must never accept stale usage when PrepareRequest
// changes the projected prefix after the anchor was recorded, drops the anchor
// itself, or switches to a different model; and duplicate later assistant
// messages with missing usage must not shadow an earlier valid shifted anchor.
func TestRemappedUsageAnchorStillInvalidatesOnPrefixChangeOrAnchorDrop(t *testing.T) {
	t.Run("prefix_mutated_after_anchor", func(t *testing.T) {
		ctx := context.Background()
		var mutate atomic.Bool
		base := model(func(_ context.Context, _ int, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
			reply := answer("anchored reply")
			reply.Usage = core.Usage{Available: true, InputTokens: 50000, OutputTokens: 100}
			return reply, nil
		})
		base.estimator = contentEstimate
		m := preparedModel{testModel: base, prepare: func(_ context.Context, r core.Request) (core.Request, error) {
			r.Messages = append([]core.Message(nil), r.Messages...)
			r.Messages[0].Content = append([]core.Content(nil), r.Messages[0].Content...)
			if mutate.Load() {
				r.Messages[0].Content[0].Text += " [changed]"
			} else {
				r.Messages[0].Content[0].Text += " [normalized]"
			}
			return r, nil
		}}
		s := newSession(t, newSessions(t, testConfig(m, memory.New())), core.SessionOptions{})
		waitOK(t, start(t, s, "hello"))
		view, err := s.InspectContext(ctx)
		if err != nil || view.EstimatedInput != 50100 {
			t.Fatalf("deterministic projection lost anchor: got %d want 50100 err=%v", view.EstimatedInput, err)
		}
		mutate.Store(true)
		view, err = s.InspectContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := contentEstimate(view.Request)
		if view.EstimatedInput != want {
			t.Fatalf("mutated projected prefix reused stale anchor: got %d want %d", view.EstimatedInput, want)
		}
	})

	t.Run("anchor_message_dropped_by_projection", func(t *testing.T) {
		ctx := context.Background()
		var dropAnchor atomic.Bool
		base := model(func(_ context.Context, _ int, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
			reply := answer("anchored reply")
			reply.Usage = core.Usage{Available: true, InputTokens: 50000, OutputTokens: 100}
			return reply, nil
		})
		base.estimator = contentEstimate
		m := preparedModel{testModel: base, prepare: func(_ context.Context, r core.Request) (core.Request, error) {
			if dropAnchor.Load() && len(r.Messages) > 1 {
				r.Messages = append([]core.Message(nil), r.Messages[:1]...)
			}
			return r, nil
		}}
		s := newSession(t, newSessions(t, testConfig(m, memory.New())), core.SessionOptions{})
		waitOK(t, start(t, s, "hello"))
		dropAnchor.Store(true)
		view, err := s.InspectContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := contentEstimate(view.Request)
		if view.EstimatedInput != want {
			t.Fatalf("dropped anchor reused stale usage: got %d want %d", view.EstimatedInput, want)
		}
	})

	t.Run("shifted_anchor_with_identical_later_incomplete_usage_reply", func(t *testing.T) {
		ctx := context.Background()
		var rejectOld atomic.Bool
		base := model(func(_ context.Context, n int, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
			if n == 1 {
				return core.Reply{Message: core.Message{Role: core.RoleAssistant, Content: []core.Content{{Type: "reasoning", Text: "drop me"}}, FinishReason: core.FinishStop}}, nil
			}
			reply := answer("identical-reply")
			if n == 2 {
				reply.Usage = core.Usage{Available: true, InputTokens: 50000, OutputTokens: 100}
			} else {
				reply.Usage = core.Usage{Available: true, InputMissing: true, InputTokens: 99999, OutputTokens: 10}
			}
			return reply, nil
		})
		base.estimator = func(r core.Request) (int, error) {
			if rejectOld.Load() && strings.Contains(requestText(r), "old-covered-history") {
				return 0, errors.New("old covered history was re-estimated")
			}
			return contentEstimate(r)
		}
		m := preparedModel{testModel: base, prepare: func(_ context.Context, r core.Request) (core.Request, error) {
			out := make([]core.Message, 0, len(r.Messages))
			for _, msg := range r.Messages {
				if msg.Role == core.RoleAssistant && len(msg.Content) == 1 && msg.Content[0].Type == "reasoning" {
					continue
				}
				out = append(out, msg)
			}
			r.Messages = out
			return r, nil
		}}
		s := newSession(t, newSessions(t, testConfig(m, memory.New())), core.SessionOptions{})
		waitOK(t, start(t, s, "old-covered-history"))
		waitOK(t, start(t, s, "second"))
		rejectOld.Store(true)
		waitOK(t, start(t, s, "third"))
		view, err := s.InspectContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Anchor is the 2nd assistant (projected index 2); tail is messages[3:] ("third" + "identical-reply").
		tail, _ := contentEstimate(core.Request{Messages: view.Request.Messages[3:]})
		want := 50100 + tail - 10
		if view.EstimatedInput != want {
			t.Fatalf("shifted anchor shadowed by identical later incomplete-usage reply: got %d want %d", view.EstimatedInput, want)
		}
	})
}
