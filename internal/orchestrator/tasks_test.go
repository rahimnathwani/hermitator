package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rahimnathwani/hermitator/internal/im"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/turn"
)

func TestScheduledTasks(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)

	// The agent schedules a task; hermitator tells the owner itself.
	e.m.HandleMessage(ctx, e.msg(chat, "please schedule it", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "📅 Scheduled by bot: CI check") {
		t.Fatalf("schedule notice = %q", got.body)
	}
	e.rec.wait(t, "text") // the agent's own reply
	e.idle(t)
	list, _ := e.st.Tasks(ctx, e.agent.ID)
	if len(list) != 1 || list[0].ChatJID != chat || list[0].CreatedBy != store.TaskByAgent || time.Until(list[0].NextRun) < 50*time.Minute {
		t.Fatalf("tasks = %+v", list)
	}
	task := list[0]

	// /tasks lists it; when it comes due, the reply is headed with its name.
	e.m.HandleMessage(ctx, e.msg(chat, "/tasks", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "1. CI check (once, next") {
		t.Fatalf("/tasks = %q", got.body)
	}
	e.st.SetTaskPaused(ctx, task.ID, false, time.Now().Add(-time.Second))
	e.m.runDueTasks(time.Now())
	if got := e.rec.wait(t, "text"); !strings.HasPrefix(got.body, "⏰ *CI check*") {
		t.Fatalf("task reply = %q", got.body)
	}
	e.idle(t)
	if after, _ := e.st.Task(ctx, task.ID); after.Runs != 1 || !after.NextRun.IsZero() {
		t.Fatalf("a one-off after running: runs %d, next %v", after.Runs, after.NextRun)
	}

	// The owner can set one up by asking, and pause and delete it by chat.
	cron := &store.Task{AgentID: e.agent.ID, AccountID: e.acct.ID, ChatJID: chat, Name: "daily", Prompt: "p", Cron: "0 9 * * *", NextRun: time.Now().Add(time.Hour), CreatedBy: store.TaskByOwner}
	e.st.CreateTask(ctx, cron)
	e.m.HandleMessage(ctx, e.msg(chat, "/tasks pause 1", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "Paused: daily") {
		t.Fatalf("/tasks pause = %q", got.body)
	}
	e.m.HandleMessage(ctx, e.msg(chat, "/tasks delete 1", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "Deleted: daily") {
		t.Fatalf("/tasks delete = %q", got.body)
	}
	if list, _ := e.st.Tasks(ctx, e.agent.ID); len(list) != 0 {
		t.Fatalf("tasks left: %+v", list)
	}
}

// A scheduled run with nothing to say stays quiet, says when it is late,
// and is not queued again while the last run is still waiting.
func TestQuietScheduledRuns(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	task := &store.Task{AgentID: e.agent.ID, AccountID: e.acct.ID, ChatJID: chat, Name: "watch", Prompt: "tell me if there is anything, or nothing new",
		Cron: "*/5 * * * *", NextRun: time.Now().Add(-time.Hour), CreatedBy: store.TaskByOwner}
	e.st.CreateTask(ctx, task)
	e.m.runDueTasks(time.Now())
	e.st.SetTaskPaused(ctx, task.ID, false, time.Now().Add(-time.Second))
	e.m.runDueTasks(time.Now()) // the first run has not finished
	time.Sleep(200 * time.Millisecond)
	e.idle(t)
	e.rec.mu.Lock()
	for _, s := range e.rec.log[1:] { // after the link reply
		if s.kind == "text" {
			t.Errorf("a quiet run sent %q", s.body)
		}
	}
	e.rec.mu.Unlock()
	var runs []*store.Turn
	turns, _ := e.st.Turns(ctx, e.agent.ID, 10)
	for _, tr := range turns {
		if strings.Contains(tr.Input, "Scheduled task") {
			runs = append(runs, tr)
		}
	}
	// Copies waiting together would share one turn, so count the prompts.
	if len(runs) != 1 || runs[0].Status != store.TurnOK || strings.Count(runs[0].Prompt, "[Scheduled task") != 1 {
		t.Fatalf("runs = %+v", runs)
	}
	if !strings.Contains(runs[0].Prompt, "1h00m late: it was due at") || !strings.Contains(runs[0].Prompt, "reply with just NO_REPLY") {
		t.Fatalf("prompt = %q", runs[0].Prompt)
	}

	// The same answer to the owner is sent: only scheduled runs may stay quiet.
	e.m.HandleMessage(ctx, e.msg(chat, "there is nothing new", true))
	if got := e.rec.wait(t, "text"); got.body != "NO_REPLY" {
		t.Fatalf("reply to the owner = %q", got.body)
	}
}

// A task with a check runs its turn only when the check prints something,
// leaves the agent as idle as it was, and reports a failing check once.
func TestTaskChecks(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretEnvPrefix+"WATCH_TOKEN", "s3cret-value")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	task := func(name, check string) *store.Task {
		tk := &store.Task{AgentID: e.agent.ID, AccountID: e.acct.ID, ChatJID: chat, Name: name, Prompt: "look into it",
			Cron: "*/5 * * * *", NextRun: time.Now().Add(-time.Second), CreatedBy: store.TaskByAgent, Check: check}
		e.st.CreateTask(ctx, tk)
		return tk
	}
	settle := func() {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			e.m.mu.Lock()
			n := len(e.m.checking)
			e.m.mu.Unlock()
			if n == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("checks never finished")
			}
		}
		time.Sleep(100 * time.Millisecond)
		e.idle(t)
	}
	runs := func() (n int) {
		turns, _ := e.st.Turns(ctx, e.agent.ID, 20)
		for _, tr := range turns {
			if strings.Contains(tr.Input, "Scheduled task") {
				n++
			}
		}
		return n
	}

	quiet := task("quiet", "true")
	e.m.runDueTasks(time.Now())
	settle()
	if n := runs(); n != 0 {
		t.Fatalf("%d runs for a check that printed nothing", n)
	}
	if st := e.m.Status(e.agent.ID); time.Since(st.LastActive) < time.Hour {
		t.Fatalf("a check counted as activity, keeping the agent awake: %+v", st)
	}
	e.st.DeleteTask(ctx, quiet.ID)

	found := task("found", `test "$WATCH_TOKEN" = s3cret-value && printf 'build 41 failed'`)
	e.m.runDueTasks(time.Now())
	if got := e.rec.wait(t, "text"); !strings.HasPrefix(got.body, "⏰ *found*") {
		t.Fatalf("run = %q", got.body)
	}
	settle()
	turns, _ := e.st.Turns(ctx, e.agent.ID, 1)
	if p := turns[0].Prompt; !strings.Contains(p, "printed:\n```\nbuild 41 failed\n```") {
		t.Fatalf("prompt = %q", p)
	}
	e.st.DeleteTask(ctx, found.ID)

	broken := task("broken", "echo oops >&2; echo s3cret-value; exit 4")
	e.m.runDueTasks(time.Now())
	got := e.rec.wait(t, "text")
	if !strings.Contains(got.body, "check for scheduled task *broken* failed") || !strings.Contains(got.body, "exit code 4: oops") || strings.Contains(got.body, "s3cret") {
		t.Fatalf("failure notice = %q", got.body)
	}
	settle()
	e.st.SetTaskPaused(ctx, broken.ID, false, time.Now().Add(-time.Second))
	e.m.runDueTasks(time.Now()) // fails again, quietly
	settle()
	e.rec.mu.Lock()
	notices := 0
	for _, s := range e.rec.log {
		if strings.Contains(s.body, "*broken* failed") {
			notices++
		}
	}
	e.rec.mu.Unlock()
	if notices != 1 {
		t.Fatalf("%d failure notices, want 1", notices)
	}
	if n := runs(); n != 1 {
		t.Fatalf("%d runs; only the check that found something should have run", n)
	}
}

