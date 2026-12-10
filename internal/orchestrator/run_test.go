package orchestrator

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rahimnathwani/hermitator/internal/im"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/turn"
)

func TestTurnEndToEnd(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	chat := "self@s.whatsapp.net"

	// Without a token, the agent explains what is missing.
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "hello", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "Sign in with Claude") || !strings.Contains(got.body, "https://hermitator.example.com/settings") {
		t.Fatalf("missing-token reply = %q", got.body)
	}
	if got := e.rec.wait(t, "react"); got.body != "❌" {
		t.Fatalf("missing-token reaction = %q", got.body)
	}

	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	e.m.HandleMessage(ctx, e.msg(chat, "hello there", true))
	if got := e.rec.wait(t, "react"); got.body != "⏳" {
		t.Fatalf("first reaction = %q", got.body)
	}
	if got := e.rec.wait(t, "text"); got.body != "*echo:* hello there" {
		t.Fatalf("reply = %q", got.body)
	}
	if got := e.rec.wait(t, "react"); got.body != "✅" {
		t.Fatalf("final reaction = %q", got.body)
	}

	// The agent sends a file mid-turn.
	e.m.HandleMessage(ctx, e.msg(chat, "please send a file", true))
	if got := e.rec.wait(t, "file"); got.body != "the report|report body\n" {
		t.Fatalf("file = %q", got.body)
	}
	e.rec.wait(t, "text")
	e.idle(t)

	turns, _ := e.st.Turns(ctx, e.agent.ID, 10)
	if len(turns) != 2 || turns[0].Status != store.TurnOK || turns[0].Tools != 1 {
		t.Fatalf("turns = %+v", turns)
	}
	// Claude reported running totals of 0.01 and 0.02; each turn cost 0.01.
	for _, tr := range turns {
		if tr.CostUSD < 0.0099 || tr.CostUSD > 0.0101 {
			t.Fatalf("turn cost = %v, want 0.01 per turn", tr.CostUSD)
		}
	}
	ag, _ := e.st.Agent(ctx, e.agent.ID)
	if e.thread(chat).SessionID == "" || ag.State != sandbox.Running {
		t.Fatalf("agent after turns = %+v", ag)
	}

	// Commands are answered by hermitator without waking a turn.
	e.m.HandleMessage(ctx, e.msg(chat, "/status", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "*bot*") || !strings.Contains(got.body, "awake") {
		t.Fatalf("status = %q", got.body)
	}
	e.m.HandleMessage(ctx, e.msg(chat, "/sleep", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "stopped") {
		t.Fatalf("sleep = %q", got.body)
	}
	if ag, _ := e.st.Agent(ctx, e.agent.ID); ag.State != sandbox.Stopped {
		t.Fatalf("state after /sleep = %s", ag.State)
	}
}

func TestAbort(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	chat := "self@s.whatsapp.net"
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "sleep for a while", true))
	e.rec.wait(t, "react") // ⏳
	deadline := time.Now().Add(10 * time.Second)
	for !e.m.Status(e.agent.ID).Busy && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond) // let the job start in the guest
	e.m.HandleMessage(ctx, e.msg(chat, "/stop", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "Stopping") {
		t.Fatalf("stop reply = %q", got.body)
	}
	if got := e.rec.wait(t, "react"); got.body != "⏹" {
		t.Fatalf("reaction after abort = %q", got.body)
	}
}

