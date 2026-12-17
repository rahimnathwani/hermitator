package orchestrator

import (
	"context"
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

func TestAgentNumber(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	const me, stranger = "447700900123", "15550001111"

	// Strangers messaging the agent's number get nothing, commands included.
	e.m.HandleMessage(ctx, e.from(stranger, "hi, who is this?"))
	e.m.HandleMessage(ctx, e.from(stranger, "/status"))

	// The owner links their chat with the agent's number from their own phone.
	code, _, _ := e.m.LinkCode(ctx, e.agent.ID, false)
	e.m.HandleMessage(ctx, e.from(me, "/link "+code))
	got := e.rec.wait(t, "text")
	if !strings.Contains(got.body, "Linked this chat") || !strings.Contains(got.body, "+"+me) {
		t.Fatalf("link reply = %q", got.body)
	}
	if !e.st.IsOwnerNumber(ctx, e.user.ID, me) {
		t.Fatal("the number that used the code was not recorded as the owner's")
	}

	// Now commands from that number are hermitator's, not the agent's.
	e.m.HandleMessage(ctx, e.from(me, "/status"))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "*bot*") {
		t.Fatalf("status = %q", got.body)
	}
	// And ordinary messages reach the agent, with a read receipt.
	e.m.HandleMessage(ctx, e.from(me, "hello agent"))
	e.rec.wait(t, "read")
	if got := e.rec.wait(t, "text"); got.body != "*echo:* hello agent" {
		t.Fatalf("reply = %q", got.body)
	}
	e.quiet(t, stranger+"@s.whatsapp.net")
}

func TestFallbackOnlyServesTheOwner(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	e.st.AddOwnerNumber(ctx, e.user.ID, "447700900123")
	e.st.SetAccountFallback(ctx, e.acct.ID, e.agent.ID)

	e.m.HandleMessage(ctx, e.from("15550001111", "who is this?"))
	group := e.from("447700900123", "hello group")
	group.Chat, group.IsGroup = "123@g.us", true
	e.m.HandleMessage(ctx, group)
	e.m.HandleMessage(ctx, e.msg("friend@s.whatsapp.net", "see you at 6", true)) // sent by the account itself
	e.m.HandleMessage(ctx, e.from("447700900123", "are you there?"))

	got := e.rec.wait(t, "text")
	if got.chat != "447700900123@s.whatsapp.net" || !strings.Contains(got.body, "are you there?") {
		t.Fatalf("first reply went to %s: %q", got.chat, got.body)
	}
	e.quiet(t, "15550001111@s.whatsapp.net")
	e.quiet(t, "123@g.us")
	e.quiet(t, "friend@s.whatsapp.net")
}

// Only its creator can write to an agent connected with an API key, so
// its sender, whose number WhatsApp never reveals, is the owner: the
// fallback agent answers and commands work, with no /link.
func TestAgentAPIAccountServesItsCreator(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	acct := &store.Account{UserID: e.user.ID, PushName: "Muse", Status: store.AccountConnected,
		FallbackAgentID: e.agent.ID, Transport: store.TransportAgentAPI}
	if err := e.st.CreateAccount(ctx, acct); err != nil {
		t.Fatal(err)
	}
	const creator = "user:50972923564215"
	msg := func(id, text string) im.Message {
		return im.Message{AccountID: acct.ID, Chat: creator, Sender: creator, SenderName: "Alex", ID: id, Text: text, Time: time.Now()}
	}
	e.m.HandleMessage(ctx, msg("w1", "/status"))
	if got := e.rec.wait(t, "text"); got.chat != creator || !strings.Contains(got.body, "*bot*") {
		t.Fatalf("status went to %s: %q", got.chat, got.body)
	}
	e.m.HandleMessage(ctx, msg("w2", "hello agent"))
	if got := e.rec.wait(t, "text"); got.body != "*echo:* hello agent" {
		t.Fatalf("reply = %q", got.body)
	}
}

