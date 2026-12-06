package client

import (
	"encoding/json"
	"strings"
	"testing"

	core "github.com/oines/astral-core"
	models "github.com/oines/astral-core/models"
)

func TestContentEstimateIgnoresImageBytesAndCountsTextAndTools(t *testing.T) {
	c := &Client{}
	empty, err := c.Estimate(core.Request{})
	if err != nil {
		t.Fatal(err)
	}
	request := core.Request{Messages: []core.Message{core.User(strings.Repeat("a", 400))}}
	text, err := c.Estimate(request)
	if err != nil || text-empty != 106 {
		t.Fatalf("text=%d empty=%d err=%v", text, empty, err)
	}
	request.Messages[0].Content = core.Text(strings.Repeat("中", 100))
	chinese, _ := c.Estimate(request)
	if chinese != text {
		t.Fatalf("Chinese fallback underestimated: got %d want %d", chinese, text)
	}
	request.Messages[0].Content = []core.Content{{Type: "image", URL: "data:image/png;base64," + strings.Repeat("A", 100000)}}
	large, _ := c.Estimate(request)
	request.Messages[0].Content[0].URL = "https://example.com/a.png"
	small, _ := c.Estimate(request)
	if large != small || small-empty != 1206 {
		t.Fatalf("image encoding changed estimate: %d %d", large, small)
	}
	c.Config = models.Config{ImageTokenBudget: 3000}
	custom, _ := c.Estimate(request)
	if custom-small != 1800 {
		t.Fatalf("image override=%d", custom)
	}
	request.SystemPrompt = strings.Repeat("s", 400)
	request.Tools = []core.ToolDefinition{{Name: "search", Description: "Find text", Parameters: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)}}
	withSchema, _ := c.Estimate(request)
	if withSchema <= custom+100 {
		t.Fatal("system/tools omitted from full estimate")
	}
	request.Messages[0].Content = []core.Content{{Type: "file"}}
	if _, err := c.Estimate(request); err == nil {
		t.Fatal("file silently ignored")
	}
}

func TestContentEstimateUsesSameIncrementForTailAndFullRequest(t *testing.T) {
	c := &Client{}
	base := core.Request{SystemPrompt: "rules", Messages: []core.Message{core.User("history")}}
	before, _ := c.Estimate(base)
	tail := core.Message{Role: core.RoleTool, ToolCallID: "id", Name: "echo", Content: core.Text("工具返回内容")}
	base.Messages = append(base.Messages, tail)
	after, _ := c.Estimate(base)
	tailCount, _ := c.Estimate(core.Request{Messages: []core.Message{tail}})
	empty, _ := c.Estimate(core.Request{})
	if after-before != tailCount-empty {
		t.Fatalf("inconsistent full/tail estimates: %d vs %d", after-before, tailCount-empty)
	}
}

func TestContentEstimateCountsNativeReplayOnce(t *testing.T) {
	c := &Client{}
	estimate := func(part core.Content) int {
		t.Helper()
		tokens, err := c.Estimate(core.Request{Messages: []core.Message{{Role: core.RoleAssistant, Content: []core.Content{part}}}})
		if err != nil {
			t.Fatal(err)
		}
		return tokens
	}
	for _, test := range []struct{ name, kind, wire string }{
		{"Responses text", "text", `{"type":"message","content":[{"type":"output_text","text":"visible content"}]}`},
		{"Responses reasoning", "reasoning", `{"type":"reasoning","summary":[{"type":"summary_text","text":"visible content"}]}`},
		{"Anthropic text", "text", `{"type":"text","text":"visible content"}`},
		{"Anthropic reasoning", "reasoning", `{"type":"thinking","thinking":"visible content","signature":"opaque"}`},
		{"Google text", "text", `{"text":"visible content"}`},
		{"Google reasoning", "reasoning", `{"text":"visible content","thought":true,"thoughtSignature":"opaque"}`},
		{"Refusal", "refusal", `{"type":"refusal","refusal":"visible content"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			part := core.Content{Type: test.kind, Text: "visible content"}
			want := estimate(part)
			part.Data = json.RawMessage(test.wire)
			if got := estimate(part); got != want {
				t.Fatalf("native replay estimated %d tokens, text projection estimated %d", got, want)
			}
		})
	}
	opaque := core.Content{Type: "reasoning", Data: json.RawMessage(`{"type":"reasoning","encrypted_content":"opaque"}`)}
	if got, want := estimate(opaque), estimate(core.Content{Type: "reasoning"})+jsonTokens(opaque.Data); got != want {
		t.Fatalf("opaque reasoning estimated %d tokens, want %d", got, want)
	}
	provider := core.Content{Type: "provider", Text: "visible content", Data: json.RawMessage(`{"type":"native_state","id":"1"}`)}
	if got, want := estimate(provider), estimate(core.Content{Type: "provider"})+textTokens(provider.Text)+jsonTokens(provider.Data); got != want {
		t.Fatalf("provider part estimated %d tokens, want %d", got, want)
	}
}
