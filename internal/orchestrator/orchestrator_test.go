package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rahimnathwani/hermitator/internal/guestfiles"
	"github.com/rahimnathwani/hermitator/internal/im"
	"github.com/rahimnathwani/hermitator/internal/login"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/secrets"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/vault"
)

var guestBinary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "hermitator-guest-")
	if err != nil {
		panic(err)
	}
	guestBinary = filepath.Join(dir, "hermitator-guest")
	build := exec.Command("go", "build", "-o", guestBinary, "../../cmd/hermitator-guest")
	build.Stdout, build.Stderr = os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		panic("building the guest: " + err.Error())
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// fakeClaude stands in for Claude Code. It echoes the prompt, and when
// asked to, sends a file with whatsapp-send the way an agent would.
// It runs under bash, not sh: the steering case needs read -t, which
// dash (Linux's sh) lacks.
const fakeClaude = `#!/usr/bin/env bash
read -r line
printf '%s\n' "$@" > "$HOME/last-args"
env | grep '^HERMITATOR_' > "$HOME/last-env"
printf '%s\n' "$line" >> "$HOME/prompts"
if [ "${2%% *}" = "/compact" ]; then
  echo "$4: $2" >> "$HOME/compactions"
  printf '%s\n' '{"type":"system","subtype":"status","status":"compacting"}' \
    '{"type":"system","subtype":"status","status":null,"compact_result":"success"}' \
    '{"type":"system","subtype":"compact_boundary","compact_metadata":{"trigger":"manual","pre_tokens":70000,"post_tokens":3000}}' \
    '{"type":"result","subtype":"success","is_error":false,"result":"","total_cost_usd":0.5}'
  exit 0
fi
sid=""
fork=""
while [ $# -gt 0 ]; do
  case "$1" in --session-id|--resume) sid="$2"; echo "$1" >> "$HOME/modes" ;; esac
  [ "$1" = "--fork-session" ] && fork=1
  # Like Claude Code, keep a transcript, so the next turn resumes it.
  [ "$1" = "--session-id" ] && mkdir -p "$HOME/.claude/projects/w" && touch "$HOME/.claude/projects/w/$2.jsonl"
  shift
done
[ -n "$CLAUDE_CODE_OAUTH_TOKEN" ] || { echo "no token" >&2; exit 1; }
if [ -n "$fork" ]; then
  # Like Claude Code, a fork is a new session with a transcript of its own.
  sid="fork-$sid"
  mkdir -p "$HOME/.claude/projects/w" && touch "$HOME/.claude/projects/w/$sid.jsonl"
fi
case "$line" in
  *"memory review"*)
    if grep -q stale "$HOME/.claude/CLAUDE.md" 2>/dev/null; then
      reply="Is this still right: stale fact?"
    else
      printf '## Remembered\n- 2026-10-19: staging listens on 8443\n' >> "$HOME/.claude/CLAUDE.md"
      reply="NO_REPLY"
    fi
    printf '%s\n' '{"type":"system","subtype":"init","session_id":"'"$sid"'","model":"fake"}' \
      '{"type":"result","subtype":"success","is_error":false,"result":"'"$reply"'","session_id":"'"$sid"'","total_cost_usd":0.25}'
    exit 0 ;;
  *"spend a lot"*)
    printf '%s\n' '{"type":"result","subtype":"error_max_budget_usd","is_error":true,"session_id":"'"$sid"'","total_cost_usd":0.5}'
    exit 0 ;;
  *"nothing new"*)
    printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"NO_REPLY","session_id":"'"$sid"'","total_cost_usd":0.001}'
    exit 0 ;;
esac
text=$(printf '%s' "$line" | sed -n 's/.*"type":"text","text":"\([^"]*\)".*/\1/p' | tr -d '\\')
echo '{"type":"system","subtype":"init","session_id":"'"$sid"'","model":"fake"}'
case "$text" in
  *"send a file"*)
    echo "report body" > /tmp/hermitator-test-report.txt
    whatsapp-send /tmp/hermitator-test-report.txt "the report" >/dev/null
    echo '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"whatsapp-send report.txt"}}]}}'
    ;;
  *"sleep"*) sleep 30 ;;
  *"fill up"*)
    printf '%s\n' '{"type":"assistant","message":{"usage":{"input_tokens":5,"cache_read_input_tokens":60000,"cache_creation_input_tokens":9995},"content":[{"type":"text","text":"full"}]}}' ;;
  *"go quiet"*)
    printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"npm test"}}]}}'
    sleep 4 ;;
  *"say it"*)
    whatsapp-send --voice "all green, go home" >/dev/null ;;
  *"ask me"*)
    hermitator-guest ask "Deploy to production?" Yes No "Staging first" >> "$HOME/ask.out" 2>&1 ;;
  *"leak it"*)
    text="key=$STRIPE_KEY gh=$GH_TOKEN author=$GIT_AUTHOR_NAME helper=$GIT_CONFIG_KEY_0" ;;
  *"steer me"*)
    # Like Claude Code with stdin left open: take in what arrives while
    # working, then answer once.
    n=0
    while read -t 2 -r more; do n=$((n + 1)); done
    printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"steered '"$n"'","session_id":"'"$sid"'","total_cost_usd":0.01}'
    exit 0 ;;
  *"plan it"*)
    printf '%s\n' '{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"five_hour":{"utilization":0.95,"resetsAt":'"$(( $(date +%s) + 3600 ))"'},"seven_day":{"utilization":0.40,"resetsAt":'"$(( $(date +%s) + 86400 ))"'}}}}'
    printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"TodoWrite","input":{"todos":[{"content":"Fix the navbar","status":"completed"},{"content":"Run the tests","status":"in_progress"}]}}]}}'
    ;;
  *"schedule it"*)
    hermitator-guest schedule --in 1h --name "CI check" check that CI is green >> "$HOME/schedule.out" 2>&1
    ;;
  *"in the background"*)
    (sleep 1; whatsapp-send --text "background job done") >/dev/null 2>&1 &
    ;;
  *"run the suite"*)
    nohup hermitator-guest notify --name "suite" -- sh -c 'echo compiling; echo "FAILED: 2 tests"; exit 3' >/dev/null 2>&1 &
    ;;
  *"say nothing"*)
    printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"","session_id":"'"$sid"'","total_cost_usd":0.001}'
    exit 0 ;;
  *"flaky"*)
    # Fails the first time only, like a transient upstream error.
    if [ ! -f "$HOME/flaked" ]; then
      touch "$HOME/flaked"
      printf '%s\n' '{"type":"result","subtype":"error","is_error":true,"result":"upstream overloaded","session_id":"'"$sid"'"}'
      exit 0
    fi ;;
esac
# Like Claude Code, report the session's running total: a cent per turn.
total=$(wc -l < "$HOME/modes" | tr -d ' ')
# printf, not echo: some shells' echo expands the \n escapes in the JSON.
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"**echo:** '"$text"'","session_id":"'"$sid"'","total_cost_usd":0.0'"$total"'}'
`

