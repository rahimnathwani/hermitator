package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rahimnathwani/hermitator/internal/im"
	"github.com/rahimnathwani/hermitator/internal/store"
)

const chatsMe = "447700900123"

// linkedGroup is a setup with the owner's group linked to the agent, and
// a message in it to vary.
func linkedGroup(t *testing.T, size int, opts ...any) (*env, func(text string) im.Message) {
	e := setup(t, opts...)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	e.st.AddOwnerNumber(ctx, e.user.ID, chatsMe)
	e.st.PutRoute(ctx, &store.Route{AccountID: e.acct.ID, ChatJID: "team@g.us", AgentID: e.agent.ID})
	return e, func(text string) im.Message {
		m := e.inGroup(chatsMe, text)
		m.GroupSize = size
		return m
	}
}

func TestChatMakesALinkedGroup(t *testing.T) {
	e, msg := linkedGroup(t, 2)
	ctx := context.Background()
	e.m.HandleMessage(ctx, msg("/chat  fix the\nlogin page"))
	if got := e.rec.wait(t, "group"); got.body != "fix the login page|"+chatsMe {
		t.Fatalf("group = %q", got.body)
	}
	for {
		if got := e.rec.wait(t, "tag"); got.chat == "new@g.us" {
			if got.body != "bot" {
				t.Fatalf("tag = %q; want the agent's name", got.body)
			}
			break
		}
	}
	if got := e.rec.wait(t, "text"); got.chat != "new@g.us" || !strings.Contains(got.body, "*bot*") || strings.Contains(got.body, "one thing at a time") {
		t.Fatalf("first message = %+v", got)
	}
	if got := e.rec.wait(t, "text"); got.chat != "team@g.us" || !strings.Contains(got.body, "fix the login page") {
		t.Fatalf("answer = %+v", got)
	}

	// The new group reaches the same agent, in a conversation of its own.
	there := msg("hello")
	there.Chat = "new@g.us"
	e.m.HandleMessage(ctx, there)
	if got := e.rec.wait(t, "text"); got.chat != "new@g.us" || !strings.HasSuffix(got.body, "hello") {
		t.Fatalf("reply = %+v", got)
	}
	e.idle(t)
	if e.thread("new@g.us").SessionID == "" || e.thread("team@g.us").SessionID != "" {
		t.Fatal("the new group has no conversation of its own")
	}
}

func TestChatWithoutANameOrPermission(t *testing.T) {
	e, msg := linkedGroup(t, 2, serial)
	e.rec.invite = "https://chat.whatsapp.com/abc"
	e.m.HandleMessage(context.Background(), msg("/chat"))
	if got := e.rec.wait(t, "group"); got.body != "bot 2|"+chatsMe {
		t.Fatalf("group = %q", got.body)
	}
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "one thing at a time") {
		t.Fatalf("first message = %q; want it to say messages wait", got.body)
	}
	if got := e.rec.wait(t, "text"); got.chat != "team@g.us" || !strings.Contains(got.body, e.rec.invite) {
		t.Fatalf("answer = %+v; want the link to join by", got)
	}
}

func TestChatThatCannotBeMade(t *testing.T) {
	e, msg := linkedGroup(t, 2)
	ctx := context.Background()
	e.rec.groupErr = errors.New("rate-overlimit")
	e.m.HandleMessage(ctx, msg("/chat x"))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "rate-overlimit") || !strings.Contains(got.body, "/link bot") {
		t.Fatalf("answer = %q", got.body)
	}
	e.st.SetAccountKind(ctx, e.acct.ID, store.KindPersonal)
	e.m.HandleMessage(ctx, msg("/chat x"))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "your own number") {
		t.Fatalf("answer = %q", got.body)
	}
}

func TestMemberTagFollowsTheName(t *testing.T) {
	e, msg := linkedGroup(t, 2)
	ctx := context.Background()
	// Tried again after a failure, and then only when the name changes.
	e.rec.failTags.Store(1)
	e.m.HandleMessage(ctx, msg("/help"))
	e.rec.wait(t, "text")
	e.m.bg.Wait()
	e.m.HandleMessage(ctx, msg("/help"))
	if got := e.rec.wait(t, "tag"); got.body != "bot" {
		t.Fatalf("tag = %q", got.body)
	}
	e.m.bg.Wait()
	e.m.HandleMessage(ctx, msg("/help"))
	e.rec.wait(t, "text")
	e.agent.Name = "Ferris"
	if err := e.m.UpdateAgent(ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	e.m.HandleMessage(ctx, msg("/help"))
	if got := e.rec.wait(t, "tag"); got.body != "Ferris" {
		t.Fatalf("next tag = %q; want it sent only for the new name", got.body)
	}
	e.m.bg.Wait()
	e.m.HandleMessage(ctx, msg("/unlink"))
	if got := e.rec.wait(t, "tag"); got.body != "" {
		t.Fatalf("tag after /unlink = %q; want it removed", got.body)
	}
}

// Other people would see it, so only linking the group puts it there.
func TestNoTagInASharedGroupUntilLinked(t *testing.T) {
	e, msg := linkedGroup(t, 3)
	ctx := context.Background()
	e.m.HandleMessage(ctx, msg("/help"))
	e.rec.wait(t, "text")
	e.m.bg.Wait()
	e.rec.mu.Lock()
	for _, s := range e.rec.log {
		if s.kind == "tag" {
			t.Errorf("tagged a shared group: %+v", s)
		}
	}
	e.rec.mu.Unlock()
}

func TestLinkTagsTheGroup(t *testing.T) {
	e, msg := linkedGroup(t, 3)
	e.m.HandleMessage(context.Background(), msg("/link bot"))
	if got := e.rec.wait(t, "tag"); got.chat != "team@g.us" || got.body != "bot" {
		t.Fatalf("tag = %+v", got)
	}
}

func TestCloseLeavesTheGroup(t *testing.T) {
	e, msg := linkedGroup(t, 2)
	ctx := context.Background()

	e.m.HandleMessage(ctx, msg("sleep"))
	e.rec.wait(t, "read")
	e.m.HandleMessage(ctx, msg("/close yes"))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "/stop") {
		t.Fatalf("/close during a turn = %q", got.body)
	}
	e.m.HandleMessage(ctx, msg("/stop"))
	e.rec.wait(t, "text")
	e.idle(t)

	task := &store.Task{AgentID: e.agent.ID, AccountID: e.acct.ID, ChatJID: "team@g.us", Name: "ci", Prompt: "check", NextRun: time.Now().Add(time.Hour)}
	if err := e.st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	closing := func(text, want string) {
		t.Helper()
		e.m.HandleMessage(ctx, msg(text))
		for {
			got := e.rec.wait(t, "text")
			if strings.Contains(got.body, want) {
				return
			}
			if strings.Contains(got.body, "/close") || strings.Contains(got.body, "👋") {
				t.Fatalf("%s = %q; want %q", text, got.body, want)
			}
		}
	}
	closing("/close yes", "1 scheduled task")
	e.st.DeleteTask(ctx, task.ID)
	closing("/close", "Send /close yes")
	if _, err := e.st.Route(ctx, e.acct.ID, "team@g.us"); err != nil {
		t.Fatal("unlinked without being asked twice")
	}
	closing("/close yes", "👋")
	if got := e.rec.wait(t, "leave"); got.chat != "team@g.us" {
		t.Fatalf("left %q", got.chat)
	}
	e.m.bg.Wait()
	if _, err := e.st.Route(ctx, e.acct.ID, "team@g.us"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("route after /close: %v", err)
	}
}