func TestScheduleValidation(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	chat := chatRef{m: e.m, msg: im.Message{AccountID: e.acct.ID, Chat: "self@s.whatsapp.net"}}
	for _, req := range []turn.HostRequest{
		{Op: "schedule", Cron: "* * * * *", Prompt: "too often"},
		{Op: "schedule", Cron: "0 9 30 2 *", Prompt: "never"},
		{Op: "schedule", In: "-1h", Prompt: "past"},
		{Op: "schedule", In: "500d", Prompt: "bad duration"},
		{Op: "schedule", In: "1h"},
	} {
		if _, err := e.m.newTask(ctx, e.agent, chat, req, store.TaskByAgent); err == nil {
			t.Errorf("accepted %+v", req)
		}
	}
	if _, err := e.m.newTask(ctx, e.agent, chatRef{m: e.m}, turn.HostRequest{In: "1h", Prompt: "p"}, store.TaskByAgent); err == nil {
		t.Error("scheduled a task with no chat to run in")
	}
}

// A job started with notify starts a turn of its own when it ends, with
// how it went, headed with its name.
func TestNotifyStartsATurn(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "run the suite", true))
	e.rec.wait(t, "text") // the turn's own reply
	if got := e.rec.wait(t, "text"); !strings.HasPrefix(got.body, "🔔 *suite*") || got.chat != chat {
		t.Fatalf("report = %+v", got)
	}
	e.idle(t)
	turns, _ := e.st.Turns(ctx, e.agent.ID, 1)
	if p := turns[0].Prompt; !strings.Contains(p, "exit code 3") || !strings.Contains(p, "FAILED: 2 tests") || !strings.Contains(p, "compiling") {
		t.Fatalf("report prompt = %q", p)
	}

	// Background jobs may only start so many turns an hour.
	a := e.m.actor(e.agent.ID)
	a.outbox.Lock()
	for range maxWakesPerHour {
		a.wakes = append(a.wakes, time.Now())
	}
	a.outbox.Unlock()
	if ans := e.m.wake(e.agent, chatRef{m: e.m, msg: im.Message{AccountID: e.acct.ID, Chat: chat}}, turn.HostRequest{Op: "wake", Prompt: "again"}); ans.OK {
		t.Fatalf("a wake past the limit: %+v", ans)
	}
}

