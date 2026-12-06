package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestOpenCodeV2Catalog(t *testing.T) {
	// Fixtures retain the fields used by Catalog.List from the public
	// https://opencode.ai/inference/{go/,}v1/models responses.
	type model struct {
		id, protocol, dialect string
		facts                 map[string]string
	}
	for _, test := range []struct {
		preset, root, fixture string
		models                []model
	}{
		{"opencode-go", "/inference/go", "opencode-go-v2-models.json", []model{
			{"deepseek-v4.1-flash", "openai-completions", "compatible", map[string]string{
				"context_window": "1000000", "max_output_tokens": "384000", "images": `"supported"`,
				"input_price": "0.15", "output_price": "0.6", "reasoning.efforts": `["low","high","max"]`,
			}},
			{"grok-4.7", "openai-responses", "openai", map[string]string{
				"context_window": "500000", "max_output_tokens": "500000", "images": `"supported"`,
				"input_price": "2", "output_price": "6", "reasoning.efforts": `["low","medium","high","xhigh"]`,
			}},
			{"qwen4-max", "anthropic-messages", "anthropic", map[string]string{
				"context_window": "1000000", "max_output_tokens": "262144", "images": `"supported"`,
				"input_price": "1.5", "output_price": "4.5", "reasoning.efforts": `["low","high","xhigh"]`,
				"reasoning.toggle": "true", "reasoning.budget": "true", "reasoning.max_budget": "262144",
			}},
			{"gemini-4-argon", "google-generative-ai", "google", map[string]string{
				"context_window": "1048576", "max_output_tokens": "65536", "images": `"supported"`,
				"input_price": "4", "output_price": "20", "reasoning.efforts": `["low","medium","high"]`,
			}},
			{"kimi-k3.1-pro", "openai-completions", "compatible", map[string]string{
				"context_window": "1048576", "max_output_tokens": "1048576", "images": `"supported"`,
				"input_price": "2", "output_price": "10", "reasoning.efforts": `["low","high","max"]`,
				"reasoning.default_effort": `"max"`,
			}},
		}},
		{"opencode", "/inference", "opencode-console-v2-models.json", []model{
			{"big-pickle", "openai-completions", "compatible", map[string]string{
				"context_window": "200000", "max_input_tokens": "160000", "max_output_tokens": "32000",
				"images": `"unsupported"`, "input_price": "0", "output_price": "0",
			}},
			{"claude-haiku-4-5", "anthropic-messages", "anthropic", map[string]string{
				"context_window": "200000", "max_output_tokens": "64000", "images": `"supported"`,
				"input_price": "1", "output_price": "5", "reasoning.budget": "true", "reasoning.min_budget": "1024",
			}},
			{"gemini-4-argon", "google-generative-ai", "google", map[string]string{
				"context_window": "1048576", "max_output_tokens": "65536", "images": `"supported"`,
				"input_price": "4", "output_price": "20", "reasoning.efforts": `["low","medium","high"]`,
			}},
		}},
	} {
		t.Run(test.preset, func(t *testing.T) {
			data, err := os.ReadFile("testdata/" + test.fixture)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != test.root+"/v1/models" || r.Header.Get("Authorization") != "Bearer test-key" {
					t.Errorf("unexpected catalog request for %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write(data)
			}))
			defer server.Close()
			provider := ProviderConfig{
				PresetID: test.preset, Protocol: "google-generative-ai", Dialect: "google",
				BaseURL: server.URL + test.root + "/google/v1beta/",
			}
			items, err := (&Catalog{HTTPClient: server.Client()}).List(context.Background(), provider, "test-key", nil)
			if err != nil {
				t.Fatal(err)
			}
			byID := make(map[string]Discovery, len(items))
			for _, item := range items {
				byID[item.ID] = item
			}
			if len(byID) != len(test.models) {
				t.Fatalf("listed models = %v, want %d chat models", byID, len(test.models))
			}
			for _, want := range test.models {
				item := byID[want.id]
				if item.ID == "" || item.Protocol != want.protocol || item.Dialect != want.dialect {
					t.Fatalf("%s: got %s/%s, want %s/%s", want.id, item.Protocol, item.Dialect, want.protocol, want.dialect)
				}
				checkRecommendation(t, item, "tool_calling", `"supported"`)
				checkRecommendation(t, item, "reasoning.supported", "true")
				for name, value := range want.facts {
					checkRecommendation(t, item, name, value)
				}
				resolved := resolveCatalogItem(t, provider, item)
				if resolved.Protocol != want.protocol || string(resolved.Config.Dialect) != want.dialect {
					t.Errorf("%s selected route = %s/%s", want.id, resolved.Protocol, resolved.Config.Dialect)
				}
			}
		})
	}
}

