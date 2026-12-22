package vault

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/egress"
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

func TestOpenCodeGoKey(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	ag := &store.Agent{UserID: e.user.ID, Harness: store.HarnessPi, PiProvider: catalog.ProviderOpenCodeGo}
	if _, problem := e.v.For(ctx, ag); !strings.Contains(problem, "no OpenCode Go API key") {
		t.Fatalf("without a key: %q", problem)
	}

	e.v.egressKey = []byte("egress test key")
	e.v.PutSecret(ctx, e.user.ID, store.SecretOpenCodeGoKey, "sk-opencode-secret")
	c, problem := e.v.For(ctx, ag)
	if problem != "" || c.Env["OPENCODE_API_KEY"] != "sk-opencode-secret" {
		t.Fatalf("credentials: %q, env %v", problem, c.Env)
	}
	// pi reaches every Go model, whatever its API, under opencode.ai.
	u, _ := e.st.User(ctx, e.user.ID)
	i := slices.IndexFunc(e.v.egressSecrets(ctx, u), func(s egress.Secret) bool { return s.Value == "sk-opencode-secret" })
	if i < 0 {
		t.Fatal("the proxy does not know the OpenCode Go key")
	}
	if s := e.v.egressSecrets(ctx, u)[i]; !slices.Equal(s.Hosts, []string{"opencode.ai"}) || !strings.HasPrefix(s.Placeholder, "sk-") {
		t.Fatalf("egress secret = %+v", s)
	}
}

func TestModelsFileGivesAModelItsOwnAPI(t *testing.T) {
	p := &store.Provider{Name: "commandcode", API: store.APIResponses, BaseURL: "https://api.commandcode.ai/provider/v1",
		Models: []string{"kimi-k3", "claude-sonnet-4-6"}, ModelAPIs: map[string]string{"claude-sonnet-4-6": store.APIMessages}}
	var doc struct {
		Providers map[string]struct {
			BaseURL, API string
			Models       []struct{ ID, API, BaseURL string }
		}
	}
	if err := json.Unmarshal([]byte(piModelsFile([]*store.Provider{p}, nil, nil).Content), &doc); err != nil {
		t.Fatal(err)
	}
	e := doc.Providers["custom-commandcode"]
	if e.API != store.APIResponses || e.BaseURL != "https://api.commandcode.ai/provider/v1" || len(e.Models) != 2 {
		t.Fatalf("provider = %+v", e)
	}
	if m := e.Models[0]; m.API != "" || m.BaseURL != "" {
		t.Fatalf("kimi-k3 should use the provider's API and URL: %+v", m)
	}
	if m := e.Models[1]; m.API != store.APIMessages || m.BaseURL != "https://api.commandcode.ai/provider" {
		t.Fatalf("claude-sonnet-4-6 = %+v", m)
	}
}