// /status while a turn runs says how long it has been going and what it
// was last doing, which the stall watcher already knew.
func TestStatusWhileWorking(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "go quiet", true))
	deadline := time.Now().Add(10 * time.Second)
	for e.m.Status(e.agent.ID).Doing == "" {
		if time.Now().After(deadline) {
			t.Fatal("the turn never reported a step")
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.m.HandleMessage(ctx, e.msg(chat, "/status", true))
	got := e.rec.wait(t, "text")
	if !strings.Contains(got.body, "State: working for ") || !strings.Contains(got.body, "(last step: Bash npm test)") {
		t.Fatalf("status = %q", got.body)
	}
	e.rec.wait(t, "text")
	e.idle(t)
	e.m.HandleMessage(ctx, e.msg(chat, "/status", true))
	if got := e.rec.wait(t, "text"); strings.Contains(got.body, "last step") {
		t.Fatalf("status after the turn = %q", got.body)
	}
}

// A turn that runs on gets one progress note, edited as it goes and
// finished with how the turn ended; a quick turn gets none.
func TestProgressNote(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "quick one", true))
	e.rec.wait(t, "text")
	e.idle(t)

	e.m.HandleMessage(ctx, e.msg(chat, "go quiet", true))
	note := e.rec.wait(t, "note")
	if !strings.HasPrefix(note.body, "note-1|🔧 Working for ") || !strings.Contains(note.body, ": Bash npm test") {
		t.Fatalf("note = %q", note.body)
	}
	final := e.rec.wait(t, "edit")
	for strings.Contains(final.body, "Working") {
		final = e.rec.wait(t, "edit")
	}
	if !strings.HasPrefix(final.body, "note-1|✅ Done in ") || !strings.HasSuffix(final.body, ", 1 step") {
		t.Fatalf("final edit = %q", final.body)
	}
	e.rec.wait(t, "text")
	e.idle(t)
	e.rec.mu.Lock()
	defer e.rec.mu.Unlock()
	for _, s := range e.rec.log {
		if s.kind == "note" && s.body != note.body {
			t.Fatalf("a second note was sent: %q", s.body)
		}
	}
}

// With a speaker, whatsapp-send --voice arrives as a voice note, and the
// agent is told it can; without one, the words arrive as text.
func TestVoiceReplies(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "say it", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "all green, go home") {
		t.Fatalf("without a speaker, got %q", got.body)
	}
	e.idle(t)
	spec, _ := e.m.Spec(e.agent)
	if args, _ := os.ReadFile(filepath.Join(spec.Dir, "home", "last-args")); strings.Contains(string(args), "--voice") {
		t.Fatal("the agent was offered voice replies without a speaker")
	}

	e.m.SetSpeaker(fakeSpeaker{})
	e.m.HandleMessage(ctx, e.msg(chat, "say it", true))
	if got := e.rec.wait(t, "file"); got.body != "|OGG:all green, go home" {
		t.Fatalf("voice note = %q", got.body)
	}
	e.idle(t)
	if args, _ := os.ReadFile(filepath.Join(spec.Dir, "home", "last-args")); !strings.Contains(string(args), "whatsapp-send --voice") {
		t.Fatal("the agent was not told it can answer in voice")
	}
}

func TestRetryAfterAFailure(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	say := func(text string) { e.m.HandleMessage(ctx, e.msg(chat, text, true)) }

	say("/retry")
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "nothing to retry") {
		t.Fatalf("/retry with no turns = %q", got.body)
	}
	say("flaky thing")
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "upstream overloaded") {
		t.Fatalf("failure = %q", got.body)
	}
	e.idle(t)
	say("/retry")
	got := e.rec.wait(t, "text")
	if !strings.Contains(got.body, "flaky thing") || !strings.Contains(got.body, "retry") {
		t.Fatalf("retried reply = %q", got.body)
	}
	e.idle(t)
	say("/retry")
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "went through") {
		t.Fatalf("/retry after success = %q", got.body)
	}
}

func TestSilentTurnIsAFailure(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "say nothing", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "without replying") || !strings.Contains(got.body, "/retry") {
		t.Fatalf("silent turn = %q", got.body)
	}
	if got := e.rec.wait(t, "react"); got.body != "❌" {
		t.Fatalf("silent turn reaction = %q", got.body)
	}
	e.idle(t)
	turns, _ := e.st.Turns(ctx, e.agent.ID, 1)
	if turns[0].Status != store.TurnError || turns[0].CostUSD == 0 {
		t.Fatalf("silent turn recorded as %s costing %v", turns[0].Status, turns[0].CostUSD)
	}
}

