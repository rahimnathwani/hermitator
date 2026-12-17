package gateway

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rahimnathwani/hermitator/internal/im"
	hstore "github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/waagent"
	"github.com/rahimnathwani/hermitator/internal/waagent/waagenttest"
)

// memKeys stands in for the vault.
type memKeys struct {
	mu sync.Mutex
	m  map[string]string
}

func (k *memKeys) Secret(_ context.Context, userID, name string) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.m[userID+"/"+name]
}

func (k *memKeys) PutSecret(_ context.Context, userID, name, value string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if value == "" {
		delete(k.m, userID+"/"+name)
	} else {
		k.m[userID+"/"+name] = value
	}
	return nil
}

type agentFixture struct {
	t      *testing.T
	dir    string
	st     *hstore.Store
	keys   *memKeys
	srv    *waagenttest.Server
	user   string
	g      *Gateway
	cancel context.CancelFunc
	got    chan im.Message
}

func newAgentFixture(t *testing.T) *agentFixture {
	t.Helper()
	f := &agentFixture{t: t, dir: t.TempDir(), keys: &memKeys{m: map[string]string{}}, srv: waagenttest.New("key-1")}
	t.Cleanup(f.srv.Close)
	st, err := hstore.Open(context.Background(), filepath.Join(f.dir, "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st = st
	u := &hstore.User{Email: "owner@example.com", Role: "user"}
	if err := st.CreateUser(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	f.user = u.ID
	f.start()
	return f
}

// start starts a gateway, as hermitator does at boot.
func (f *agentFixture) start() {
	f.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	g, err := Open(ctx, filepath.Join(f.dir, "wa.db"), f.st, log)
	if err != nil {
		f.t.Fatal(err)
	}
	g.SetKeys(f.keys)
	g.SetAgentAPI(f.srv.BaseURL())
	f.got = make(chan im.Message, 16)
	got := f.got
	g.SetHandler(func(_ context.Context, msg im.Message) bool { got <- msg; return false })
	if err := g.Start(ctx); err != nil {
		f.t.Fatal(err)
	}
	f.g, f.cancel = g, cancel
	f.t.Cleanup(f.stop)
}

// stop stops the gateway and waits for its pollers.
func (f *agentFixture) stop() {
	if f.g == nil {
		return
	}
	f.g.mu.Lock()
	var ids []string
	for id := range f.g.agents {
		ids = append(ids, id)
	}
	f.g.mu.Unlock()
	for _, id := range ids {
		f.g.stopAgent(id)
	}
	f.cancel()
	f.g = nil
}

func (f *agentFixture) connect() *hstore.Account {
	f.t.Helper()
	acct, err := f.g.ConnectAgent(context.Background(), f.user, f.srv.Token(), "Muse", "")
	if err != nil {
		f.t.Fatal(err)
	}
	return acct
}

func (f *agentFixture) next() im.Message {
	f.t.Helper()
	select {
	case m := <-f.got:
		return m
	case <-time.After(5 * time.Second):
		f.t.Fatal("no message arrived")
	}
	return im.Message{}
}

func (f *agentFixture) none() {
	f.t.Helper()
	select {
	case m := <-f.got:
		f.t.Fatalf("unexpected message %+v", m)
	case <-time.After(300 * time.Millisecond):
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestConnectAgentChecksTheKey(t *testing.T) {
	f := newAgentFixture(t)
	ctx := context.Background()
	if _, err := f.g.ConnectAgent(ctx, f.user, "wrong", "Muse", ""); err == nil || !strings.Contains(err.Error(), "did not accept") {
		t.Fatalf("wrong key: %v", err)
	}
	if accts, _ := f.st.Accounts(ctx, f.user); len(accts) != 0 {
		t.Fatalf("a rejected key left an account: %+v", accts)
	}
	acct := f.connect()
	if !acct.AgentAPI() || f.keys.Secret(ctx, f.user, acct.KeySecret()) != "key-1" {
		t.Fatalf("account %+v, key %q", acct, f.keys.Secret(ctx, f.user, acct.KeySecret()))
	}
	if _, err := f.g.ConnectAgent(ctx, f.user, "key-1", "Again", ""); err == nil || !strings.Contains(err.Error(), "already connected") {
		t.Fatalf("same key twice: %v", err)
	}
	eventually(t, "connected", func() bool { return f.g.Connected(acct.ID) })
}

func TestAgentMessagesArriveAndSurviveRestart(t *testing.T) {
	f := newAgentFixture(t)
	ctx := context.Background()
	acct := f.connect()
	f.srv.DeliverText("hello")
	m := f.next()
	if m.AccountID != acct.ID || m.Chat != waagenttest.Creator || m.Text != "hello" || m.SenderName != "Alex" || m.IsGroup {
		t.Fatalf("message = %+v", m)
	}
	eventually(t, "offset saved", func() bool {
		a, _ := f.st.Account(ctx, acct.ID)
		return a.AgentOffset == 1
	})

	// hermitator stops; a message arrives meanwhile; it starts again and
	// gets only that one.
	f.stop()
	f.srv.DeliverText("while you were away")
	f.start()
	if m := f.next(); m.Text != "while you were away" {
		t.Fatalf("after restart got %+v", m)
	}
	f.none()
}

func TestUnansweredAgentMessageIsHandedOverAfterRestart(t *testing.T) {
	f := newAgentFixture(t)
	ctx := context.Background()
	acct := f.connect()
	// Written down and past the offset, but never answered: a restart
	// took it between the two.
	f.stop()
	in := waagent.Message{From: waagenttest.Creator, ID: "wamid.LOST", Timestamp: strconv.FormatInt(time.Now().Unix(), 10),
		Type: "text", Text: &waagent.Text{Body: "do the thing"}}
	raw := []byte(`{"from":"` + in.From + `","id":"wamid.LOST","timestamp":"` + in.Timestamp + `","type":"text","text":{"body":"do the thing"}}`)
	if _, err := f.st.Receive(ctx, acct.ID, in.ID, raw); err != nil {
		t.Fatal(err)
	}
	f.start()
	if m := f.next(); m.ID != "wamid.LOST" || m.Text != "do the thing" {
		t.Fatalf("got %+v", m)
	}
}

func TestBacklogFromBeforeConnectingIsSkipped(t *testing.T) {
	f := newAgentFixture(t)
	old := strconv.FormatInt(time.Now().Add(-2*time.Hour).Unix(), 10)
	f.srv.Deliver(waagent.Message{Type: "text", Text: &waagent.Text{Body: "an old conversation"}, Timestamp: old})
	f.srv.DeliverText("typed while setting up")
	f.connect()
	if m := f.next(); m.Text != "typed while setting up" {
		t.Fatalf("got %+v", m)
	}
	f.none()
}

func TestAgentReplies(t *testing.T) {
	f := newAgentFixture(t)
	ctx := context.Background()
	acct := f.connect()
	in := f.srv.DeliverText("question")
	f.next()

	if _, err := f.g.SendReply(ctx, acct.ID, waagenttest.Creator, "answer", im.Quote{MessageID: in}); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("word ", 1000) // 5000 characters
	if _, err := f.g.SendText(ctx, acct.ID, waagenttest.Creator, long); err != nil {
		t.Fatal(err)
	}
	sent := f.srv.Sent()
	if len(sent) != 3 || sent[0].QuoteID != in || sent[0].Text != "answer" {
		t.Fatalf("sent %+v", sent)
	}
	if n := len([]rune(sent[1].Text)); n > waagent.MaxText || sent[1].QuoteID != "" {
		t.Fatalf("first piece is %d characters", n)
	}
	if sent[1].Text+" "+sent[2].Text != strings.TrimSpace(long) {
		t.Fatal("the pieces do not add up to the text")
	}

	if _, err := f.g.SendNote(ctx, acct.ID, waagenttest.Creator, "🔧 Working"); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("note: %v", err)
	}
	if err := f.g.Edit(ctx, acct.ID, waagenttest.Creator, sent[0].ID, "x"); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("edit: %v", err)
	}
	if err := f.g.React(ctx, acct.ID, waagenttest.Creator, waagenttest.Creator, in, "✅"); err != nil {
		t.Fatalf("react: %v", err)
	}
	if len(f.srv.Sent()) != 3 {
		t.Fatal("a note, edit or reaction was sent")
	}
}

func TestAgentQuotesAndReactions(t *testing.T) {
	f := newAgentFixture(t)
	ctx := context.Background()
	acct := f.connect()
	f.srv.DeliverText("hi")
	f.next()
	id, _ := f.g.SendText(ctx, acct.ID, waagenttest.Creator, "Shall I deploy?")
	f.srv.Deliver(waagent.Message{Type: "text", Text: &waagent.Text{Body: "yes"}, Context: &waagent.Context{ID: id, From: "agent:" + waagenttest.AgentID}})
	m := f.next()
	if m.QuotedID != id || m.QuotedText != "Shall I deploy?" || m.Text != im.QuoteText("Shall I deploy?", "yes") || !m.Mentioned {
		t.Fatalf("reply = %+v", m)
	}
	f.srv.Deliver(waagent.Message{Type: "reaction", Reaction: &waagent.Reaction{MessageID: id, Emoji: "👍"}})
	if m := f.next(); m.ReactsTo != id || m.Reaction != "👍" {
		t.Fatalf("reaction = %+v", m)
	}
}

func TestAgentPollIsNumberedText(t *testing.T) {
	f := newAgentFixture(t)
	ctx := context.Background()
	acct := f.connect()
	f.srv.DeliverText("hi")
	f.next()
	if err := f.g.SendPoll(ctx, acct.ID, waagenttest.Creator, "Deploy?", []string{"Yes", "No"}); err != nil {
		t.Fatal(err)
	}
	if s := f.srv.Sent()[0].Text; !strings.Contains(s, "Deploy?") || !strings.Contains(s, "1. Yes") || !strings.Contains(s, "2. No") {
		t.Fatalf("poll text %q", s)
	}
	f.srv.DeliverText("2")
	if m := f.next(); m.Text != `[Answer to your poll "Deploy?": No]` || !m.Mentioned {
		t.Fatalf("answer = %+v", m)
	}
	// Answered: a later "2" is just a 2.
	f.srv.DeliverText("2")
	if m := f.next(); m.Text != "2" {
		t.Fatalf("after the answer got %+v", m)
	}
}

func TestAgentFiles(t *testing.T) {
	f := newAgentFixture(t)
	ctx := context.Background()
	acct := f.connect()
	f.srv.DeliverText("hi")
	f.next()
	png := []byte("\x89PNG\r\n\x1a\nfake")
	if err := f.g.SendFile(ctx, acct.ID, waagenttest.Creator, "chart.png", png, "the chart"); err != nil {
		t.Fatal(err)
	}
	if err := f.g.SendFile(ctx, acct.ID, waagenttest.Creator, "build.tar.gz", []byte("tarball"), strings.Repeat("c", waagent.MaxCaption+10)); err != nil {
		t.Fatal(err)
	}
	sent := f.srv.Sent()
	if len(sent) != 3 || sent[0].Type != "image" || sent[0].Caption != "the chart" {
		t.Fatalf("sent %+v", sent)
	}
	if _, mimeType := f.srv.MediaBytes(sent[1].MediaID); sent[1].Type != "document" || mimeType != "application/octet-stream" || sent[1].Name != "build.tar.gz" {
		t.Fatalf("tarball went as %s (%s)", sent[1].Type, mimeType)
	}
	if len([]rune(sent[1].Caption)) > waagent.MaxCaption || sent[2].Type != "text" {
		t.Fatalf("the rest of a long caption should follow as text: %+v", sent[1:])
	}

	photo := f.srv.AddMedia([]byte("jpeg"), "image/jpeg", "")
	photo.Caption = "what is this?"
	f.srv.Deliver(waagent.Message{Type: "image", Image: photo})
	m := f.next()
	if m.Text != "what is this?" || m.Media == nil || m.Media.Kind != "image" {
		t.Fatalf("photo = %+v", m)
	}
	if data, err := m.Media.Fetch(ctx); err != nil || string(data) != "jpeg" {
		t.Fatalf("fetch = %q, %v", data, err)
	}
}

func TestAgentTypingAndReadReceipts(t *testing.T) {
	f := newAgentFixture(t)
	ctx := context.Background()
	acct := f.connect()
	in := f.srv.DeliverText("hi")
	f.next()
	f.g.MarkRead(ctx, acct.ID, waagenttest.Creator, waagenttest.Creator, in)
	for range 3 { // the orchestrator renews it every 8 s; the API's lasts 25
		f.g.Typing(ctx, acct.ID, waagenttest.Creator, true)
	}
	f.g.Typing(ctx, acct.ID, waagenttest.Creator, false)
	reads := f.srv.Reads()
	if len(reads) != 2 || reads[0].Typing || !reads[1].Typing || reads[1].MessageID != in {
		t.Fatalf("reads %+v", reads)
	}
}

func TestRejectedAgentKeyAndReplacement(t *testing.T) {
	f := newAgentFixture(t)
	ctx := context.Background()
	acct := f.connect()
	eventually(t, "connected", func() bool { return f.g.Connected(acct.ID) })
	f.srv.Rotate("key-2")
	eventually(t, "logged out", func() bool {
		a, _ := f.st.Account(ctx, acct.ID)
		return a.Status == hstore.AccountLoggedOut
	})
	if err := f.g.ReplaceAgentKey(ctx, acct.ID, "key-3"); err == nil {
		t.Fatal("a wrong replacement key was accepted")
	}
	if err := f.g.ReplaceAgentKey(ctx, acct.ID, "key-2"); err != nil {
		t.Fatal(err)
	}
	f.srv.DeliverText("back again")
	if m := f.next(); m.Text != "back again" {
		t.Fatalf("got %+v", m)
	}
	// Disconnecting forgets the key and the account.
	if err := f.g.Remove(ctx, acct.ID); err != nil {
		t.Fatal(err)
	}
	if f.keys.Secret(ctx, f.user, acct.KeySecret()) != "" {
		t.Fatal("key kept after removal")
	}
	if _, err := f.st.Account(ctx, acct.ID); !errors.Is(err, hstore.ErrNotFound) {
		t.Fatalf("account after removal: %v", err)
	}
}

func TestSplitText(t *testing.T) {
	if got := splitText("short", 10); len(got) != 1 || got[0] != "short" {
		t.Fatal(got)
	}
	got := splitText("aaaa bbbb\n\ncccc dddd", 12)
	if len(got) != 2 || got[0] != "aaaa bbbb" || got[1] != "cccc dddd" {
		t.Fatalf("%q", got)
	}
	// No break to be found: cut at the limit.
	if got := splitText(strings.Repeat("x", 25), 10); len(got) != 3 || got[0] != strings.Repeat("x", 10) {
		t.Fatalf("%q", got)
	}
	if got := splitText("é"+strings.Repeat("é", 9), 5); len(got) != 2 {
		t.Fatalf("splits by characters, not bytes: %q", got)
	}
}
