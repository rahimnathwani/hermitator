package vault

import (
	"context"
	"strings"
	"testing"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/turn"
)

func TestOwnProviderKeyStaysOut(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.v.egressKey = []byte("egress test key")
	e.v.SaveProvider(ctx, explabs(e.user.ID), "sk-explabs-secret")
	u, _ := e.st.User(ctx, e.user.ID)

	var found bool
	for _, s := range e.v.egressSecrets(ctx, u) {
		if s.Value == "sk-explabs-secret" {
			found = true
			if len(s.Hosts) != 1 || s.Hosts[0] != "api.experientiallabs.ai" || s.Placeholder == "" || s.Placeholder == s.Value {
				t.Fatalf("egress secret = %+v", s)
			}
		}
	}
	if !found {
		t.Fatal("the proxy does not know the provider's key")
	}

	// URLs and model IDs in models.json are not mistaken for secrets.
	ag := &store.Agent{UserID: e.user.ID, Harness: store.HarnessPi, PiProvider: catalog.CustomProvider("explabs")}
	c, problem := e.v.For(ctx, ag)
	if problem != "" || c.Model != "qwen3.8-27b" {
		t.Fatalf("credentials: %q, model %q", problem, c.Model)
	}
	r := NewRedactor(c.Redact)
	if got := r.Apply("see https://api.experientiallabs.ai/v1 and sk-explabs-secret"); got != "see https://api.experientiallabs.ai/v1 and [secret removed]" {
		t.Fatalf("redacted = %q", got)
	}
	if !strings.Contains(c.Files[0].Content, "custom-explabs") || c.Files[0].Path != turn.PiModelsPath {
		t.Fatalf("files = %+v", c.Files)
	}
}

func explabs(userID string) *store.Provider {
	return &store.Provider{UserID: userID, Name: "explabs", API: store.APIResponses,
		BaseURL: "https://api.experientiallabs.ai/v1/responses", Models: []string{"qwen3.8-27b\nqwen3.8-7b"}, Reasoning: true}
}
