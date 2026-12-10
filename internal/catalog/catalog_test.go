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
		func(p *store.Provider) { p.API = "anthropic-messages" },
		func(p *store.Provider) { p.Models = []string{" \n "} },
	} {
		p := explabs("u")
		bad(p)
		if CleanProvider(p) == nil {
			t.Errorf("accepted %+v", p)
		}
	}
}
