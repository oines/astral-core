package integration_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	astral "github.com/oines/astral-core"

	"github.com/oines/astral-core/store/memory"
)

func TestHugeSingleResultReportsDeliveryFailureWithoutCompacting(t *testing.T) {
	var effects, summaries atomic.Int32
	large := strings.Repeat("output", 50000)
	m := model(func(_ context.Context, n int, r astral.Request, _ func(astral.ModelEvent)) (astral.Reply, error) {
		if r.SystemPrompt == "summarize" {
			summaries.Add(1)
			return answer("summary"), nil
		}
		if n == 1 {
			return calls(call("c", "large", `{"value":"x"}`)), nil
		}
		return answer("done"), nil
	})
	m.spec.ContextWindow = 2500
	m.spec.MaxOutputTokens = 100
	c := testConfig(m, memory.New())
	c.Compaction = astral.CompactionPolicy{SystemPrompt: "summarize", KeepRecentTokens: 1, ReserveTokens: 100}
	c.Tools = []astral.Tool{tool("large", func(context.Context, astral.Invocation, func(astral.ToolProgress)) (astral.ToolExecution, error) {
		effects.Add(1)
		return astral.ToolExecution{Result: &astral.ToolResult{Content: astral.Text(large), Artifact: "artifact://output"}}, nil
	})}
	s := newSession(t, newSessions(t, c), astral.SessionOptions{})
	waitOK(t, start(t, s, "go"))
	results := toolResults(s)
	if len(results) != 1 || results[0].Code != "result_too_large" || results[0].Outcome != astral.OutcomeSucceeded || !results[0].IsError || results[0].Artifact != "artifact://output" {
		t.Fatalf("incorrect result: %+v", results)
	}
	if summaries.Load() != 0 || effects.Load() != 1 || strings.Contains(results[0].Content[0].Text, large) {
		t.Fatal("single oversized result compacted, replayed or stored raw")
	}
}

func contentEstimate(r astral.Request) (int, error) {
	count := 10 + len(r.SystemPrompt) + len(r.Tools)*10
	for _, m := range r.Messages {
		count += 3
		for _, part := range m.Content {
			count += len(part.Text)
		}
		for _, call := range m.ToolCalls() {
			count += len(call.Arguments) + 10
		}
	}
	return count, nil
}

func TestAggregateResultPressureDoesNotRelabelIndividualSuccess(t *testing.T) {
	m := model(func(_ context.Context, n int, _ astral.Request, _ func(astral.ModelEvent)) (astral.Reply, error) {
		if n == 1 {
			return calls(call("a", "large", `{"value":"a"}`), call("b", "large", `{"value":"b"}`)), nil
		}
		return answer("should not fit"), nil
	})
	m.spec.ContextWindow = 1500
	m.spec.MaxOutputTokens = 100
	m.estimator = contentEstimate
	c := testConfig(m, memory.New())
	c.Tools = []astral.Tool{tool("large", func(context.Context, astral.Invocation, func(astral.ToolProgress)) (astral.ToolExecution, error) {
		return astral.ToolExecution{Result: &astral.ToolResult{Content: astral.Text(strings.Repeat("x", 1000))}}, nil
	})}
	s := newSession(t, newSessions(t, c), astral.SessionOptions{})
	_, err := wait(t, start(t, s, "go"))
	if !errors.Is(err, astral.ErrBudget) {
		t.Fatalf("expected aggregate budget error: %v", err)
	}
	if len(m.observed()) != 1 {
		t.Fatal("known-overflow request sent")
	}
	for _, r := range toolResults(s) {
		if r.IsError || r.Outcome != astral.OutcomeSucceeded {
			t.Fatal("normal output was mislabeled")
		}
	}
}