func TestLinkGuessingIsThrottled(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	const guesser = "15550001111"
	for i := 0; i < linkAttempts+3; i++ {
		e.m.HandleMessage(ctx, e.from(guesser, "/link ZZZZZ"))
	}
	time.Sleep(200 * time.Millisecond)
	e.rec.mu.Lock()
	replies := len(e.rec.log)
	e.rec.mu.Unlock()
	if replies != linkAttempts {
		t.Fatalf("got %d replies to wrong codes, want %d", replies, linkAttempts)
	}
	// Even a correct code is ignored once the sender is throttled.
	code, _, _ := e.m.LinkCode(ctx, e.agent.ID, false)
	e.m.HandleMessage(ctx, e.from(guesser, "/link "+code))
	if _, err := e.st.Route(ctx, e.acct.ID, guesser+"@s.whatsapp.net"); err == nil {
		t.Fatal("a throttled sender linked a chat")
	}
}

func TestPersonalNumber(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.st.SetAccountKind(ctx, e.acct.ID, store.KindPersonal)
	e.st.SetAccountFallback(ctx, e.acct.ID, e.agent.ID)
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")

	// Friends writing to the owner, and the owner writing to friends, are
	// none of hermitator's business.
	e.m.HandleMessage(ctx, e.from("15550001111", "dinner tonight?"))
	e.m.HandleMessage(ctx, e.msg("15550001111@s.whatsapp.net", "sure", true))
	// Message yourself, linked by the owner, works.
	e.link(t, "self@s.whatsapp.net")
	e.m.HandleMessage(ctx, e.msg("self@s.whatsapp.net", "hello", true))
	if got := e.rec.wait(t, "text"); got.chat != "self@s.whatsapp.net" {
		t.Fatalf("reply went to %s", got.chat)
	}
	e.quiet(t, "15550001111@s.whatsapp.net")
}

func TestHeldMessagesWaitForATrigger(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	const me, friend = "447700900123", "15550001111"
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	e.st.AddOwnerNumber(ctx, e.user.ID, me)

	code, _, _ := e.m.LinkCode(ctx, e.agent.ID, false)
	e.m.HandleMessage(ctx, e.inGroup(me, "/link "+code))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "mentioning @bot") {
		t.Fatalf("link reply does not explain the group default: %q", got.body)
	}
	route, _ := e.st.Route(ctx, e.acct.ID, "team@g.us")
	if route.OwnerTrigger != store.TriggerMentions || route.OthersTrigger != store.TriggerNone {
		t.Fatalf("group defaults = %s/%s", route.OwnerTrigger, route.OthersTrigger)
	}

	// Chatter between people is held. Nothing wakes, nothing is answered.
	e.m.HandleMessage(ctx, e.inGroup(friend, "lunch at noon?"))
	e.m.HandleMessage(ctx, e.inGroup(me, "sounds good"))
	e.m.HandleMessage(ctx, e.inGroup(friend, "@bot are you there?")) // others: none, so held too
	time.Sleep(300 * time.Millisecond)
	if n := e.st.HeldCount(ctx, e.acct.ID, "team@g.us"); n != 3 {
		t.Fatalf("held %d messages, want 3", n)
	}
	if st := e.m.Status(e.agent.ID); st.State == sandbox.Running || st.Busy {
		t.Fatalf("a held message woke the agent: %+v", st)
	}
	if turns, _ := e.st.Turns(ctx, e.agent.ID, 10); len(turns) != 0 {
		t.Fatalf("held messages started %d turns", len(turns))
	}

	// Mentioning the agent starts a turn that carries the held messages.
	e.m.HandleMessage(ctx, e.inGroup(me, "@bot what did they say?"))
	got := e.rec.wait(t, "text")
	for _, want := range []string{"Earlier messages", "lunch at noon?", "sounds good", "what did they say?"} {
		if !strings.Contains(got.body, want) {
			t.Fatalf("reply lacks %q:\n%s", want, got.body)
		}
	}
	if n := e.st.HeldCount(ctx, e.acct.ID, "team@g.us"); n != 0 {
		t.Fatalf("%d messages still held after delivery", n)
	}
	e.idle(t)

	// Replying to the agent counts as a mention.
	reply := e.inGroup(me, "and tomorrow?")
	reply.Mentioned = true
	e.m.HandleMessage(ctx, reply)
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "and tomorrow?") {
		t.Fatalf("reply-to-agent did not trigger: %q", got.body)
	}
	e.idle(t)

	// /listen opens the chat to everyone.
	e.m.HandleMessage(ctx, e.inGroup(me, "/listen others all"))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "every message from other people") {
		t.Fatalf("/listen reply = %q", got.body)
	}
	e.m.HandleMessage(ctx, e.inGroup(friend, "hello bot"))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "[+"+friend+"] hello bot") {
		t.Fatalf("friend's message was not labelled and answered: %q", got.body)
	}
}

