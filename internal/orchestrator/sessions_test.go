package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/turn"
)

// /compact summarises the chat's conversation now, holding the turn slot
// while it does.
func TestCompactCommand(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "/compact", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "no conversation") {
		t.Fatalf("before any turn: %q", got.body)
	}
	e.m.HandleMessage(ctx, e.msg(chat, "fill up", true))
	e.rec.wait(t, "text")
	e.idle(t)
	e.m.HandleMessage(ctx, e.msg(chat, "/compact", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "Compacting") {
		t.Fatalf("first reply = %q", got.body)
	}
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "Compacted") || !strings.Contains(got.body, "70k") {
		t.Fatalf("second reply = %q", got.body)
	}
	e.idle(t)
	if got := e.thread(chat).ContextTokens; got != 0 {
		t.Fatalf("size after compacting = %d", got)
	}
	if turns, _ := e.st.Turns(ctx, e.agent.ID, 1); !strings.Contains(turns[0].Input, "Compacting") || turns[0].Status != store.TurnOK {
		t.Fatalf("last turn = %+v", turns[0])
	}
}

func TestModelAndEffort(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	say := func(text string) string {
		e.m.HandleMessage(ctx, e.msg(chat, text, true))
		return e.rec.wait(t, "text").body
	}

	if got := say("/model"); !strings.Contains(got, "default model") || !strings.Contains(got, "opus") {
		t.Fatalf("/model = %q", got)
	}
	// Numbered, like /sessions, so a phone need not type an ID.
	if got := say("/model"); !strings.Contains(got, "1. fable\n2. opus\n3. sonnet\n4. haiku\n5. claude-opus-5-6") || !strings.Contains(got, "/model N switches") {
		t.Fatalf("/model list = %q", got)
	}
	if got := say("/model 5"); !strings.Contains(got, "uses claude-opus-5-6") || strings.Contains(got, "do not recognise") {
		t.Fatalf("/model 5 = %q", got)
	}
	if got := say("/model 3"); !strings.Contains(got, "uses sonnet") {
		t.Fatalf("/model 3 = %q", got)
	}
	if got := say("/model"); !strings.Contains(got, "3. sonnet (current)") {
		t.Fatalf("/model after choosing = %q", got)
	}
	if got := say("/model 9"); !strings.Contains(got, "no model 9") {
		t.Fatalf("/model 9 = %q", got)
	}
	if got := say("/model Opus"); !strings.Contains(got, "uses opus") {
		t.Fatalf("/model opus = %q", got)
	}
	if got := say("/effort extreme"); !strings.Contains(got, "does not take") {
		t.Fatalf("/effort extreme = %q", got)
	}
	if got := say("/effort high"); !strings.Contains(got, "opus at high effort") {
		t.Fatalf("/effort high = %q", got)
	}
	if got := say("/model claude-nonsense-9"); !strings.Contains(got, "claude-nonsense-9") || strings.Contains(got, "do not recognise") {
		t.Fatalf("full model IDs should pass without a warning: %q", got)
	}
	if got := say("/model gpt-4"); !strings.Contains(got, "do not recognise") {
		t.Fatalf("unknown model got no warning: %q", got)
	}
	say("/model opus")

	say("hello")
	e.idle(t)
	if a := e.lastArgs(t); !strings.Contains(a, "--model\nopus") || !strings.Contains(a, "--effort\nhigh") {
		t.Fatalf("turn args:\n%s", a)
	}
	turns, _ := e.st.Turns(ctx, e.agent.ID, 1)
	if turns[0].Model != "fake" {
		t.Fatalf("turn did not record the model the harness reported: %q", turns[0].Model)
	}

	// /once applies to one turn only.
	if got := say("/once haiku max: quick one"); !strings.Contains(got, "quick one") {
		t.Fatalf("/once reply = %q", got)
	}
	e.idle(t)
	if a := e.lastArgs(t); !strings.Contains(a, "--model\nhaiku") || !strings.Contains(a, "--effort\nmax") {
		t.Fatalf("/once args:\n%s", a)
	}
	say("back to normal")
	e.idle(t)
	if a := e.lastArgs(t); !strings.Contains(a, "--model\nopus") || !strings.Contains(a, "--effort\nhigh") {
		t.Fatalf("args after /once:\n%s", a)
	}

	// Switching harness drops settings that mean nothing to pi.
	say("/switch pi")
	ag, _ := e.st.Agent(ctx, e.agent.ID)
	if ag.Model != "" || ag.Effort != "high" {
		t.Fatalf("after /switch pi: model %q effort %q", ag.Model, ag.Effort)
	}
}