func TestRestartTellsTheChat(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.cfg.RetryNoticeDelay = 10 * time.Millisecond
	left := &store.Turn{AgentID: e.agent.ID, AccountID: e.acct.ID, ChatJID: chat, Harness: store.HarnessClaude, Prompt: "deploy the site"}
	e.st.CreateTurn(ctx, left)
	cut, _ := e.st.InterruptRunningTurns(ctx)
	go e.m.tellInterrupted(cut)
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "restarted") || !strings.Contains(got.body, "/retry") {
		t.Fatalf("restart notice = %q", got.body)
	}
	e.m.HandleMessage(ctx, e.msg(chat, "/retry", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "deploy the site") || !strings.Contains(got.body, "restart") {
		t.Fatalf("retry of an interrupted turn = %q", got.body)
	}
}

// A reply that fails to send is sent again, in order, marked as possibly
// a duplicate; so is one a restart cut off before it went.
func TestFailedSendsAreRetried(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.rec.failTexts.Store(2)
	e.m.HandleMessage(ctx, e.msg(chat, "hello there", true))
	if got := e.rec.wait(t, "text"); got.body != resendNote+"*echo:* hello there" {
		t.Fatalf("resent reply = %q", got.body)
	}

	// Written down but never sent, as when hermitator stops mid-send.
	e.st.QueueSends(ctx, e.acct.ID, chat, []string{"part one", "part two"}, time.Now())
	for _, want := range []string{"part one", "part two"} {
		if got := e.rec.wait(t, "text"); got.body != resendNote+want {
			t.Fatalf("after a restart = %q, want %q", got.body, want)
		}
	}
	time.Sleep(300 * time.Millisecond)
	if left, _ := e.st.DueSends(ctx, time.Now().Add(time.Hour)); len(left) != 0 {
		t.Fatalf("still unsent: %+v", left)
	}
}

func TestSteeringARunningTurn(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "steer me", true))
	deadline := time.Now().Add(5 * time.Second)
	for !e.m.Status(e.agent.ID).Busy && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	e.m.HandleMessage(ctx, e.msg(chat, "actually make it blue", true))
	if got := e.rec.wait(t, "text"); got.body != "*echo:* steered 1" && !strings.Contains(got.body, "steered 1") {
		t.Fatalf("reply = %q, want the steered message taken in", got.body)
	}
	e.idle(t)
	if turns, _ := e.st.Turns(ctx, e.agent.ID, 5); len(turns) != 1 {
		t.Fatalf("%d turns; the second message should have joined the first", len(turns))
	}
	e.rec.mu.Lock()
	defer e.rec.mu.Unlock()
	seen := false
	for _, s := range e.rec.log {
		seen = seen || (s.kind == "react" && s.body == "👀")
	}
	if !seen {
		t.Fatal("the steered message was not acknowledged with 👀")
	}
}

func TestStallWarning(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.cfg.StallAfter = 1500 * time.Millisecond
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "go quiet", true))
	got := e.rec.wait(t, "text")
	if !strings.Contains(got.body, "No sign of progress") || !strings.Contains(got.body, "Bash npm test") {
		t.Fatalf("stall warning = %q", got.body)
	}
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "echo") {
		t.Fatalf("after the warning, wanted the reply; got %q", got.body)
	}
}

func TestAgentAsksWithAPoll(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "ask me", true))
	if got := e.rec.wait(t, "poll"); got.chat != chat || got.body != "Deploy to production?|Yes|No|Staging first" {
		t.Fatalf("poll = %+v", got)
	}
	e.idle(t)
	bad := []turn.HostRequest{
		{Op: "poll", Question: "Q?", Options: []string{"only one"}},
		{Op: "poll", Question: "Q?", Options: []string{"same", "same"}},
		{Op: "poll", Question: "", Options: []string{"a", "b"}},
	}
	for _, req := range bad {
		if a := e.m.poll(ctx, chatRef{m: e.m, msg: im.Message{AccountID: e.acct.ID, Chat: chat}}, req); a.OK {
			t.Errorf("sent a poll for %+v", req)
		}
	}
}

