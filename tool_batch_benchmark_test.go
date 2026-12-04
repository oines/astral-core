package astral_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	core "github.com/oines/astral-core"
	"github.com/oines/astral-core/store/sqlite"
)

func BenchmarkParallelToolBatch20(b *testing.B) {
	ctx := context.Background()
	st, err := sqlite.Open(filepath.Join(b.TempDir(), "batch.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	body := strings.Repeat("x", 256<<10)
	content := make([]core.Content, 20)
	for i := range content {
		content[i] = core.Content{Type: "tool_call", ToolCall: &core.ToolCall{
			ID: fmt.Sprintf("call-%d", i), Name: "large_result", Arguments: json.RawMessage(`{}`),
		}}
	}
	model := core.ModelFunc{Specification: core.ModelSpec{ID: "batch", ContextWindow: 10_000_000, MaxOutputTokens: 8192},
		Generate: func(context.Context, core.Request, func(core.ModelEvent)) (core.Reply, error) {
			return core.Reply{Message: core.Message{Role: core.RoleAssistant, Content: content, FinishReason: core.FinishToolCalls}}, nil
		}}
	tool := core.ToolFunc{Spec: core.ToolDefinition{Name: "large_result", Parameters: json.RawMessage(`{"type":"object"}`)},
		Run: func(_ context.Context, inv core.Invocation, _ func(core.ToolProgress)) (core.ToolExecution, error) {
			return core.ToolExecution{Result: &core.ToolResult{Content: core.Text(body[:len(body)-len(inv.Call.ID)] + inv.Call.ID), Outcome: core.OutcomeSucceeded, Terminate: true}}, nil
		}}
	b.ReportAllocs()
	b.SetBytes(20 * 256 << 10)
	b.ResetTimer()
	for i := range b.N {
		b.StopTimer()
		session, err := core.NewSession(ctx, core.Config{Store: st, Model: model, Tools: []core.Tool{tool},
			MaxParallelTools: 20, MaxContextBytes: 16 << 20,
			EstimateTokens: func(context.Context, core.Model, core.Request) (int, error) { return 4096, nil },
		}, core.SessionOptions{ID: fmt.Sprintf("batch-%d", i)})
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		started, err := session.Prompt(ctx, core.Input{ID: "run", Message: core.User("Return 20 complete tool results.")})
		if err != nil {
			b.Fatal(err)
		}
		if result, err := started.Run.Wait(ctx); err != nil || result.Status != "completed" {
			b.Fatalf("run: %+v %v", result, err)
		}
		b.StopTimer()
		results, err := st.Scan(ctx, session.RolloutID(), core.Query{Kind: core.EntryToolResult, Limit: 20, MaxBytes: 16 << 20})
		if err != nil || len(results.Records) != 20 {
			b.Fatalf("committed tool results: %d %v", len(results.Records), err)
		}
		for _, record := range results.Records {
			if len(record.Entry.Tool.Result.Content[0].Text) != len(body) {
				b.Fatal("tool result did not retain its complete payload")
			}
		}
		results = core.Page{}
		runtime.GC()
		var memory runtime.MemStats
		runtime.ReadMemStats(&memory)
		b.ReportMetric(float64(memory.HeapAlloc), "live-B")
		if err := session.Close(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