func TestParseOnce(t *testing.T) {
	claude := &store.Agent{Harness: store.HarnessClaude}
	cases := []struct{ in, model, effort, text string }{
		{"opus max: review this design", "opus", "max", "review this design"},
		{"high: think hard", "", "high", "think hard"},
		{"Opus review this", "opus", "", "review this"},
		{"max opus what now", "opus", "max", "what now"},
		{"check this: the logs", "", "", "check this: the logs"},
		{"just a question", "", "", "just a question"},
		{"claude-opus-5-5 low: hi", "claude-opus-5-5", "low", "hi"},
	}
	for _, c := range cases {
		m, e, text := parseOnce(claude, catalog.ClaudeModels, c.in)
		if m != c.model || e != c.effort || text != c.text {
			t.Errorf("parseOnce(%q) = %q, %q, %q; want %q, %q, %q", c.in, m, e, text, c.model, c.effort, c.text)
		}
	}
	pi := &store.Agent{Harness: store.HarnessPi, PiProvider: catalog.ProviderDeepSeek}
	if m, e, text := parseOnce(pi, catalog.PiModels[catalog.ProviderDeepSeek], "deepseek-flash minimal: hi"); m != "deepseek-flash" || e != "minimal" || text != "hi" {
		t.Errorf("pi parseOnce = %q, %q, %q", m, e, text)
	}
}

func TestUsageAndPlan(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	say := func(text string) string {
		e.m.HandleMessage(ctx, e.msg(chat, text, true))
		return e.rec.wait(t, "text").body
	}
	if got := say("/plan"); !strings.Contains(got, "has not made a task list") {
		t.Fatalf("/plan before any = %q", got)
	}
	if got := say("plan it"); !strings.Contains(got, "5-hour allowance is 95% used") {
		t.Fatalf("90%% warning = %q", got)
	}
	e.rec.wait(t, "text") // the reply
	e.idle(t)
	if got := say("/usage"); !strings.Contains(got, "5-hour: 95% used") || !strings.Contains(got, "weekly: 40% used") || !strings.Contains(got, "Today: $0.01") {
		t.Fatalf("/usage = %q", got)
	}
	if got := say("/plan"); !strings.Contains(got, "✅ Fix the navbar") || !strings.Contains(got, "▶️ Run the tests") {
		t.Fatalf("/plan = %q", got)
	}
	// A second report over 90% does not warn again.
	say("plan it")
	e.idle(t)
	e.rec.mu.Lock()
	warnings := 0
	for _, s := range e.rec.log {
		if strings.Contains(s.body, "allowance is") {
			warnings++
		}
	}
	e.rec.mu.Unlock()
	if warnings != 1 {
		t.Fatalf("%d usage warnings, want 1", warnings)
	}
}