type sent struct {
	kind, chat, body string
	// quote is the ID of the message a text replied to, if any.
	quote string
	// name is a file's.
	name string
	// id is the ID a text went out as.
	id string
}

type recorder struct {
	mu  sync.Mutex
	log []sent
	ch  chan sent
	// failTexts makes that many SendText calls fail, as when WhatsApp is
	// not connected.
	failTexts atomic.Int32
	notes     atomic.Int32
	texts     atomic.Int32
	// failTags is failTexts for member tags. groupErr and invite are how
	// CreateGroup answers.
	failTags atomic.Int32
	groupErr error
	invite   string
}

func (r *recorder) add(s sent) {
	r.mu.Lock()
	r.log = append(r.log, s)
	r.mu.Unlock()
	r.ch <- s
}
func (r *recorder) SendText(_ context.Context, _, chat, text string) (string, error) {
	if r.failTexts.Add(-1) >= 0 {
		return "", errors.New("not connected")
	}
	r.failTexts.Store(0)
	id := fmt.Sprintf("text-%d", r.texts.Add(1))
	r.add(sent{kind: "text", chat: chat, body: text, id: id})
	return id, nil
}
func (r *recorder) SendReply(_ context.Context, _, chat, text string, q im.Quote) (string, error) {
	id := fmt.Sprintf("text-%d", r.texts.Add(1))
	r.add(sent{kind: "text", chat: chat, body: text, quote: q.MessageID, id: id})
	return id, nil
}
func (r *recorder) SendNote(_ context.Context, _, chat, text string) (string, error) {
	id := fmt.Sprintf("note-%d", r.notes.Add(1))
	r.add(sent{kind: "note", chat: chat, body: id + "|" + text})
	return id, nil
}
func (r *recorder) Edit(_ context.Context, _, chat, id, text string) error {
	r.add(sent{kind: "edit", chat: chat, body: id + "|" + text})
	return nil
}
func (r *recorder) SendFile(_ context.Context, _, chat, name string, data []byte, caption string) error {
	r.add(sent{kind: "file", chat: chat, body: caption + "|" + string(data), name: name})
	return nil
}
func (r *recorder) SendPoll(_ context.Context, _, chat, question string, options []string) error {
	r.add(sent{kind: "poll", chat: chat, body: question + "|" + strings.Join(options, "|")})
	return nil
}
func (r *recorder) React(_ context.Context, _, chat, _, _, emoji string) error {
	r.add(sent{kind: "react", chat: chat, body: emoji})
	return nil
}
func (r *recorder) Typing(context.Context, string, string, bool) error { return nil }
func (r *recorder) MarkRead(_ context.Context, _, chat, _, id string) error {
	r.add(sent{kind: "read", chat: chat, body: id})
	return nil
}