func TestEachChatGetsItsOwnTurn(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	e.link(t, "one@s.whatsapp.net")
	e.link(t, "two@s.whatsapp.net")
	e.m.HandleMessage(ctx, e.msg("one@s.whatsapp.net", "first chat", true))
	e.m.HandleMessage(ctx, e.msg("two@s.whatsapp.net", "second chat", true))
	replies := map[string]string{}
	for len(replies) < 2 {
		got := e.rec.wait(t, "text")
		replies[got.chat] = got.body
	}
	if !strings.Contains(replies["one@s.whatsapp.net"], "first chat") || strings.Contains(replies["one@s.whatsapp.net"], "second") ||
		!strings.Contains(replies["two@s.whatsapp.net"], "second chat") {
		t.Fatalf("replies crossed chats: %+v", replies)
	}
}

// A message that has to wait for another chat's turn says it arrived.
func TestQueuedMessagesAreMarked(t *testing.T) {
	e := setup(t, serial)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	e.link(t, "one@s.whatsapp.net")
	e.link(t, "two@s.whatsapp.net")
	e.m.HandleMessage(ctx, e.msg("one@s.whatsapp.net", "go quiet for a bit", true))
	for deadline := time.Now().Add(10 * time.Second); !e.m.Status(e.agent.ID).Busy; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first turn never started")
		}
	}
	e.m.HandleMessage(ctx, e.msg("two@s.whatsapp.net", "me next", true))
	for {
		got := e.rec.wait(t, "react")
		if got.chat == "two@s.whatsapp.net" {
			if got.body != queuedReaction {
				t.Fatalf("first reaction in the waiting chat = %q", got.body)
			}
			break
		}
	}
	e.idle(t)
}

// Media from the message replied to comes along, and says so.
func TestQuotedMediaIsLabelled(t *testing.T) {
	e := setup(t)
	spec, _ := e.m.Spec(e.agent)
	msg := e.msg("self@s.whatsapp.net", "what is in this?", true)
	msg.Owner = true
	msg.Media = &im.Media{Kind: "document", MIME: "text/plain", FileName: "notes.txt", Quoted: true,
		Fetch: func(context.Context) ([]byte, error) { return []byte("hello"), nil }}
	prompt, _ := e.m.buildPrompt(context.Background(), spec, []im.Message{msg})
	if !strings.HasPrefix(prompt, "[From the message replied to:] [File saved at ") || !strings.Contains(prompt, "notes.txt") {
		t.Fatalf("prompt = %q", prompt)
	}
}

// A message that waited (behind an outage, or a long turn) reaches the
// agent with its age, so it can tell whether the request still stands.
func TestLateMessagesCarryTheirAge(t *testing.T) {
	e := setup(t)
	spec, _ := e.m.Spec(e.agent)
	late := e.msg("self@s.whatsapp.net", "deploy the fix", true)
	late.Owner, late.Time = true, time.Now().Add(-3*time.Hour)
	fresh := e.msg("self@s.whatsapp.net", "and tell me when it is live", true)
	fresh.Owner, fresh.Time = true, time.Now()
	prompt, _ := e.m.buildPrompt(context.Background(), spec, []im.Message{late, fresh})
	if want := "[Sent 3 h ago] deploy the fix\n\nand tell me when it is live"; prompt != want {
		t.Fatalf("prompt = %q, want %q", prompt, want)
	}
}