func TestSessionsResumeFork(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	say := func(text string) string {
		e.m.HandleMessage(ctx, e.msg(chat, text, true))
		return e.rec.wait(t, "text").body
	}
	say("first topic")
	e.idle(t)
	first := e.thread(chat).SessionID
	say("/new")
	say("second topic")
	e.idle(t)
	if got := say("/sessions"); !strings.Contains(got, "1. (current) second topic") || !strings.Contains(got, "2. first topic") ||
		!strings.Contains(got, "1 turn, $0.") || !strings.Contains(got, "API prices") {
		t.Fatalf("/sessions = %q", got)
	}
	if got := say("/resume 2"); !strings.Contains(got, "Back to: first topic") {
		t.Fatalf("/resume = %q", got)
	}
	if got := e.thread(chat).SessionID; got != first {
		t.Fatalf("session after /resume = %s, want %s", got, first)
	}
	if got := say("/fork"); !strings.Contains(got, "branches off") {
		t.Fatalf("/fork = %q", got)
	}
	say("a branch")
	e.idle(t)
	if a := e.lastArgs(t); !strings.Contains(a, "--resume\n"+first) || !strings.Contains(a, "--fork-session") {
		t.Fatalf("forked turn args:\n%s", a)
	}
	say("after the branch")
	e.idle(t)
	if a := e.lastArgs(t); strings.Contains(a, "--fork-session") {
		t.Fatal("forked again on the following turn")
	}
}

func TestPreviewCommands(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	say := func(text string) string {
		e.m.HandleMessage(ctx, e.msg(chat, text, true))
		return e.rec.wait(t, "text").body
	}
	if got := say("/preview 3000"); !strings.Contains(got, "not set up") {
		t.Fatalf("without a preview domain: %q", got)
	}
	e.m.cfg.PreviewDomain, e.m.cfg.PreviewKey = "preview.test", []byte("k")
	got := say("/preview 3000")
	want := "https://3000-" + e.agent.ID + ".preview.test/?" + PreviewParam + "="
	if !strings.Contains(got, want) {
		t.Fatalf("/preview 3000 = %q", got)
	}
	spec, _ := e.m.Spec(e.agent)
	ans := e.m.answer(ctx, spec, e.agent, chatRef{m: e.m}, turn.HostRequest{Op: "preview", Port: 3000})
	if !ans.OK || !strings.Contains(got, ans.Message) {
		t.Fatalf("the agent's link %q differs from the owner's", ans.Message)
	}
	if ans := e.m.answer(ctx, spec, e.agent, chatRef{m: e.m}, turn.HostRequest{Op: "preview", Port: 70000}); ans.OK {
		t.Fatal("a preview of port 70000")
	}
	if got := say("/previews"); !strings.Contains(got, "3000: "+want) {
		t.Fatalf("/previews = %q", got)
	}
	if got := say("/previews off"); !strings.Contains(got, "1 port") {
		t.Fatalf("/previews off = %q", got)
	}
	if id, port, ok := e.m.ParsePreviewHost("3000-" + e.agent.ID + ".PREVIEW.test"); !ok || id != e.agent.ID || port != 3000 {
		t.Fatal("hostname not parsed")
	}
	for _, h := range []string{"preview.test", "x.3000-a.preview.test", "0-a.preview.test", "3000-.preview.test", "3000-a.preview.test.evil"} {
		if _, _, ok := e.m.ParsePreviewHost(h); ok {
			t.Errorf("%s parsed as a preview host", h)
		}
	}
}

// A long catalogue (OpenRouter's has hundreds) numbers only its usual
// models; the rest are named.
func TestModelListLong(t *testing.T) {
	var all []string
	for i := range 30 {
		all = append(all, fmt.Sprintf("m%d", i))
	}
	numbered := numberedModels([]string{"m3", "m7"}, all)
	if strings.Join(numbered, " ") != "m3 m7" {
		t.Fatalf("numbered = %q", numbered)
	}
	ag := &store.Agent{Name: "bot", Harness: store.HarnessPi, Model: "m7"}
	got := modelList(ag, numbered, "m3", "any of the 28 other models OpenRouter offers")
	if !strings.Contains(got, "1. m3 (default)\n2. m7 (current)") || !strings.HasSuffix(got, "For any of the 28 other models OpenRouter offers, send /model NAME.") {
		t.Fatalf("list = %q", got)
	}
}