func (r *recorder) CreateGroup(_ context.Context, _, name string, phones []string) (im.NewGroup, error) {
	if r.groupErr != nil {
		return im.NewGroup{}, r.groupErr
	}
	r.add(sent{kind: "group", chat: "new@g.us", body: name + "|" + strings.Join(phones, "|")})
	return im.NewGroup{Chat: "new@g.us", Name: name, Invite: r.invite}, nil
}
func (r *recorder) LeaveGroup(_ context.Context, _, chat string) error {
	r.add(sent{kind: "leave", chat: chat})
	return nil
}
func (r *recorder) TagSelf(_ context.Context, _, chat, tag string) error {
	if r.failTags.Add(-1) >= 0 {
		return errors.New("not connected")
	}
	r.failTags.Store(0)
	r.add(sent{kind: "tag", chat: chat, body: tag})
	return nil
}

// wait returns the next event of the given kind.
func (r *recorder) wait(t *testing.T, kind string) sent {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		select {
		case s := <-r.ch:
			if s.kind == kind {
				return s
			}
		case <-deadline:
			r.mu.Lock()
			defer r.mu.Unlock()
			t.Fatalf("timed out waiting for %s; got %+v", kind, r.log)
		}
	}
}

type env struct {
	m *Manager
	// logins signs users in, borrowing m's sandboxes.
	logins *login.Service
	st     *store.Store
	rec    *recorder
	user   *store.User
	agent  *store.Agent
	acct   *store.Account
	// free and used are what the disk guard measures.
	free, used atomic.Int64
}

// serial runs one turn at a time, as for a pi agent, so messages from
// other chats wait behind a running turn.
func serial(c *Config) { c.Parallel = 1 }

// egressKey, passed to setup, turns the egress proxy on.
type egressKey []byte

// setup starts a manager on the local runtime. Options are func(*Config)
// or an egressKey.
func setup(t *testing.T, opts ...any) *env {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	root := t.TempDir()

	bin := filepath.Join(root, "bin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "claude"), []byte(fakeClaude), 0o755)
	t.Setenv("HERMITATOR_CLAUDE_BIN", filepath.Join(bin, "claude"))

	images := filepath.Join(root, "images")
	os.MkdirAll(filepath.Join(images, "universal-test", "rootfs"), 0o755)
	os.Symlink("universal-test", filepath.Join(images, "universal"))
	tools, err := sandbox.InstallTools(filepath.Join(root, "tools"), guestBinary, guestfiles.FS)
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	box, _ := secrets.New(make([]byte, secrets.KeySize))
	rt := &sandbox.Local{}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	// The disk guard sees a roomy disk and empty agents unless a test
	// says otherwise; the machine running the tests may be nearly full.
	e := &env{}
	e.free.Store(1 << 40)
	cfg := Config{
		DiskInterval:   50 * time.Millisecond,
		DiskReserve:    1 << 30,
		AgentDiskLimit: 1 << 30,
		DiskFree:       func(string) (int64, int64, error) { return e.free.Load(), 2 << 40, nil },
		DiskUsed:       func(*sandbox.Spec) (int64, error) { return e.used.Load(), nil },
		AgentsDir:      filepath.Join(root, "agents"),
		Images:         &sandbox.Images{Dir: images},
		Tools:          tools,
		Subnet:         netip.MustParsePrefix("10.88.0.0/16"),
		Debounce:       50 * time.Millisecond,
		ReapInterval:   100 * time.Millisecond,
		ProgressAfter:  time.Second,
		ProgressEvery:  100 * time.Millisecond,
		ResendInterval: 100 * time.Millisecond,
		PublicURL:      "https://hermitator.example.com",
	}
	var key []byte
	for _, opt := range opts {
		switch o := opt.(type) {
		case func(*Config):
			o(&cfg)
		case egressKey:
			key = o
		default:
			t.Fatalf("setup option %T", opt)
		}
	}
	m := New(cfg, st, vault.New(st, box, key, cfg.PublicURL, log), rt, log)
	rec := &recorder{ch: make(chan sent, 100)}
	m.SetMessenger(rec)
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}

	user := &store.User{Email: "a@example.com", PasswordHash: "x", Role: store.RoleUser}
	st.CreateUser(ctx, user)
	agent := &store.Agent{Name: "bot", Harness: store.HarnessClaude}
	if err := m.CreateAgent(ctx, user, agent, "universal"); err != nil {
		t.Fatal(err)
	}
	acct := &store.Account{UserID: user.ID, JID: "1:2@s.whatsapp.net", Status: store.AccountConnected}
	st.CreateAccount(ctx, acct)

	logins := login.New(ctx, login.Config{Vault: m.vault, Store: st, Lender: m, Notify: m.NotifyUser, PublicURL: cfg.PublicURL, Log: log})
	t.Cleanup(func() {
		cancel()
		logins.Wait()
		m.Wait()
		if spec, err := m.Spec(agent); err == nil {
			rt.Stop(context.Background(), spec)
		}
		st.Close()
	})
	e.m, e.logins, e.st, e.rec, e.user, e.agent, e.acct = m, logins, st, rec, user, agent, acct
	return e
}

