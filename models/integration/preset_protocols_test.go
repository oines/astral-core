package integration

import (
	"slices"
	"testing"
)

func TestPresetProtocolsCoverTheirDefault(t *testing.T) {
	for _, preset := range ProviderPresets() {
		protocols := presetSupportedProtocols(preset.ID)
		if !slices.Contains(protocols, preset.Protocol) {
			t.Errorf("%s default %s is absent from documented protocols %v", preset.ID, preset.Protocol, protocols)
		}
	}
	if got := presetSupportedProtocols("codex"); len(got) != 1 || got[0] != "openai-responses" {
		t.Fatalf("Codex must not offer unsupported transports: %v", got)
	}
	if slices.Contains(presetSupportedProtocols("bailian-coding-plan"), "openai-responses") {
		t.Fatal("Bailian Coding Plan explicitly does not support Responses")
	}
}

func TestPresetProtocolBaseURLUsesDocumentedPaths(t *testing.T) {
	for _, test := range []struct{ preset, protocol, input, want string }{
		{"deepseek", "anthropic-messages", "https://api.deepseek.com", "https://api.deepseek.com/anthropic/v1"},
		{"deepseek", "openai-responses", "https://api.deepseek.com/v1", "https://api.deepseek.com"},
		{"minimax", "openai-completions", "https://api.minimax.io/anthropic/v1", "https://api.minimax.io/v1"},
		{"minimax-token-plan", "anthropic-messages", "https://api.minimax.cn/v1", "https://api.minimax.cn/anthropic/v1"},
		{"moonshot", "anthropic-messages", "https://api.moonshot.cn/v1", "https://api.moonshot.cn/anthropic/v1"},
		{"qwen", "anthropic-messages", "https://dashscope-intl.aliyuncs.com/compatible-mode/v1", "https://dashscope-intl.aliyuncs.com/apps/anthropic/v1"},
		{"bailian-coding-plan", "anthropic-messages", "https://coding.dashscope.aliyuncs.com/v1", "https://coding.dashscope.aliyuncs.com/apps/anthropic/v1"},
		{"zhipu", "openai-responses", "https://open.bigmodel.cn/api/paas/v4", "https://open.bigmodel.cn/api/v1"},
		{"zhipu-coding-plan", "openai-completions", "https://open.bigmodel.cn/api/v1", "https://open.bigmodel.cn/api/coding/paas/v4"},
		{"zai-coding-plan", "anthropic-messages", "https://api.z.ai/api/coding/paas/v4", "https://api.z.ai/api/anthropic/v1"},
		{"zai", "openai-completions", "https://api.z.ai/api/anthropic", "https://api.z.ai/api/paas/v4"},
		{"magpie", "google-generative-ai", "http://127.0.0.1:3425/v1", "http://127.0.0.1:3425/v1beta"},
		{"floway", "openai-responses", "https://gateway.example.com/team/v1beta", "https://gateway.example.com/team/v1"},
		{"litellm", "google-generative-ai", "https://gateway.example.com/v1/", "https://gateway.example.com/v1beta"},
	} {
		if actual := ProtocolBaseURL(test.preset, test.protocol, test.input); actual != test.want {
			t.Errorf("%s/%s: %s => %s, want %s", test.preset, test.protocol, test.input, actual, test.want)
		}
	}
}

func TestPresetProtocolBaseURLDoesNotGuessUserAddresses(t *testing.T) {
	for _, input := range []string{
		"https://proxy.example.com/api/paas/v4", "https://open.bigmodel.cn/proxy/v1",
		"https://open.bigmodel.cn/api/paas/v4?route=custom", "https://open.bigmodel.cn:8443/api/paas/v4",
		"http://open.bigmodel.cn/api/paas/v4", "not a URL", "https://open.bigmodel.cn.example.com/api/paas/v4",
	} {
		if actual := ProtocolBaseURL("zhipu", "openai-responses", input); actual != input {
			t.Errorf("custom URL rewritten: %s => %s", input, actual)
		}
	}
	if got := ProtocolBaseURL("", "openai-responses", "https://open.bigmodel.cn/api/paas/v4"); got != "https://open.bigmodel.cn/api/paas/v4" {
		t.Fatalf("custom provider inherited a preset route: %s", got)
	}
}

func TestOpenCodeProtocolBaseURLNormalizesPublishedRoutes(t *testing.T) {
	for preset, root := range map[string]string{
		"opencode":    "https://opencode.ai/inference",
		"opencode-go": "https://opencode.ai/inference/go",
	} {
		for protocol, target := range map[string]string{
			"openai-responses":     "/openai/v1",
			"openai-completions":   "/openai/v1",
			"anthropic-messages":   "/anthropic/v1",
			"google-generative-ai": "/google/v1beta",
		} {
			for _, suffix := range []string{"", "/", "/v1", "/openai/v1", "/anthropic/v1", "/anthropic", "/google/v1beta", "/openai/v1/"} {
				if got := ProtocolBaseURL(preset, protocol, root+suffix); got != root+target {
					t.Errorf("%s %s %s: got %s, want %s", preset, protocol, suffix, got, root+target)
				}
			}
		}
	}
}

func TestOpenCodeProtocolBaseURLKeepsCustomProxyPrefix(t *testing.T) {
	const proxy = "http://proxy.example.com/team"
	for _, test := range []struct{ protocol, input, want string }{
		{"openai-completions", proxy + "/", proxy + "/openai/v1"},
		{"openai-responses", proxy + "/openai/v1/", proxy + "/openai/v1"},
		{"anthropic-messages", proxy + "/anthropic/v1", proxy + "/anthropic/v1"},
		{"google-generative-ai", proxy + "/google/v1beta/", proxy + "/google/v1beta"},
		{"google-generative-ai", proxy + "/openai/v1", proxy + "/openai/v1/google/v1beta"},
		{"openai-responses", "https://opencode.ai/proxy/v1/", "https://opencode.ai/proxy/v1/"},
	} {
		if got := ProtocolBaseURL("opencode-go", test.protocol, test.input); got != test.want {
			t.Errorf("%s %s: got %s, want %s", test.protocol, test.input, got, test.want)
		}
	}
}
