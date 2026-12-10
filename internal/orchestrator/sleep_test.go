package orchestrator

import (
	"context"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/store"
)

func TestAgentsMoveWhenTheSubnetChanges(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if e.agent.IP != "10.88.0.2" {
		t.Fatalf("agent starts at %s", e.agent.IP)
	}
	cfg := e.m.cfg
	cfg.Subnet = netip.MustParsePrefix("10.231.0.0/16")
	m2 := New(cfg, e.st, e.m.vault, &sandbox.Local{}, e.m.log)
	if err := m2.Start(ctx); err != nil {
		t.Fatal(err)
	}
	ag, _ := e.st.Agent(ctx, e.agent.ID)
	if ag.IP != "10.231.0.2" {
		t.Fatalf("after the subnet changed the agent is at %s", ag.IP)
	}
}

func TestWorkAtRisk(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	spec, _ := e.m.Spec(e.agent)
	repo := filepath.Join(spec.Dir, "workspace", "shop")
	os.MkdirAll(repo, 0o755)
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-q")
	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a"), 0o644)
	git("add", "a.txt")
	git("commit", "-q", "-m", "one")
	os.WriteFile(filepath.Join(repo, "b.txt"), []byte("b"), 0o644)
	got, err := e.m.WorkAtRisk(ctx, e.agent.ID)
	if err != nil || len(got) != 1 || got[0] != (RepoAtRisk{"/workspace/shop", 1, 1}) {
		t.Fatalf("WorkAtRisk = %+v, %v", got, err)
	}
}