func TestAutomaticCompactionUsesCompleteBatchAndRechecksBudget(t *testing.T) {
	for _, oversize := range []bool{false, true} {
		t.Run(map[bool]string{false: "fits", true: "summary_makes_no_progress"}[oversize], func(t *testing.T) {
			var normalCalls, summaryCalls atomic.Int32
			m := model(func(context.Context, int, astral.Request, func(astral.ModelEvent)) (astral.Reply, error) {
				n := normalCalls.Add(1)
				if n == 1 {
					return answer("old answer"), nil
				}
				if n == 2 {
					return calls(call("c", "echo", `{"value":"`+strings.Repeat("r", 400)+`"}`)), nil
				}
				return answer("done"), nil
			})
			m.spec.ContextWindow = 1500
			m.spec.MaxOutputTokens = 100
			m.estimator = contentEstimate
			summary := model(func(context.Context, int, astral.Request, func(astral.ModelEvent)) (astral.Reply, error) {
				summaryCalls.Add(1)
				if oversize {
					return answer(strings.Repeat("s", 2000)), nil
				}
				return answer("compressed old work"), nil
			})
			summary.spec.ID = "summary"
			c := testConfig(m, memory.New())
			c.Tools = []astral.Tool{echoTool(nil)}
			c.Compaction = astral.CompactionPolicy{ModelID: "summary", KeepRecentTokens: 1, OutputTokens: 100, ReserveTokens: 100}
			c.ResolveModel = func(_ context.Context, selection astral.ModelSelection) (astral.ResolvedModel, error) {
				return astral.ResolvedModel{Model: summary, Options: selection.Options}, nil
			}
			s := newSession(t, newSessions(t, c), astral.SessionOptions{})
			waitOK(t, start(t, s, strings.Repeat("a", 400)))
			_, err := wait(t, start(t, s, strings.Repeat("b", 400)))
			if oversize {
				if !errors.Is(err, astral.ErrBudget) {
					t.Fatalf("summary budget not rechecked: %v", err)
				}
				if normalCalls.Load() != 2 {
					t.Fatal("known overflowing request sent")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if normalCalls.Load() != 3 {
					t.Fatal("did not continue")
				}
				view, err := s.InspectContext(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if view.Request.Messages[0].ContextKind != "summary" {
					t.Fatal("summary missing")
				}
				if len(texts(view.Request.Messages, astral.RoleTool)) != 1 {
					t.Fatal("tool result dropped")
				}
			}
			if summaryCalls.Load() != 1 {
				t.Fatalf("unbounded compaction: %d", summaryCalls.Load())
			}
		})
	}
}

func largeHistory(t *testing.T, normal *testModel, summary *testModel, large string, withEnvironment bool) (*astral.Session, string) {
	t.Helper()
	c := testConfig(normal, memory.New())
	c.Tools = []astral.Tool{tool("large", func(context.Context, astral.Invocation, func(astral.ToolProgress)) (astral.ToolExecution, error) {
		return astral.ToolExecution{Result: &astral.ToolResult{Content: astral.Text(large)}}, nil
	})}
	c.Compaction = astral.CompactionPolicy{ModelID: summary.spec.ID, KeepRecentTokens: 1, OutputTokens: 128}
	c.ResolveModel = func(_ context.Context, selection astral.ModelSelection) (astral.ResolvedModel, error) {
		return astral.ResolvedModel{Model: summary, Options: selection.Options}, nil
	}
	options := astral.SessionOptions{}
	s := newSession(t, newSessions(t, c), options)
	if withEnvironment {
		if _, err := inject(s, context.Background(), []astral.Message{{Role: astral.RoleDeveloper, ContextKind: "environment", Content: astral.Text("Working directory: /exact/path\nBuild guide: /skills/build/SKILL.md")}}); err != nil {
			t.Fatal(err)
		}
	}
	waitOK(t, start(t, s, "work"))
	var userID string
	for _, e := range entries(s) {
		if e.Message != nil && e.Message.Role == astral.RoleUser {
			userID = e.ID
			break
		}
	}
	return s, userID
}

func TestCompactionKeepsNativeInputAndSummarizesContextNormally(t *testing.T) {
	large := strings.Repeat("full-tool-output-", 20000)
	normal := model(func(_ context.Context, n int, _ astral.Request, _ func(astral.ModelEvent)) (astral.Reply, error) {
		if n == 1 {
			return calls(call("c", "large", `{"value":"x"}`)), nil
		}
		if n == 3 {
			return calls(call("new-a", "large", `{"value":"a"}`), call("new-b", "large", `{"value":"b"}`)), nil
		}
		return answer("recent answer"), nil
	})
	summary := model(func(_ context.Context, _ int, r astral.Request, _ func(astral.ModelEvent)) (astral.Reply, error) {
		if len(r.Tools) != 0 || !strings.Contains(requestText(r), large) {
			return astral.Reply{}, errors.New("fitting full input was cropped")
		}
		return answer("summary of completed work"), nil
	})
	summary.spec.ID = "summary"
	s, userID := largeHistory(t, normal, summary, large, true)
	before := historyOf(s)
	beforeContext, err := s.InspectContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	record, err := s.Compact(context.Background(), "preserve exact identifiers")
	if err != nil {
		t.Fatal(err)
	}
	request := summary.observed()[0]
	// The last ordinary answer is retained; the selected native messages are
	// followed only by the summarization instruction, without a history ledger.
	if !reflect.DeepEqual(request.Messages[:len(request.Messages)-1], beforeContext.Request.Messages[:len(beforeContext.Request.Messages)-1]) {
		t.Fatal("summary request changed the selected native conversation")
	}
	instruction := request.Messages[len(request.Messages)-1].Content[0].Text
	if strings.Contains(instruction, "Source manifest") || !strings.Contains(instruction, "preserve exact identifiers") {
		t.Fatal("summary instruction contains a ledger or lost the requested focus")
	}
	for _, entry := range before.Entries {
		if strings.Contains(instruction, entry.ID) {
			t.Fatal("internal history ID leaked into summary instruction")
		}
	}
	after := historyOf(s)
	if !reflect.DeepEqual(before.Entries, after.Entries[:len(before.Entries)]) {
		t.Fatal("raw history rewritten")
	}
	if record.Summary != "summary of completed work" {
		t.Fatal("wrong summary")
	}
	if after.Version != before.Version+3 {
		t.Fatalf("request, response and checkpoint commits missing: %d -> %d", before.Version, after.Version)
	}
	if after.Entries[len(after.Entries)-1].Kind != astral.EntryCompaction {
		t.Fatal("unexpected context reassertion")
	}
	view, err := s.InspectContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if view.Request.Messages[0].ContextKind != "summary" {
		t.Fatal("summary lost")
	}
	for _, m := range view.Request.Messages {
		if m.ContextKind == "environment" {
			t.Fatal("environment context was pinned")
		}
	}
	fork, err := s.Fork(context.Background(), userID, astral.ForkOptions{ID: "budget-child"})
	if err != nil {
		t.Fatal(err)
	}
	forkView, err := fork.InspectContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range forkView.Request.Messages {
		if message.ContextKind == "summary" {
			t.Fatal("future summary leaked into fork")
		}
	}

	waitOK(t, start(t, s, "continue work after the first compaction"))
	if _, err := s.Compact(context.Background(), "keep unresolved work"); err != nil {
		t.Fatal(err)
	}
	requests := summary.observed()
	if len(requests) != 2 {
		t.Fatalf("expected one summary request per compaction, got %d", len(requests))
	}
	updated := requests[1]
	wantRoles := []astral.Role{astral.RoleUser, astral.RoleUser, astral.RoleAssistant, astral.RoleUser, astral.RoleUser, astral.RoleAssistant, astral.RoleTool, astral.RoleTool, astral.RoleUser}
	if len(updated.Messages) != len(wantRoles) {
		t.Fatalf("unexpected updated summary sequence: %d messages", len(updated.Messages))
	}
	for i, role := range wantRoles {
		if updated.Messages[i].Role != role {
			t.Fatalf("summary message %d has role %s, want %s", i, updated.Messages[i].Role, role)
		}
	}
	previous := updated.Messages[0]
	if previous.ContextKind != "summary" || !reflect.DeepEqual(previous.Content, astral.Text(record.Summary)) {
		t.Fatal("subsequent compaction lost the previous summary")
	}
	if updated.Messages[1].ContextKind != "compaction.boundary" || !reflect.DeepEqual(updated.Messages[1].Content, astral.Text(astral.DefaultCompactionBoundaryNotice)) {
		t.Fatal("subsequent compaction lost the truncation boundary notice")
	}
	if !reflect.DeepEqual(updated.Messages[2].Content, astral.Text("recent answer")) || updated.Messages[3].ContextKind != "compaction.history_end" || !reflect.DeepEqual(updated.Messages[4].Content, astral.Text("continue work after the first compaction")) {
		t.Fatal("subsequent compaction reordered retained and new conversation")
	}
	wantCalls := []astral.ToolCall{call("new-a", "large", `{"value":"a"}`), call("new-b", "large", `{"value":"b"}`)}
	if !reflect.DeepEqual(updated.Messages[5].ToolCalls(), wantCalls) {
		t.Fatal("subsequent compaction changed tool calls, arguments or order")
	}
	for i, call := range wantCalls {
		result := updated.Messages[6+i]
		if result.ToolCallID != call.ID || result.Name != call.Name || !reflect.DeepEqual(result.Content, astral.Text(large)) {
			t.Fatal("subsequent compaction lost a full tool result or its position after the corresponding calls")
		}
	}
	updateInstruction := updated.Messages[len(updated.Messages)-1].Content[0].Text
	if !strings.Contains(updateInstruction, "previous summary") || !strings.Contains(updateInstruction, "keep unresolved work") {
		t.Fatal("subsequent compaction lost the update instruction or requested focus")
	}
}

func TestCompactionTrimsOnlyToolCopiesForSmallerSummarizer(t *testing.T) {
	large := strings.Repeat("large-tool-output-", 10000)
	normal := model(func(_ context.Context, n int, _ astral.Request, _ func(astral.ModelEvent)) (astral.Reply, error) {
		if n == 1 {
			return calls(call("c", "large", `{"value":"x"}`)), nil
		}
		return answer("recent"), nil
	})
	summary := model(func(_ context.Context, _ int, r astral.Request, _ func(astral.ModelEvent)) (astral.Reply, error) {
		for _, message := range r.Messages {
			if message.Role == astral.RoleTool && message.ToolCallID == "c" && message.Name == "large" && !message.IsError && strings.Contains(message.Content[0].Text, "shortened for summary") {
				return answer("small summary"), nil
			}
		}
		return astral.Reply{}, errors.New("summary input lost native tool identity, status or trim marker")
	})
	summary.spec = astral.ModelSpec{ID: "small-summary", ContextWindow: 2000, MaxOutputTokens: 200}
	s, _ := largeHistory(t, normal, summary, large, false)
	before := toolResults(s)[0].Content[0].Text
	if _, err := s.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if before != toolResults(s)[0].Content[0].Text || before != large {
		t.Fatal("raw tool output cropped")
	}
}

func TestUntrimmableSummaryInputFailsWithoutChangingHistory(t *testing.T) {
	normal := model(func(context.Context, int, astral.Request, func(astral.ModelEvent)) (astral.Reply, error) {
		return answer("recent"), nil
	})
	summary := model(func(context.Context, int, astral.Request, func(astral.ModelEvent)) (astral.Reply, error) {
		return answer("must not call"), nil
	})
	summary.spec = astral.ModelSpec{ID: "small", ContextWindow: 1000, MaxOutputTokens: 100}
	c := testConfig(normal, memory.New())
	c.Compaction = astral.CompactionPolicy{ModelID: "small", KeepRecentTokens: 1, OutputTokens: 100}
	c.ResolveModel = func(_ context.Context, selection astral.ModelSelection) (astral.ResolvedModel, error) {
		return astral.ResolvedModel{Model: summary, Options: selection.Options}, nil
	}
	s := newSession(t, newSessions(t, c), astral.SessionOptions{})
	waitOK(t, start(t, s, strings.Repeat("user input", 10000)))
	before := historyOf(s)
	if _, err := s.Compact(context.Background(), ""); !errors.Is(err, astral.ErrCompactionInputTooLarge) {
		t.Fatalf("error: %v", err)
	}
	if !reflect.DeepEqual(before, historyOf(s)) || len(summary.observed()) != 0 {
		t.Fatal("oversized summary request changed state or reached provider")
	}
}

func TestFailedSummaryDoesNotCommitCheckpoint(t *testing.T) {
	normal := model(func(_ context.Context, n int, _ astral.Request, _ func(astral.ModelEvent)) (astral.Reply, error) {
		if n == 1 {
			return calls(call("c", "large", `{"value":"x"}`)), nil
		}
		return answer("recent"), nil
	})
	summary := model(func(context.Context, int, astral.Request, func(astral.ModelEvent)) (astral.Reply, error) {
		r := answer(" ")
		r.Message.Content = append(r.Message.Content, astral.Content{Type: "reasoning", Text: "private"})
		r.Message.FinishReason = astral.FinishLength
		return r, nil
	})
	summary.spec.ID = "summary"
	s, _ := largeHistory(t, normal, summary, strings.Repeat("x", 1000), false)
	head := s.Head()
	if _, err := s.Compact(context.Background(), ""); !errors.Is(err, astral.ErrIncompleteResponse) {
		t.Fatalf("incomplete summary accepted: %v", err)
	}
	if s.Head() != head {
		t.Fatal("failed summary changed history head")
	}
	for _, e := range entries(s) {
		if e.Kind == astral.EntryCompaction {
			t.Fatal("failed summary checkpoint committed")
		}
	}
}

func requestText(r astral.Request) string {
	var parts []string
	for _, m := range r.Messages {
		for _, p := range m.Content {
			if p.Type == "text" {
				parts = append(parts, p.Text)
			}
		}
	}
	return strings.Join(parts, "\n")
}
