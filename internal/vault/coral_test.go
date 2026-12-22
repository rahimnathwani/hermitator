package vault

import (
	"context"
	"encoding/json"
	"net/netip"
	"strings"
	"testing"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/turn"
)

// A Coral Bricks turn gets the key, for the extension to read, and the
// extension's settings pinned to Chat Completions; models.json no longer
// has an entry of hermitator's for it.
func TestCoralBricksCredentials(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	ag := &store.Agent{UserID: e.user.ID, Harness: store.HarnessPi, PiProvider: catalog.ProviderCoralBricks}

	if _, problem := e.v.For(ctx, ag); !strings.Contains(problem, "no Coral Bricks API key") || !strings.Contains(problem, "/settings#coralbricks") {
		t.Fatalf("without a key: %q", problem)
	}
	e.v.PutSecret(ctx, e.user.ID, store.SecretCoralBricksKey, "cb_test")
	c, problem := e.v.For(ctx, ag)
	if problem != "" || c.Env[CoralBricksKeyEnv] != "cb_test" {
		t.Fatalf("credentials: %q, env %v", problem, c.Env[CoralBricksKeyEnv])
	}
	files := map[string]string{}
	for _, f := range c.Files {
		files[f.Path] = f.Content
	}
	var settings struct {
		API  string `json:"api"`
		Park bool   `json:"park"`
	}
	if err := json.Unmarshal([]byte(files[CoralBricksSettingsPath]), &settings); err != nil || settings.API != "chat-completions" || settings.Park {
		t.Fatalf("extension settings = %q, %v", files[CoralBricksSettingsPath], err)
	}
	var doc struct {
		Providers map[string]json.RawMessage `json:"providers"`
	}
	if err := json.Unmarshal([]byte(files[turn.PiModelsPath]), &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Providers[catalog.ProviderCoralBricks]; ok {
		t.Fatalf("models.json still describes Coral Bricks: %s", files[turn.PiModelsPath])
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

	// Without a key, no settings go either.
	e.v.PutSecret(ctx, e.user.ID, store.SecretCoralBricksKey, "")
	c, _ = e.v.For(ctx, &store.Agent{UserID: e.user.ID, Harness: store.HarnessPi, PiProvider: catalog.ProviderDeepSeek})
	for _, f := range c.Files {
		if f.Path == CoralBricksSettingsPath {
			t.Fatal("Coral Bricks settings were sent without a key")
		}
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