// A slash word that is no command of hermitator's gets an answer instead
// of a turn: the harness would take it as text and do nothing with it. A
// path is not a command.
func TestSlashWordsThatAreNotCommands(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	for _, c := range []struct{ text, want string }{
		{"/stauts", "no /stauts command"},
		{"/cost", "/usage"},
		{"/mcp add x", "Terminal tab"},
	} {
		e.m.HandleMessage(ctx, e.msg(chat, c.text, true))
		if got := e.rec.wait(t, "text"); !strings.Contains(got.body, c.want) {
			t.Fatalf("reply to %q = %q", c.text, got.body)
		}
	}
	if turns, _ := e.st.Turns(ctx, e.agent.ID, 5); len(turns) != 0 {
		t.Fatalf("turns ran: %+v", turns)
	}
	e.m.HandleMessage(ctx, e.msg(chat, "/workspace is full", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "echo:") {
		t.Fatalf("a path was taken for a command: %q", got.body)
	}
	e.idle(t)
}

// A reply quotes the message it answers when that would otherwise be
// unclear: in a group, or when the message waited behind another turn.
// A quick answer in a direct chat does not.
func TestRepliesQuoteWhenUnclear(t *testing.T) {
	e := setup(t, serial)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "quick one", true))
	if got := e.rec.wait(t, "text"); got.quote != "" {
		t.Fatalf("a quick direct reply quoted %q", got.quote)
	}
	e.idle(t)

	group := "g@g.us"
	e.link(t, group)
	asked := e.msg(group, "in a group", true)
	asked.IsGroup = true
	e.m.HandleMessage(ctx, asked)
	if got := e.rec.wait(t, "text"); got.quote != asked.ID {
		t.Fatalf("group reply quoted %q, want %q", got.quote, asked.ID)
	}
	e.idle(t)

	// A message from another chat waits for the running turn (one from
	// the same chat would join it).
	other := "other@s.whatsapp.net"
	e.link(t, other)
	e.m.HandleMessage(ctx, e.msg(chat, "go quiet", true))
	for e.m.Status(e.agent.ID).Doing == "" {
		time.Sleep(10 * time.Millisecond)
	}
	waited := e.msg(other, "while busy", true)
	e.m.HandleMessage(ctx, waited)
	e.rec.wait(t, "text") // the answer to "go quiet"
	if got := e.rec.wait(t, "text"); got.quote != waited.ID || !strings.Contains(got.body, "while busy") {
		t.Fatalf("queued reply = %+v, want a quote of %s", got, waited.ID)
	}
	e.idle(t)
}

// A ❌ from the owner on the message a turn is working on stops the
// turn; on a message still waiting its turn, it withdraws the message.
func TestStopReaction(t *testing.T) {
	e := setup(t, serial)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat, other := "self@s.whatsapp.net", "other@s.whatsapp.net"
	e.link(t, chat)
	e.link(t, other)
	busy := e.msg(chat, "go quiet", true)
	e.m.HandleMessage(ctx, busy)
	for e.m.Status(e.agent.ID).Doing == "" {
		time.Sleep(10 * time.Millisecond)
	}
	reactIn := func(chat string) string {
		for {
			if got := e.rec.wait(t, "react"); got.chat == chat {
				return got.body
			}
		}
	}
	waiting := e.msg(other, "later", true)
	e.m.HandleMessage(ctx, waiting)
	if got := reactIn(other); got != queuedReaction {
		t.Fatalf("reaction on the waiting message = %q", got)
	}
	cancel := e.msg(other, "", true)
	cancel.ReactsTo, cancel.Reaction = waiting.ID, "❌"
	e.m.HandleMessage(ctx, cancel)
	if got := reactIn(other); got != "⏹" {
		t.Fatalf("after withdrawing = %q", got)
	}
	stop := e.msg(chat, "", true)
	stop.ReactsTo, stop.Reaction = busy.ID, "🛑\ufe0f"
	e.m.HandleMessage(ctx, stop)
	if got := reactIn(chat); got != "⏹" {
		t.Fatalf("after stopping = %q", got)
	}
	e.idle(t)
	if turns, _ := e.st.Turns(ctx, e.agent.ID, 1); turns[0].Status != store.TurnAborted {
		t.Fatalf("turn = %+v", turns[0])
	}
	e.rec.mu.Lock()
	defer e.rec.mu.Unlock()
	for _, s := range e.rec.log {
		if s.kind == "text" && strings.Contains(s.body, "later") {
			t.Fatalf("the withdrawn message was answered: %q", s.body)
		}
	}
	// A thumbs-up means nothing.
	e.m.HandleMessage(ctx, im.Message{AccountID: e.acct.ID, Chat: chat, Sender: "1@s.whatsapp.net", ID: "r", FromMe: true, ReactsTo: busy.ID, Reaction: "👍", Time: time.Now()})
	if e.m.Status(e.agent.ID).Busy {
		t.Fatal("a thumbs-up started something")
	}
}