func TestOpenCodeCatalogPrefersAdvertisedProtocolAndSkipsUnsupportedAPI(t *testing.T) {
	fixture := `{"data":[
		{"id":"recommended","type":"chat","recommended_api":"messages","api":{"messages":{},"responses":{}}},
		{"id":"responses","type":"chat","recommended_api":"interactions","api":{"generate-content":{},"messages":{},"chat-completions":{},"responses":{}}},
		{"id":"messages","type":"chat","api":{"generate-content":{},"messages":{},"chat-completions":{}}},
		{"id":"chat-completions","type":"chat","api":{"generate-content":{},"chat-completions":{}}},
		{"id":"generate-content","type":"chat","api":{"generate-content":{}},"limit":{"context":1024,"input":768,"output":128},"modalities":{"input":["image"]},"capabilities":{"tools":{"supported":false}},"cost":{"text":{"input":{"price":-1},"output":{"price":0}}}},
		{"id":"unsupported","type":"chat","api":{"systemone":{},"embeddings":{}}},
		{"id":"legacy","api":{}}
	]}`
	h := newResolutionCatalogHarness(t, fixture)
	provider := ProviderConfig{PresetID: "opencode", Protocol: "openai-completions", Dialect: "compatible", BaseURL: h.baseURL}
	items := h.list(t, provider)
	want := map[string]string{
		"recommended": "anthropic-messages", "messages": "anthropic-messages",
		"responses": "openai-responses", "chat-completions": "openai-completions",
		"generate-content": "google-generative-ai", "legacy": "openai-completions",
	}
	if len(items) != len(want) {
		t.Fatalf("listed %d models, want %d", len(items), len(want))
	}
	for id, protocol := range want {
		if got := items[id].Protocol; got != protocol {
			t.Errorf("%s protocol=%q, want %q", id, got, protocol)
		}
	}
	gemini := items["generate-content"]
	checkRecommendation(t, gemini, "context_window", "1024")
	checkRecommendation(t, gemini, "max_input_tokens", "768")
	checkRecommendation(t, gemini, "max_output_tokens", "128")
	checkRecommendation(t, gemini, "images", `"supported"`)
	checkRecommendation(t, gemini, "tool_calling", `"unsupported"`)
	checkRecommendation(t, gemini, "output_price", "0")
	if gemini.Recommendations["input_price"] != nil {
		t.Errorf("accepted negative OpenCode price: %s", gemini.Recommendations["input_price"])
	}
}

func TestOtherCatalogsIgnoreOpenCodeV2Fields(t *testing.T) {
	h := newResolutionCatalogHarness(t, `{"data":[{"id":"custom","type":42,"recommended_api":[],"api":"custom",
		"limit":{"context":1024},"modalities":{"input":["image/jpeg"]},"capabilities":{"tools":{"supported":true}},"cost":{"text":{"input":{"price":1}}}}]}`)
	provider := ProviderConfig{Protocol: "openai-completions", Dialect: "compatible", BaseURL: h.baseURL}
	items := h.list(t, provider)
	if item := items["custom"]; len(items) != 1 || item.Protocol != provider.Protocol || len(item.Recommendations) != 0 {
		t.Fatalf("custom model affected by OpenCode schema: %v", items)
	}
}
