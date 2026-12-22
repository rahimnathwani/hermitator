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
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "1. qwen3.8-27b (current, default)\n2. qwen3.8-7b") || !strings.Contains(got.body, "default model (qwen3.8-27b)") {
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

// An OpenCode Go agent is offered the models pi in its image lists, and
// models its owner added reach pi before pi lists them.
func TestOpenCodeGoModelsFollowTheImage(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	chat := "self@s.whatsapp.net"
	bin := filepath.Join(t.TempDir(), "pi")
	os.WriteFile(bin, []byte(fakePi), 0o755)
	t.Setenv("HERMITATOR_PI_BIN", bin)

	data := filepath.Join(e.m.cfg.Images.Dir, "universal-test", "rootfs",
		"usr/lib/node_modules/@earendil-works/pi-coding-agent/node_modules/@earendil-works/pi-ai/dist/providers/data")
	os.MkdirAll(data, 0o755)
	// More than the form offers as choices, so the shortcuts are.
	models := map[string]map[string]string{}
	for _, id := range []string{"kimi-k3.1-pro", "qwen4-max", "hy4", "m1", "m2", "m3", "m4", "m5", "m6", "m7", "m8", "m9", "m10"} {
		models["chat:"+id] = map[string]string{"id": id}
	}
	b, _ := json.Marshal(map[string]any{"openai-completions": models})
	os.WriteFile(filepath.Join(data, "opencode-go.json"), b, 0o644)
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretOpenCodeGoKey, "sk-go")
	if err := e.m.vault.SaveExtraModels(ctx, e.user.ID, catalog.ProviderOpenCodeGo, "brand-new-model messages"); err != nil {
		t.Fatal(err)
	}
	ag, _ := e.st.Agent(ctx, e.agent.ID)
	ag.Harness, ag.PiProvider = store.HarnessPi, catalog.ProviderOpenCodeGo
	if err := e.m.UpdateAgent(ctx, ag); err != nil {
		t.Fatal(err)
	}
	e.link(t, chat)

	// Shortcuts pi in the image does not list (glm-5.4) are left out.
	e.m.HandleMessage(ctx, e.msg(chat, "/model", true))
	// The usual ones come first; a list this short is numbered whole.
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "1. kimi-k3.1-pro (current, default)\n2. qwen4-max\n3. brand-new-model\n4. ") ||
		!strings.Contains(got.body, "\n14. ") || strings.Contains(got.body, "\n15. ") || strings.Contains(got.body, "other models") {
		t.Fatalf("/model = %q", got.body)
	}
	e.m.HandleMessage(ctx, e.msg(chat, "/model 14", true))
	if got := e.rec.wait(t, "text"); strings.Contains(got.body, "do not recognise") || !strings.Contains(got.body, "🧠") {
		t.Fatalf("/model 14 = %q", got.body)
	}
	e.m.HandleMessage(ctx, e.msg(chat, "/model hy4", true))
	if got := e.rec.wait(t, "text"); strings.Contains(got.body, "do not recognise") {
		t.Fatalf("a model pi lists was not recognised: %q", got.body)
	}

	e.m.HandleMessage(ctx, e.msg(chat, "hi", true))
	e.rec.wait(t, "text")
	spec, _ := e.m.Spec(ag)
	raw, _ := os.ReadFile(filepath.Join(spec.Dir, "home", "pi-models"))
	var doc struct {
		Providers map[string]struct {
			BaseURL string
			Models  []struct {
				ID, API   string
				Reasoning bool
			}
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("models.json: %v\n%s", err, raw)
	}
	// No base URL: pi takes one from a model it lists on the same API.
	if p := doc.Providers["opencode-go"]; p.BaseURL != "" || len(p.Models) != 1 || p.Models[0].ID != "brand-new-model" ||
		p.Models[0].API != "anthropic-messages" || !p.Models[0].Reasoning {
		t.Fatalf("opencode-go = %+v\n%s", p, raw)
	}
}

// fakeCutOffPi is cut off by the output limit after saying it will carry
// on, and then, its context full, can no longer answer at all.
const fakeCutOffPi = `#!/bin/sh
read -r line
case "$line" in
*"make a video"*)
  echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Continuing now to build the scene."}],"usage":{"input":51,"output":112,"cacheRead":44672},"stopReason":"toolUse"}}'
  echo '{"type":"message_end","message":{"role":"assistant","content":[],"usage":{"input":365,"output":16384,"cacheRead":79360},"stopReason":"length"}}' ;;
*)
  echo '{"type":"message_end","message":{"role":"assistant","content":[],"usage":{"input":123,"output":16,"cacheRead":310016},"stopReason":"length"}}' ;;
esac
echo '{"type":"agent_settled"}'
cat >/dev/null
`

// A turn the model's limits cut short says so, rather than passing off
// the agent's last words as its answer or saying it said nothing.
func TestCutOffTurnSaysWhy(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	chat := "self@s.whatsapp.net"
	bin := filepath.Join(t.TempDir(), "pi")
	os.WriteFile(bin, []byte(fakeCutOffPi), 0o755)
	t.Setenv("HERMITATOR_PI_BIN", bin)
	if err := e.m.vault.SaveProvider(ctx, explabs(e.user.ID), "sk-explabs-secret"); err != nil {
		t.Fatal(err)
	}
	ag, _ := e.st.Agent(ctx, e.agent.ID)
	ag.Harness, ag.PiProvider = store.HarnessPi, catalog.CustomProvider("explabs")
	if err := e.m.UpdateAgent(ctx, ag); err != nil {
		t.Fatal(err)
	}
	e.link(t, chat)

	e.m.HandleMessage(ctx, e.msg(chat, "make a video", true))
	if got := e.rec.wait(t, "text"); got.body != "Continuing now to build the scene." {
		t.Fatalf("what the agent said = %q", got.body)
	}
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "cut off") || !strings.Contains(got.body, "/retry") {
		t.Fatalf("cut-off notice = %q", got.body)
	}
	if got := e.rec.wait(t, "react"); got.body != "❌" {
		t.Fatalf("reaction = %q", got.body)
	}
	e.idle(t)
	if turns, _ := e.st.Turns(ctx, e.agent.ID, 1); turns[0].Status != store.TurnError || !strings.Contains(turns[0].Output, "cut off") {
		t.Fatalf("cut-off turn recorded as %+v", turns[0])
	}

	e.m.HandleMessage(ctx, e.msg(chat, "what happened?", true))
	got := e.rec.wait(t, "text")
	for _, want := range []string{"about 310k tokens", "/new", "explabs has no context window set", "https://hermitator.example.com/settings?provider=explabs#providers"} {
		if !strings.Contains(got.body, want) {
			t.Errorf("full-context notice lacks %q: %q", want, got.body)
		}
	}
}