func TestBackgroundMessages(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "run it in the background", true))
	e.rec.wait(t, "text") // the turn's own reply
	e.idle(t)
	if got := e.rec.wait(t, "text"); got.body != "background job done" || got.chat != chat {
		t.Fatalf("background message = %+v", got)
	}
}

// What a background job sends goes to the chat whose turn started it,
// even after another chat has spoken; a turn ID the sandbox made up
// changes nothing.
func TestBackgroundOutputGoesToItsChat(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	a, b := "self@s.whatsapp.net", "other@s.whatsapp.net"
	e.link(t, a)
	e.link(t, b)
	e.m.HandleMessage(ctx, e.msg(a, "hello a", true))
	e.rec.wait(t, "text")
	e.idle(t)
	turns, _ := e.st.Turns(ctx, e.agent.ID, 1)
	fromA := turns[0].ID
	e.m.HandleMessage(ctx, e.msg(b, "hello b", true))
	e.rec.wait(t, "text")
	e.idle(t)

	spec, _ := e.m.Spec(e.agent)
	outbox := filepath.Join(spec.SharedDir(), turn.OutboxDir)
	os.MkdirAll(outbox, 0o755)
	os.WriteFile(filepath.Join(outbox, "1-text.meta.json"), []byte(`{"text":"done, from a's job","turn":"`+fromA+`"}`), 0o644)
	os.WriteFile(filepath.Join(outbox, "2-text.meta.json"), []byte(`{"text":"made up","turn":"not-a-turn"}`), 0o644)
	e.m.background(spec, e.agent)
	want := map[string]string{"done, from a's job": a, "made up": b}
	for range want {
		got := e.rec.wait(t, "text")
		if want[got.body] != got.chat {
			t.Fatalf("%q went to %s", got.body, got.chat)
		}
	}
}
