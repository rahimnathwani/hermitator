package catalog

import (
	"strings"
	"testing"

	"github.com/rahimnathwani/hermitator/internal/store"
)

func explabs(userID string) *store.Provider {
	return &store.Provider{UserID: userID, Name: "explabs", API: store.APIResponses,
		BaseURL: "https://api.experientiallabs.ai/v1/responses", Models: []string{"qwen3.8-27b\nqwen3.8-7b"}, Reasoning: true}
}

func TestCleanProvider(t *testing.T) {
	p := explabs("u")
	p.Models = []string{"qwen3.8-27b, qwen3.8-7b\n qwen3.8-27b"}
	if err := CleanProvider(p); err != nil {
		t.Fatal(err)
	}
	if p.BaseURL != "https://api.experientiallabs.ai/v1" || strings.Join(p.Models, " ") != "qwen3.8-27b qwen3.8-7b" {
		t.Fatalf("cleaned = %q %q", p.BaseURL, p.Models)
	}
	for _, bad := range []func(*store.Provider){
		func(p *store.Provider) { p.Name = "Has Spaces" },
		func(p *store.Provider) { p.BaseURL = "http://api.experientiallabs.ai/v1" },
		func(p *store.Provider) { p.BaseURL = "https://user:pass@api.experientiallabs.ai/v1" },
		func(p *store.Provider) { p.BaseURL = "https://localhost/v1" },
		func(p *store.Provider) { p.API = "google-generative-ai" },
		func(p *store.Provider) { p.Models = []string{" \n "} },
		func(p *store.Provider) { p.Models = []string{"messages claude-sonnet-4-6"} },
	} {
		p := explabs("u")
		bad(p)
		if CleanProvider(p) == nil {
			t.Errorf("accepted %+v", p)
		}
	}
}

func TestModelAPIs(t *testing.T) {
	// A service with Claude on Anthropic's API and the rest on OpenAI's.
	p := &store.Provider{Name: "commandcode", API: store.APIResponses, BaseURL: "https://api.commandcode.ai/provider/v1/messages",
		Models: []string{"kimi-k3\r\nclaude-sonnet-4-6 Messages\nglm-5.4 responses"}}
	if err := CleanProvider(p); err != nil {
		t.Fatal(err)
	}
	if p.BaseURL != "https://api.commandcode.ai/provider/v1" || strings.Join(p.Models, " ") != "kimi-k3 claude-sonnet-4-6 glm-5.4" {
		t.Fatalf("cleaned = %q %q", p.BaseURL, p.Models)
	}
	// glm-5.4's tag names the provider's own API, so nothing is kept for it.
	if len(p.ModelAPIs) != 1 || p.ModelAPIs["claude-sonnet-4-6"] != store.APIMessages {
		t.Fatalf("model APIs = %v", p.ModelAPIs)
	}
	if got := strings.Join(ModelLines(p), "|"); got != "kimi-k3|claude-sonnet-4-6 messages|glm-5.4" {
		t.Fatalf("lines = %q", got)
	}
	// Anthropic's client adds /v1/messages itself.
	if ModelBaseURL(p, "claude-sonnet-4-6") != "https://api.commandcode.ai/provider" || ModelBaseURL(p, "kimi-k3") != p.BaseURL {
		t.Fatalf("base URLs %q %q", ModelBaseURL(p, "claude-sonnet-4-6"), ModelBaseURL(p, "kimi-k3"))
	}

	// The other way round: an Anthropic-style base, with one OpenAI model.
	q := &store.Provider{Name: "gateway", API: store.APIMessages, BaseURL: "https://llm.example.com/anthropic",
		Models: []string{"claude-haiku-5-5, gpt-6-luna responses"}}
	if err := CleanProvider(q); err != nil {
		t.Fatal(err)
	}
	if ModelBaseURL(q, "claude-haiku-5-5") != "https://llm.example.com/anthropic" || ModelBaseURL(q, "gpt-6-luna") != "https://llm.example.com/anthropic/v1" {
		t.Fatalf("base URLs %q %q", ModelBaseURL(q, "claude-haiku-5-5"), ModelBaseURL(q, "gpt-6-luna"))
	}
}