// Editing a message that is still waiting for a turn, or held as
// context, changes what the agent will read.
func TestEditedMessages(t *testing.T) {
	e := setup(t, serial)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	chat, other := "self@s.whatsapp.net", "other@s.whatsapp.net"
	e.link(t, chat)
	e.link(t, other)
	e.m.HandleMessage(ctx, e.msg(chat, "go quiet", true))
	for e.m.Status(e.agent.ID).Doing == "" {
		time.Sleep(10 * time.Millisecond)
	}
	waiting := e.msg(other, "deploy to prod", true)
	e.m.HandleMessage(ctx, waiting)
	e.rec.wait(t, "react")
	fix := e.msg(other, "deploy to staging", true)
	fix.Edits = waiting.ID
	e.m.HandleMessage(ctx, fix)
	e.rec.wait(t, "text") // the answer to "go quiet"
	if got := e.rec.wait(t, "text"); got.chat != other || !strings.Contains(got.body, "deploy to staging") || strings.Contains(got.body, "prod") {
		t.Fatalf("answer to the edited message = %+v", got)
	}
	e.idle(t)

	// Held: someone else's message, kept as context, edited.
	theirs := e.msg(chat, "lunch at 1?", false)
	theirs.SenderName = "Sam"
	e.m.HandleMessage(ctx, theirs)
	theirFix := e.msg(chat, "lunch at 2?", false)
	theirFix.Edits = theirs.ID
	e.m.HandleMessage(ctx, theirFix)
	held, _ := e.st.Held(ctx, e.acct.ID, chat)
	if len(held) != 1 || held[0].Text != "lunch at 2?" {
		t.Fatalf("held = %+v", held)
	}
}

func TestMentionsName(t *testing.T) {
	for text, want := range map[string]bool{
		"@bot hi":         true,
		"hey @Bot, look":  true,
		"@bottle of wine": false,
		"email bot@x.com": false,
		"no mention":      false,
		"@bot":            true,
	} {
		if got := mentionsName(text, "bot"); got != want {
			t.Errorf("mentionsName(%q) = %v", text, got)
		}
	}
}

// A message stays pending, for the gateway to hand over after a restart,
// until a turn takes it; commands and messages for nobody are done at once.
func TestMessagesStayPendingUntilATurnTakesThem(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	pending := func() int {
		in, _ := e.st.PendingInbound(ctx, e.acct.ID)
		return len(in)
	}
	msg := e.msg(chat, "hello", true)
	e.st.Receive(ctx, e.acct.ID, msg.ID, []byte("raw"))
	if !e.m.HandleMessage(ctx, msg) {
		t.Fatal("a message for the agent was not queued")
	}
	e.rec.wait(t, "text") // no token, but it was answered
	e.idle(t)
	if n := pending(); n != 0 {
		t.Fatalf("%d messages pending after their turn", n)
	}
	for _, text := range []string{"/status", "/once hi"} {
		if queued := e.m.HandleMessage(ctx, e.msg(chat, text, true)); queued != (text == "/once hi") {
			t.Errorf("%s queued = %v", text, queued)
		}
	}
	if e.m.HandleMessage(ctx, e.msg("stranger@s.whatsapp.net", "hi", false)) {
		t.Error("a message for nobody was queued")
	}
	e.idle(t)
}