func (e *env) msg(chat, text string, fromMe bool) im.Message {
	return im.Message{AccountID: e.acct.ID, Chat: chat, Sender: "1@s.whatsapp.net", ID: fmt.Sprint(time.Now().UnixNano()), FromMe: fromMe, Text: text, Time: time.Now()}
}

// thread is where a chat's conversation with the agent stands.
func (e *env) thread(chat string) *store.Thread {
	th, _ := e.st.Thread(context.Background(), store.ThreadKey{AgentID: e.agent.ID, AccountID: e.acct.ID, ChatJID: chat})
	return th
}

// idle waits until the agent has wrapped up its turn.
func (e *env) idle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for e.m.Status(e.agent.ID).Busy {
		if time.Now().After(deadline) {
			t.Fatal("agent never went idle")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (e *env) link(t *testing.T, chat string) {
	t.Helper()
	code, _, err := e.m.LinkCode(context.Background(), e.agent.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	e.m.HandleMessage(context.Background(), e.msg(chat, "/link "+strings.ToLower(code), true))
	if got := e.rec.wait(t, "text"); !strings.Contains(got.body, "Linked this chat") {
		t.Fatalf("link reply = %q", got.body)
	}
}

// from builds a message the way the gateway does for someone else
// writing to the linked account.
func (e *env) from(phone, text string) im.Message {
	m := e.msg(phone+"@s.whatsapp.net", text, false)
	m.Sender, m.SenderPhone = phone+"@s.whatsapp.net", phone
	return m
}

// quiet fails if hermitator sent anything to chat.
func (e *env) quiet(t *testing.T, chat string) {
	t.Helper()
	e.rec.mu.Lock()
	defer e.rec.mu.Unlock()
	for _, s := range e.rec.log {
		if s.chat == chat {
			t.Fatalf("hermitator answered a chat it should have ignored: %+v", s)
		}
	}
}

// inGroup is a message in a group chat.
func (e *env) inGroup(phone, text string) im.Message {
	m := e.from(phone, text)
	m.Chat, m.IsGroup, m.GroupSize, m.ChatName = "team@g.us", true, 3, "team"
	m.SenderName = "+" + phone
	return m
}

// fakeSpeaker stands in for piper.
type fakeSpeaker struct{}

func (fakeSpeaker) Available() bool { return true }
func (fakeSpeaker) Speak(_ context.Context, text string) ([]byte, error) {
	return []byte("OGG:" + text), nil
}

func (e *env) lastArgs(t *testing.T) string {
	t.Helper()
	spec, _ := e.m.Spec(e.agent)
	b, _ := os.ReadFile(filepath.Join(spec.Dir, "home", "last-args"))
	return string(b)
}

type fakeSTT struct{ prompt chan string }

func (f fakeSTT) Available() bool { return true }
func (f fakeSTT) Transcribe(_ context.Context, _, prompt string) (string, error) {
	f.prompt <- prompt
	return "ship it to Kaltura on Friday", nil
}
