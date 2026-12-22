package vault

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/turn"
)

// coralGateway stands in for GET /v1/models, counting its calls.
func coralGateway(t *testing.T, status int) (*httptest.Server, *atomic.Int32) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer cb_test" {
			http.Error(w, "bad key", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(status)
		w.Write([]byte(`{"object":"list","data":[
			{"id":"deepseek-v4.1-flash-value","context_length":1048576,"supports_image_input":false,"supports_reasoning":true,
			 "reasoning":{"supported_efforts":["low","high","max"],"default_effort":"none"}},
			{"id":"qwen4-35b-a3b","context_length":262144,"supports_image_input":true,"supports_reasoning":true},
			{"id":"brand-new-model"}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

type coralDoc struct {
	Providers map[string]struct {
		BaseURL string    `json:"baseUrl"`
		API     string    `json:"api"`
		APIKey  string    `json:"apiKey"`
		Models  []piModel `json:"models"`
	} `json:"providers"`
}

func coralModelsFor(t *testing.T, c Credentials) map[string]piModel {
	t.Helper()
	for _, f := range c.Files {
		if f.Path != turn.PiModelsPath {
			continue
		}
		var doc coralDoc
		if err := json.Unmarshal([]byte(f.Content), &doc); err != nil {
			t.Fatal(err)
		}
		p, ok := doc.Providers[catalog.ProviderCoralBricks]
		if !ok {
			return nil
		}
		if p.BaseURL != catalog.CoralBricksBaseURL || p.API != store.APIResponses || p.APIKey != "$CORALBRICKS_API_KEY" {
			t.Fatalf("coralbricks entry = %+v", p)
		}
		out := map[string]piModel{}
		for _, m := range p.Models {
			out[m.ID] = m
		}
		return out
	}
	t.Fatal("no models.json")
	return nil
}

// pi is told Coral Bricks' real limits and prices, and which models take
// images, which only its own list says.
func TestCoralBricksModels(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	srv, calls := coralGateway(t, http.StatusOK)
	e.v.coral.url = srv.URL
	ag := &store.Agent{UserID: e.user.ID, Harness: store.HarnessPi, PiProvider: catalog.ProviderCoralBricks}

	if _, problem := e.v.For(ctx, ag); !strings.Contains(problem, "no Coral Bricks API key") || !strings.Contains(problem, "/settings#coralbricks") {
		t.Fatalf("without a key: %q", problem)
	}
	e.v.PutSecret(ctx, e.user.ID, store.SecretCoralBricksKey, "cb_test")
	c, problem := e.v.For(ctx, ag)
	if problem != "" || c.Env[CoralBricksKeyEnv] != "cb_test" {
		t.Fatalf("credentials: %q, env %v", problem, c.Env[CoralBricksKeyEnv])
	}
	models := coralModelsFor(t, c)
	value := models["deepseek-v4.1-flash-value"]
	if value.ContextWindow != 1048576 || value.MaxTokens != catalog.CoralBricksOutput || !value.Reasoning ||
		strings.Join(value.Input, ",") != "text" || value.Cost == nil || value.Cost.Output != 0.22 ||
		value.ThinkingLevelMap["medium"] != "high" || value.ThinkingLevelMap["xhigh"] != "max" || value.ThinkingLevelMap["minimal"] != "low" {
		t.Fatalf("deepseek-v4.1-flash-value = %+v", value)
	}
	qwen := models["qwen4-35b-a3b"]
	if strings.Join(qwen.Input, ",") != "text,image" || qwen.ContextWindow != 262144 || qwen.MaxTokens != 131072 || qwen.Cost == nil {
		t.Fatalf("qwen4-35b-a3b = %+v", qwen)
	}
	if m, ok := models["brand-new-model"]; !ok || m.Cost != nil || !m.Reasoning || m.ContextWindow != 1048576 {
		t.Fatalf("a model the catalogue lacks = %+v, %v", m, ok)
	}
	if len(models) != 3 {
		t.Fatalf("models = %v", models)
	}
	// The list is fetched once, not on every turn.
	e.v.For(ctx, ag)
	if calls.Load() != 1 {
		t.Fatalf("fetched %d times", calls.Load())
	}

	// The proxy can stand in for the key.
	e.v.egressKey = []byte("egress test key")
	u, _ := e.st.User(ctx, e.user.ID)
	var hosts []string
	for _, s := range e.v.egressSecrets(ctx, u) {
		if s.Value == "cb_test" {
			hosts = s.Hosts
		}
	}
	if strings.Join(hosts, ",") != catalog.CoralBricksHost {
		t.Fatalf("egress hosts for the key = %v", hosts)
	}
}

// When the list cannot be read, the catalogue stands in: text only,
// since nothing then says which models take images.
func TestCoralBricksModelsWithoutTheList(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	srv, _ := coralGateway(t, http.StatusInternalServerError)
	e.v.coral.url = srv.URL
	e.v.PutSecret(ctx, e.user.ID, store.SecretCoralBricksKey, "cb_test")
	c, _ := e.v.For(ctx, &store.Agent{UserID: e.user.ID, Harness: store.HarnessPi, PiProvider: catalog.ProviderCoralBricks})
	models := coralModelsFor(t, c)
	if len(models) != len(catalog.CoralBricksModels) {
		t.Fatalf("%d models, want the catalogue's %d", len(models), len(catalog.CoralBricksModels))
	}
	for id, m := range models {
		if strings.Join(m.Input, ",") != "text" || m.ContextWindow != catalog.CoralBricksContext || m.Cost == nil {
			t.Fatalf("%s = %+v", id, m)
		}
	}
	if m := models["amazon-ergo-1.0"]; m.Reasoning || m.ThinkingLevelMap != nil {
		t.Fatalf("amazon-ergo-1.0 = %+v", m)
	}

	// Without a key there is no entry at all.
	e.v.PutSecret(ctx, e.user.ID, store.SecretCoralBricksKey, "")
	c, _ = e.v.For(ctx, &store.Agent{UserID: e.user.ID, Harness: store.HarnessPi, PiProvider: catalog.ProviderDeepSeek})
	if coralModelsFor(t, c) != nil {
		t.Fatal("Coral Bricks was offered without a key")
	}
}

// A provider of a user's own at Coral Bricks moves to the built-in one,
// key and agents with it; others stay as they are.
func TestAdoptCoralBricks(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	mine := &store.Provider{UserID: e.user.ID, Name: "coral", API: store.APIResponses, BaseURL: "https://inference.coralbricks.ai/v1",
		Models: []string{"deepseek-v4.1-flash-value"}, Images: true, Reasoning: true}
	if err := e.v.SaveProvider(ctx, mine, "cb_moved"); err != nil {
		t.Fatal(err)
	}
	e.v.SaveProvider(ctx, explabs(e.user.ID), "sk-explabs-secret")
	on := &store.Agent{UserID: e.user.ID, Name: "on", Harness: store.HarnessPi, PiProvider: catalog.CustomProvider("coral"), Model: "deepseek-v4.1-flash-value", Image: "universal"}
	off := &store.Agent{UserID: e.user.ID, Name: "off", Harness: store.HarnessPi, PiProvider: catalog.CustomProvider("explabs"), Image: "universal"}
	for _, a := range []*store.Agent{on, off} {
		if err := e.st.CreateAgent(ctx, a, netip.MustParsePrefix("10.0.0.0/24")); err != nil {
			t.Fatal(err)
		}
	}

	if err := e.v.AdoptCoralBricks(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.v.Secret(ctx, e.user.ID, store.SecretCoralBricksKey); got != "cb_moved" {
		t.Fatalf("Coral Bricks key = %q", got)
	}
	if _, err := e.st.Provider(ctx, e.user.ID, "coral"); err == nil || e.v.Secret(ctx, e.user.ID, store.SecretProviderPrefix+"coral") != "" {
		t.Fatal("the old provider or its key outlived the move")
	}
	if a, _ := e.st.Agent(ctx, on.ID); a.PiProvider != catalog.ProviderCoralBricks || a.Model != "deepseek-v4.1-flash-value" {
		t.Fatalf("moved agent = %s %s", a.PiProvider, a.Model)
	}
	if a, _ := e.st.Agent(ctx, off.ID); a.PiProvider != catalog.CustomProvider("explabs") {
		t.Fatalf("other agent moved to %s", a.PiProvider)
	}
	if _, err := e.st.Provider(ctx, e.user.ID, "explabs"); err != nil {
		t.Fatal("another provider was removed")
	}
	// Run again at the next start, it has nothing left to do.
	if err := e.v.AdoptCoralBricks(ctx); err != nil {
		t.Fatal(err)
	}
}
