package orchestrator

import (
	"context"
	"strings"
	"testing"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// /provider numbers the pi providers the owner has a key for, switches
// by number or name, puts the model back to the new provider's default,
// and keeps the conversation.
func TestProviderCommand(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	say := func(text string) string {
		e.m.HandleMessage(ctx, e.msg(chat, text, true))
		return e.rec.wait(t, "text").body
	}
	if got := say("/provider"); !strings.Contains(got, "/switch pi first") {
		t.Fatalf("/provider on Claude Code = %q", got)
	}

	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretDeepSeekKey, "sk-deepseek")
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretCoralBricksKey, "sk-coral")
	ag, _ := e.st.Agent(ctx, e.agent.ID)
	ag.Harness, ag.PiProvider, ag.Model, ag.Effort = store.HarnessPi, catalog.ProviderDeepSeek, "deepseek-flash", "high"
	if err := e.m.UpdateAgent(ctx, ag); err != nil {
		t.Fatal(err)
	}
	e.st.SetThreadSession(ctx, store.ThreadKey{AgentID: e.agent.ID, AccountID: e.acct.ID, ChatJID: chat}, "keep-me")

	got := say("/provider")
	if !strings.Contains(got, "uses DeepSeek") || !strings.Contains(got, "1. DeepSeek (current)\n2. Coral Bricks") ||
		!strings.Contains(got, "No key or login yet for ChatGPT, OpenRouter, OpenCode Go") {
		t.Fatalf("/provider list = %q", got)
	}
	if got := say("/provider 3"); !strings.Contains(got, "no provider 3") {
		t.Fatalf("/provider 3 = %q", got)
	}
	if got := say("/provider openrouter"); !strings.Contains(got, "no key or login for OpenRouter") {
		t.Fatalf("/provider without a key = %q", got)
	}
	if got := say("/provider nonsense"); !strings.Contains(got, "do not know") {
		t.Fatalf("/provider nonsense = %q", got)
	}
	if got := say("/provider deepseek"); !strings.Contains(got, "already uses DeepSeek") {
		t.Fatalf("/provider current = %q", got)
	}
	got = say("/provider coral bricks")
	if !strings.Contains(got, "uses Coral Bricks, with the default model ("+catalog.DefaultModelFor(catalog.ProviderCoralBricks)+") at high effort") || !strings.Contains(got, "/new") {
		t.Fatalf("/provider coral bricks = %q", got)
	}
	ag, _ = e.st.Agent(ctx, e.agent.ID)
	if ag.PiProvider != catalog.ProviderCoralBricks || ag.Model != "" || ag.Effort != "high" {
		t.Fatalf("after switching: provider %q model %q effort %q", ag.PiProvider, ag.Model, ag.Effort)
	}
	if e.thread(chat).SessionID != "keep-me" {
		t.Fatal("switching provider dropped the conversation")
	}
	if got := say("/provider 1"); !strings.Contains(got, "uses DeepSeek") {
		t.Fatalf("/provider 1 = %q", got)
	}
}