func TestRequestsAnsweredBeforeAnyChat(t *testing.T) {
	e := setup(t)
	e.m.cfg.PreviewDomain, e.m.cfg.PreviewKey = "preview.test", []byte("k")
	spec, _ := e.m.Spec(e.agent)
	dir := filepath.Join(spec.SharedDir(), turn.RequestsDir)
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "1.json"), []byte(`{"op":"preview","port":8000}`), 0o644)
	e.m.background(spec, e.agent)
	b, err := os.ReadFile(filepath.Join(dir, "1.answer.json"))
	if err != nil || !strings.Contains(string(b), "8000-"+e.agent.ID+".preview.test") {
		t.Fatalf("answer = %s, %v", b, err)
	}
}

// The prompt mentions only the guest commands the sandbox has: one
// restored from a checkpoint keeps the bundle it booted with.
func TestPromptMatchesTheGuest(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	spec, _ := e.m.Spec(e.agent)
	booted := func(tools string) {
		cfg, _ := json.Marshal(map[string]any{"mounts": []map[string]string{{"destination": turn.ToolsDir, "source": tools}}})
		os.MkdirAll(spec.Dir, 0o755)
		os.WriteFile(filepath.Join(spec.Dir, "config.json"), cfg, 0o600)
	}
	prompt := func() string {
		return e.m.agentPrompt(spec, time.UTC, im.Message{}) + e.m.historyNote(ctx, spec, e.agent, im.Message{})
	}
	booted("/var/lib/hermitator/tools/older")
	if p := prompt(); strings.Contains(p, "notify") || strings.Contains(p, "--if") || strings.Contains(p, "recall") || !strings.Contains(p, "Search them") {
		t.Fatalf("an older guest's prompt:\n%s", p)
	}
	booted(e.m.cfg.Tools)
	if p := prompt(); !strings.Contains(p, "hermitator-guest notify") || !strings.Contains(p, "--if 'COMMAND'") || !strings.Contains(p, "hermitator-guest recall") {
		t.Fatalf("the current guest's prompt:\n%s", p)
	}
}

// A dictated note and a forwarded recording are both transcribed, but the
// agent is told which it got: a voice note speaks to it, a file is material.
func TestTranscriptsSayWhatWasSent(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	e.m.SetTranscriber(fakeSTT{prompt: make(chan string, 4)})
	chat := "self@s.whatsapp.net"
	e.link(t, chat)

	for _, tc := range []struct {
		mime, want string
		voice      bool
	}{
		{"audio/ogg; codecs=opus", "[Voice note, transcribed:", true},
		{"audio/mpeg", "[Audio file, transcribed:", false},
	} {
		msg := e.msg(chat, "", true)
		msg.Media = &im.Media{Kind: "audio", MIME: tc.mime, Voice: tc.voice, Fetch: func(context.Context) ([]byte, error) { return []byte("audio"), nil }}
		e.m.HandleMessage(ctx, msg)
		if got := e.rec.wait(t, "text"); !strings.Contains(got.body, tc.want) {
			t.Errorf("%s: agent was told %q, want %q", tc.mime, got.body, tc.want)
		}
		e.idle(t)
	}
}

// A turn stopped for running too long is recorded as failed, not left
// running: a restart would then tell its chat it had been cut short.
func TestOverlongTurnIsRecorded(t *testing.T) {
	e := setup(t, func(c *Config) { c.MaxTurn = time.Second })
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "go quiet", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "The turn ran for over 1s and was stopped") {
		t.Fatalf("reply = %q", got.body)
	}
	e.idle(t)
	if turns, _ := e.st.Turns(ctx, e.agent.ID, 1); turns[0].Status != store.TurnError || !strings.Contains(turns[0].Output, "ran for over") {
		t.Fatalf("turn = %+v", turns[0])
	}
}
