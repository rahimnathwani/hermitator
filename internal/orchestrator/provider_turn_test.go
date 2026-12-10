package orchestrator

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// fakePi answers one prompt and keeps what it was started with.
const fakePi = `#!/bin/sh
read -r line
printf '%s\n' "$@" > "$HOME/pi-args"
cat "$HOME/.pi/agent/models.json" > "$HOME/pi-models"
printf '%s' "$HERMITATOR_PROVIDER_EXPLABS_KEY" > "$HOME/pi-key"
echo '{"type":"message_end","message":{"role":"assistant","model":"qwen3.8-27b","content":[{"type":"text","text":"hello from qwen"}]}}'
echo '{"type":"agent_settled"}'
cat >/dev/null
`

func explabs(userID string) *store.Provider {
	return &store.Provider{UserID: userID, Name: "explabs", API: store.APIResponses,
		BaseURL: "https://api.experientiallabs.ai/v1/responses", Models: []string{"qwen3.8-27b\nqwen3.8-7b"}, Reasoning: true}
}

func TestOwnProviderTurn(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	chat := "self@s.whatsapp.net"
	bin := filepath.Join(t.TempDir(), "pi")
	os.WriteFile(bin, []byte(fakePi), 0o755)
	t.Setenv("HERMITATOR_PI_BIN", bin)

	if err := e.m.vault.SaveProvider(ctx, explabs(e.user.ID), ""); err == nil {
		t.Fatal("a new provider was saved without a key")
	}
	if err := e.m.vault.SaveProvider(ctx, explabs(e.user.ID), "sk-explabs-secret"); err != nil {
		t.Fatal(err)
	}
	ag, _ := e.st.Agent(ctx, e.agent.ID)
	ag.Harness, ag.PiProvider = store.HarnessPi, catalog.CustomProvider("explabs")
	if err := e.m.UpdateAgent(ctx, ag); err != nil {
		t.Fatal(err)
	}
	// The agent kept a provider of its own in models.json, and an older
	// hermitator entry is still there.
	spec, _ := e.m.Spec(ag)
	models := filepath.Join(spec.Dir, "home", ".pi", "agent", "models.json")
	os.MkdirAll(filepath.Dir(models), 0o700)
	os.WriteFile(models, []byte(`{"providers":{"ollama":{"baseUrl":"http://localhost:11434/v1"},"custom-gone":{"baseUrl":"https://gone.example.com"}}}`), 0o600)

	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "hi", true))
	if got := e.rec.wait(t, "text"); got.body != "hello from qwen" {
		t.Fatalf("reply = %q", got.body)
	}
	home := filepath.Join(spec.Dir, "home")
	args, _ := os.ReadFile(filepath.Join(home, "pi-args"))
	if !strings.Contains(string(args), "--provider\ncustom-explabs\n--model\nqwen3.8-27b\n") {
		t.Fatalf("pi args:\n%s", args)
	}
	if key, _ := os.ReadFile(filepath.Join(home, "pi-key")); string(key) != "sk-explabs-secret" {
		t.Fatalf("key in the environment = %q", key)
	}
	var doc struct {
		Providers map[string]struct {
			BaseURL string `json:"baseUrl"`
			API     string `json:"api"`
			APIKey  string `json:"apiKey"`
			Models  []struct {
				ID        string `json:"id"`
				Reasoning bool   `json:"reasoning"`
			} `json:"models"`
		} `json:"providers"`
	}
	raw, _ := os.ReadFile(filepath.Join(home, "pi-models"))
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("models.json: %v\n%s", err, raw)
	}
	p := doc.Providers["custom-explabs"]
	if p.BaseURL != "https://api.experientiallabs.ai/v1" || p.API != "openai-responses" || p.APIKey != "$HERMITATOR_PROVIDER_EXPLABS_KEY" ||
		len(p.Models) != 2 || !p.Models[0].Reasoning {
		t.Fatalf("custom-explabs = %+v", p)
	}
	if _, ok := doc.Providers["ollama"]; !ok {
		t.Fatal("the agent's own provider was dropped")
	}
	if _, ok := doc.Providers["custom-gone"]; ok {
		t.Fatal("a provider hermitator no longer sends was kept")
	}
	if strings.Contains(string(raw), "sk-explabs-secret") {
		t.Fatal("the key was written to models.json")
	}

	// /model knows the provider's models, and /status names the default.
	e.m.HandleMessage(ctx, e.msg(chat, "/model", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "qwen3.8-27b, qwen3.8-7b") || !strings.Contains(got.body, "default model (qwen3.8-27b)") {
		t.Fatalf("/model = %q", got.body)
	}

	// Removed, the agent says so instead of failing inside pi.
	if err := e.m.vault.DeleteProvider(ctx, e.user.ID, "explabs"); err != nil {
		t.Fatal(err)
	}
	if e.m.vault.Secret(ctx, e.user.ID, store.SecretProviderPrefix+"explabs") != "" {
		t.Fatal("the key outlived its provider")
	}
	e.m.HandleMessage(ctx, e.msg(chat, "still there?", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "your provider explabs") || !strings.Contains(got.body, "/agents/"+ag.ID+"/settings") {
		t.Fatalf("reply after removal = %q", got.body)
	}
}