func TestCompactBeforeSleep(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "fill up", true))
	e.rec.wait(t, "text")
	e.idle(t)
	ag, _ := e.st.Agent(ctx, e.agent.ID)
	if turns, _ := e.st.Turns(ctx, ag.ID, 1); e.thread(chat).ContextTokens != 70000 || turns[0].ContextTokens != 70000 {
		t.Fatalf("conversation size = %d, turn's = %d", e.thread(chat).ContextTokens, turns[0].ContextTokens)
	}
	ag.IdleTimeout = time.Second
	e.st.UpdateAgentSettings(ctx, ag)
	time.Sleep(1100 * time.Millisecond)
	reap := func() { e.m.actor(ag.ID).call(func(a *actor) error { a.reap(); return nil }) }

	reap() // compacts instead of sleeping
	deadline := time.Now().Add(10 * time.Second)
	var compaction *store.Turn
	for compaction == nil && time.Now().Before(deadline) {
		if turns, _ := e.st.Turns(ctx, ag.ID, 1); strings.Contains(turns[0].Input, "Compacting") && turns[0].Status != store.TurnRunning {
			compaction = turns[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	if compaction == nil || compaction.Status != store.TurnOK || !strings.Contains(compaction.Output, "70000") {
		t.Fatalf("compaction = %+v", compaction)
	}
	if got := e.thread(chat).ContextTokens; got != 0 {
		t.Fatalf("size after compacting = %d", got)
	}
	e.idle(t)
	reap() // now it sleeps, without compacting again
	if st := e.m.Status(ag.ID).State; st == sandbox.Running {
		t.Fatalf("state after compacting = %s", st)
	}
	spec, _ := e.m.Spec(ag)
	matches, _ := filepath.Glob(filepath.Join(spec.Dir, "*", "compactions"))
	if len(matches) != 1 {
		t.Fatal("no record of the fake's compaction")
	}
	if b, _ := os.ReadFile(matches[0]); strings.Count(string(b), "\n") != 1 || !strings.Contains(string(b), "/compact You will go on") || !strings.Contains(string(b), "do not act again on requests in it") || !strings.Contains(string(b), "dated, past-tense facts (today is ") {
		t.Fatalf("compactions: %q", b)
	}
}

// Before sleeping, an agent with enough new turns reviews a throwaway copy
// of its conversation for things to remember, with its last system prompt
// so the copy reads from the cache; it puts doubtful lines to the user.
func TestReviewBeforeSleep(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	spec, _ := e.m.Spec(e.agent)
	file := func(name string) string {
		matches, _ := filepath.Glob(filepath.Join(spec.Dir, "*", name))
		if len(matches) != 1 {
			return ""
		}
		b, _ := os.ReadFile(matches[0])
		return string(b)
	}
	systemOf := func(args string) string {
		_, after, _ := strings.Cut(args, "--append-system-prompt\n")
		return after
	}
	a := e.m.actor(e.agent.ID)
	reap := func() { a.call(func(a *actor) error { a.reap(); return nil }) }
	var turnArgs string
	review := func() *store.Turn {
		t.Helper()
		for range reviewAfter - 1 {
			e.st.CountReviewTurn(ctx, store.ThreadKey{AgentID: e.agent.ID, AccountID: e.acct.ID, ChatJID: chat})
		}
		e.m.HandleMessage(ctx, e.msg(chat, "hello", true)) // the tenth
		e.rec.wait(t, "text")
		e.idle(t)
		turnArgs = file("last-args")
		ag, _ := e.st.Agent(ctx, e.agent.ID)
		ag.IdleTimeout = time.Second
		e.st.UpdateAgentSettings(ctx, ag)
		time.Sleep(1100 * time.Millisecond)
		reap()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if turns, _ := e.st.Turns(ctx, e.agent.ID, 1); strings.Contains(turns[0].Input, "Looking back") && turns[0].Status != store.TurnRunning {
				return turns[0]
			}
		}
		t.Fatal("no review ran")
		return nil
	}

	before := e.thread(chat)
	rec := review()
	if rec.Status != store.TurnOK || rec.CostUSD < 0.2 || rec.CostUSD > 0.25 {
		t.Fatalf("review = %+v", rec)
	}
	args := file("last-args")
	if !strings.Contains(args, "--fork-session") || !strings.Contains(systemOf(args), "You are running inside hermitator") ||
		systemOf(args) != systemOf(turnArgs) {
		t.Fatalf("review args:\n%s\nlast turn's:\n%s", args, turnArgs)
	}
	if !strings.Contains(file(".claude/CLAUDE.md"), "staging listens on 8443") {
		t.Fatal("nothing was remembered")
	}
	if matches, _ := filepath.Glob(filepath.Join(spec.Dir, "*", ".claude", "projects", "w", "fork-*.jsonl")); len(matches) != 0 {
		t.Fatalf("the review's copy was kept: %v", matches)
	}
	after := e.thread(chat)
	if after.SessionID == "" || after.SessionID != before.SessionID && before.SessionID != "" || after.ReviewTurns != 0 {
		t.Fatalf("after the review: session %q (was %q), review turns %d", after.SessionID, before.SessionID, after.ReviewTurns)
	}
	e.idle(t)
	reap() // nothing more to do before sleep
	if st := e.m.Status(e.agent.ID).State; st == sandbox.Running {
		t.Fatalf("state after the review = %s", st)
	}
	e.rec.mu.Lock()
	for _, s := range e.rec.log {
		if strings.Contains(s.body, "Memory") || strings.Contains(s.body, "NO_REPLY") {
			t.Errorf("a quiet review said %q", s.body)
		}
	}
	e.rec.mu.Unlock()

	// A line that looks out of date is put to the user.
	matches, _ := filepath.Glob(filepath.Join(spec.Dir, "*", ".claude", "CLAUDE.md"))
	os.WriteFile(matches[0], []byte("## Remembered\n- stale fact\n"), 0o644)
	review()
	for {
		got := e.rec.wait(t, "text")
		if strings.HasPrefix(got.body, "🧠 *Memory*") {
			if !strings.Contains(got.body, "stale fact") {
				t.Fatalf("question = %q", got.body)
			}
			break
		}
	}
	time.Sleep(200 * time.Millisecond)
	e.idle(t)
}

// A compaction that cannot start, here because the owner removed their
// Claude token after the last turn, must not keep the agent awake.
func TestCompactWithoutCredentialsSleeps(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "fill up", true))
	e.rec.wait(t, "text")
	e.idle(t)
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "")
	ag, _ := e.st.Agent(ctx, e.agent.ID)
	ag.IdleTimeout = time.Second
	e.st.UpdateAgentSettings(ctx, ag)
	time.Sleep(1100 * time.Millisecond)
	a := e.m.actor(ag.ID)
	reap := func() { a.call(func(a *actor) error { a.reap(); return nil }) }
	busy := func() (b bool) { a.call(func(a *actor) error { b = a.busy(); return nil }); return }

	reap() // tries to compact, and cannot
	for deadline := time.Now().Add(10 * time.Second); busy(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the compaction never ended")
		}
	}
	reap()
	if st := e.m.Status(ag.ID).State; st == sandbox.Running {
		t.Fatalf("state = %s, want asleep", st)
	}
	if turns, _ := e.st.Turns(ctx, ag.ID, 1); strings.Contains(turns[0].Input, "Compacting") {
		t.Fatalf("recorded a compaction that never ran: %+v", turns[0])
	}
}