func TestChatHistoryAndVocabulary(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	stt := fakeSTT{prompt: make(chan string, 4)}
	e.m.SetTranscriber(stt)
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	ag, _ := e.st.Agent(ctx, e.agent.ID)
	ag.Vocabulary = "Kaltura, whatsmeow"
	e.st.UpdateAgentSettings(ctx, ag)

	say := func(msg im.Message) { e.m.HandleMessage(ctx, msg) }
	say(e.msg(chat, "/history on", true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "/shared/chats/") {
		t.Fatalf("/history on = %q", got.body)
	}
	say(e.msg(chat, "the logo should be blue", true))
	e.rec.wait(t, "text")
	e.idle(t)

	voice := e.msg(chat, "", true)
	voice.Media = &im.Media{Kind: "audio", MIME: "audio/ogg", Voice: true, Fetch: func(context.Context) ([]byte, error) { return []byte("ogg"), nil }}
	say(voice)
	if got := <-stt.prompt; got != "Kaltura, whatsmeow" {
		t.Fatalf("whisper prompt = %q", got)
	}
	e.rec.wait(t, "text")
	e.idle(t)

	spec, _ := e.m.Spec(e.agent)
	files, _ := filepath.Glob(filepath.Join(spec.SharedDir(), "chats", "*.md"))
	if len(files) != 1 {
		t.Fatalf("history files = %v", files)
	}
	b, _ := os.ReadFile(files[0])
	for _, want := range []string{"the owner: the logo should be blue", "you (the agent): **echo:** the logo should be blue", "the owner: [audio]"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("history lacks %q:\n%s", want, b)
		}
	}
	if a := e.lastArgs(t); !strings.Contains(a, "/chats/") || !strings.Contains(a, "Full transcripts of your conversations") {
		t.Fatalf("the agent is not told about its history:\n%s", a)
	}
	say(e.msg(chat, "/history off", true))
	e.rec.wait(t, "text")
	say(e.msg(chat, "not kept", true))
	e.rec.wait(t, "text")
	e.idle(t)
	if b, _ := os.ReadFile(files[0]); strings.Contains(string(b), "not kept") {
		t.Fatal("history kept a message after /history off")
	}
}

// Each chat an agent is in has its own conversation: a turn resumes its
// chat's, /new and /sessions see only theirs, and the web console can
// continue any of them without replying in the chat.
func TestChatsHaveSeparateConversations(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	a, b := "self@s.whatsapp.net", "other@s.whatsapp.net"
	e.link(t, a)
	e.link(t, b)
	say := func(chat, text string) string {
		t.Helper()
		e.m.HandleMessage(ctx, e.msg(chat, text, true))
		got := e.rec.wait(t, "text")
		if got.chat != chat {
			t.Fatalf("%q was answered in %s", text, got.chat)
		}
		e.idle(t)
		return got.body
	}
	say(a, "first in a")
	say(b, "first in b")
	sa, sb := e.thread(a).SessionID, e.thread(b).SessionID
	if sa == "" || sb == "" || sa == sb {
		t.Fatalf("sessions: a %q, b %q", sa, sb)
	}
	say(a, "again in a")
	if args := e.lastArgs(t); !strings.Contains(args, "--resume\n"+sa) {
		t.Fatalf("a's second turn did not resume a's conversation:\n%s", args)
	}
	spec, _ := e.m.Spec(e.agent)
	env, _ := os.ReadFile(filepath.Join(spec.Dir, "home", "last-env"))
	turns, _ := e.st.Turns(ctx, e.agent.ID, 1)
	if !strings.Contains(string(env), turn.EnvTurn+"="+turns[0].ID+"\n") || !strings.Contains(string(env), turn.EnvSessions+"="+sa+"\n") {
		t.Fatalf("the turn's environment:\n%s", env)
	}

	say(b, "/new")
	if e.thread(b).SessionID != "" || e.thread(a).SessionID != sa {
		t.Fatalf("/new in b: a %q, b %q", e.thread(a).SessionID, e.thread(b).SessionID)
	}
	if got := say(a, "/sessions"); strings.Contains(got, "first in b") || !strings.Contains(got, "first in a") {
		t.Fatalf("/sessions in a = %q", got)
	}

	// The console continues b's conversation; the reply stays in the console.
	say(b, "second in b")
	sb = e.thread(b).SessionID
	e.rec.mu.Lock()
	sent := len(e.rec.log)
	e.rec.mu.Unlock()
	e.m.Prompt(store.ThreadKey{AgentID: e.agent.ID, AccountID: e.acct.ID, ChatJID: b}, "from the console")
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if turns, _ := e.st.Turns(ctx, e.agent.ID, 1); turns[0].Prompt == "from the console" && turns[0].Status != store.TurnRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the console's turn never finished")
		}
	}
	e.idle(t)
	if args := e.lastArgs(t); !strings.Contains(args, "--resume\n"+sb) {
		t.Fatalf("the console did not continue b's conversation:\n%s", args)
	}
	e.rec.mu.Lock()
	defer e.rec.mu.Unlock()
	for _, s := range e.rec.log[sent:] {
		if s.kind == "text" {
			t.Fatalf("the console's turn sent %q to %s", s.body, s.chat)
		}
	}
}
