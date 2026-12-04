package tests_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"

	core "github.com/oines/astral-core"
	models "github.com/oines/astral-core/models"
	"github.com/oines/astral-core/models/provider/anthropic"
	"github.com/oines/astral-core/models/provider/openai/completions"
	"github.com/oines/astral-core/models/provider/openai/responses"
)

type sseFixture string

func (s sseFixture) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(s)))}, nil
}

const streamPayloadBytes = 200 * 1024

// Each stream contains 200 KiB each of answer text, reasoning, and tool input.
// The in-memory HTTP transport makes the provider SSE path reproducible without
// model credentials, network timing, or SSE fixture generation in the timer.
func BenchmarkProviderStream200KiB(b *testing.B) {
	for _, provider := range []string{"chat", "responses", "anthropic"} {
		b.Run(provider, func(b *testing.B) {
			streaming := true
			config := models.Config{Model: "fixture", Streaming: &streaming,
				HTTPClient: &http.Client{Transport: providerStreamFixture(provider)}}
			var m core.Model
			var err error
			switch provider {
			case "chat":
				m, err = completions.New(config)
			case "responses":
				m, err = responses.New(config)
			case "anthropic":
				m, err = anthropic.New(config)
			}
			if err != nil {
				b.Fatal(err)
			}
			req := core.Request{ModelID: "fixture", MaxOutputTokens: 4096, Messages: []core.Message{core.User("test")}}
			b.ReportAllocs()
			b.SetBytes(3 * streamPayloadBytes)
			for b.Loop() {
				reply, err := m.Stream(b.Context(), req, nil)
				if err != nil {
					b.Fatal(err)
				}
				parts, calls := reply.Message.Content, reply.Message.ToolCalls()
				if len(parts) != 3 || len(parts[0].Text) != streamPayloadBytes || len(parts[1].Text) != streamPayloadBytes ||
					len(calls) != 1 || len(calls[0].Arguments) != streamPayloadBytes+len(`{"value":""}`) {
					b.Fatal("stream changed its reconstructed payload")
				}
			}
			runtime.GC()
			var mem runtime.MemStats
			runtime.ReadMemStats(&mem)
			b.ReportMetric(float64(mem.HeapAlloc), "postGC-B")
		})
	}
}

func providerStreamFixture(provider string) sseFixture {
	var wire strings.Builder
	send := func(format string, args ...any) {
		fmt.Fprintf(&wire, "data: "+format+"\n\n", args...)
	}
	const fragmentBytes = 256
	fragment := strings.Repeat("x", fragmentBytes)
	full := strings.Repeat(fragment, streamPayloadBytes/fragmentBytes)
	for i := 0; i < streamPayloadBytes/fragmentBytes; i++ {
		argument := fragment
		if i == 0 {
			argument = `{"value":"` + argument
		}
		if i == streamPayloadBytes/fragmentBytes-1 {
			argument += `"}`
		}
		argumentJSON, _ := json.Marshal(argument)
		switch provider {
		case "chat":
			send(`{"choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.text","text":%q}],"content":%q,"tool_calls":[{"index":0,"id":"call","function":{"name":"lookup","arguments":%s}}]}}]}`, fragment, fragment, argumentJSON)
		case "responses":
			if i == 0 {
				send(`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"thought"}}`)
				send(`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"message"}}`)
				send(`{"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"tool","call_id":"call","name":"lookup"}}`)
			}
			send(`{"type":"response.reasoning_summary_text.delta","output_index":0,"delta":%q}`, fragment)
			send(`{"type":"response.output_text.delta","output_index":1,"delta":%q}`, fragment)
			send(`{"type":"response.function_call_arguments.delta","output_index":2,"delta":%s}`, argumentJSON)
		case "anthropic":
			if i == 0 {
				send(`{"type":"message_start","message":{"role":"assistant","content":[]}}`)
				send(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","signature":"fixture-signature"}}`)
				send(`{"type":"content_block_start","index":1,"content_block":{"type":"text"}}`)
				send(`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call","name":"lookup","input":{}}}`)
			}
			send(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":%q}}`, fragment)
			send(`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":%q}}`, fragment)
			send(`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":%s}}`, argumentJSON)
		}
	}
	switch provider {
	case "chat":
		send(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
		send(`[DONE]`)
	case "responses":
		argumentJSON, _ := json.Marshal(`{"value":"` + full + `"}`)
		send(`{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","id":"thought","summary":[{"text":%q}]},{"type":"message","id":"message","content":[{"type":"output_text","text":%q}]},{"type":"function_call","id":"tool","call_id":"call","name":"lookup","arguments":%s}]}}`, full, full, argumentJSON)
	case "anthropic":
		for i := range 3 {
			send(`{"type":"content_block_stop","index":%d}`, i)
		}
		send(`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`)
		send(`{"type":"message_stop"}`)
	}
	return sseFixture(wire.String())
}
