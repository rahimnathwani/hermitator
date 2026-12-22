package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/rahimnathwani/hermitator/internal/turn"
)

// fake installs a stand-in harness binary that records its argv and the
// first line of stdin, prints a captured transcript, and waits for stdin
// to close the way the real tools do.
func fake(t *testing.T, envVar, fixture string) (args, stdin func() string) {
	t.Helper()
	dir := t.TempDir()
	fakeDir = dir
	fixturePath, _ := filepath.Abs(filepath.Join("testdata", fixture))
	script := filepath.Join(dir, "fake")
	body := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > " + dir + "/args\n" +
		"head -n 1 > " + dir + "/stdin\n" +
		"cat " + fixturePath + "\n" +
		"cat > " + dir + "/rest\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envVar, script)
	read := func(name string) func() string {
		return func() string {
			b, _ := os.ReadFile(filepath.Join(dir, name))
			return string(b)
		}
	}
	return read("args"), read("stdin")
}

// fakeDir is the last fake's directory; "rest" there holds what it was
// sent after the first line.
var fakeDir string

func run(t *testing.T, req *turn.Request) []turn.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if req.Workdir == "" {
		req.Workdir = t.TempDir()
	}
	var events []turn.Event
	if err := Run(ctx, req, func(e turn.Event) { events = append(events, e) }); err != nil {
		t.Fatal(err)
	}
	return events
}

func last(events []turn.Event) turn.Event {
	if len(events) == 0 {
		return turn.Event{}
	}
	return events[len(events)-1]
}

func ofType(events []turn.Event, typ string) []turn.Event {
	var out []turn.Event
	for _, e := range events {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func pngFile(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "img.png")
	os.WriteFile(p, []byte("\x89PNG\r\n\x1a\nfake"), 0o600)
	return p
}

func TestClaude(t *testing.T) {
	args, stdin := fake(t, "HERMITATOR_CLAUDE_BIN", "claude-turn.jsonl")
	events := run(t, &turn.Request{
		Harness:      turn.Claude,
		SessionID:    "4a0d6c4e-8a5c-4bb8-9c55-a1d7e1f2c3b4",
		Prompt:       "What colour is this?",
		Images:       []turn.Image{{Path: pngFile(t), MIME: "image/png"}},
		SystemPrompt: "Be brief.",
		Model:        "opus",
		Effort:       "high",
		Env:          map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "tok"},
	})

	res := last(events)
	if res.Type != turn.EventResult || res.IsError || !strings.Contains(res.Text, "red") {
		t.Fatalf("result = %+v", res)
	}
	if res.CostUSD <= 0 || res.SessionID == "" {
		t.Fatalf("result lacks cost or session: %+v", res)
	}
	tools := ofType(events, turn.EventTool)
	if len(tools) != 1 || tools[0].Tool != "Bash" || tools[0].Detail != "echo tool-ok" {
		t.Fatalf("tools = %+v", tools)
	}
	if ofType(events, turn.EventStarted)[0].Model != "claude-opus-5-5" {
		t.Fatalf("started event lacks model: %+v", events[0])
	}

	a := args()
	for _, want := range []string{"--input-format\nstream-json", "--dangerously-skip-permissions", "--model\nopus", "--effort\nhigh", "--disallowedTools\nAskUserQuestion,EnterPlanMode,ExitPlanMode", "--session-id\n4a0d6c4e-8a5c-4bb8-9c55-a1d7e1f2c3b4", "--append-system-prompt\nBe brief."} {
		if !strings.Contains(a, want) {
			t.Errorf("args missing %q:\n%s", want, a)
		}
	}
	var msg struct {
		Type    string `json:"type"`
		Message struct {
			Content []map[string]any `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(stdin()), &msg); err != nil {
		t.Fatalf("stdin not JSON: %v", err)
	}
	if msg.Type != "user" || len(msg.Message.Content) != 2 || msg.Message.Content[0]["type"] != "image" {
		t.Fatalf("stdin message = %+v", msg)
	}
}

func TestClaudeExitWithoutResultIsAnError(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "claude")
	os.WriteFile(script, []byte("#!/bin/sh\necho 'Invalid OAuth token' >&2\nexit 1\n"), 0o755)
	t.Setenv("HERMITATOR_CLAUDE_BIN", script)
	events := run(t, &turn.Request{Harness: turn.Claude, Prompt: "hi"})
	if e := last(events); e.Type != turn.EventError || !strings.Contains(e.Text, "Invalid OAuth token") {
		t.Fatalf("last event = %+v", e)
	}
}

func TestPi(t *testing.T) {
	args, stdin := fake(t, "HERMITATOR_PI_BIN", "pi-turn.jsonl")
	events := run(t, &turn.Request{
		Harness:   turn.Pi,
		SessionID: "4a0d6c4e-8a5c-4bb8-9c55-a1d7e1f2c3b4",
		Provider:  "openai-codex",
		Effort:    "minimal",
		Prompt:    "What colour is this?",
		Images:    []turn.Image{{Path: pngFile(t), MIME: "image/png"}},
	})

	res := last(events)
	if res.Type != turn.EventResult || res.IsError || !strings.Contains(res.Text, "Red") {
		t.Fatalf("result = %+v", res)
	}
	if res.CostUSD <= 0 || res.Model == "" {
		t.Fatalf("result lacks cost or model: %+v", res)
	}
	tools := ofType(events, turn.EventTool)
	if len(tools) != 1 || tools[0].Tool != "bash" || tools[0].Detail != "echo tool-ok" {
		t.Fatalf("tools = %+v", tools)
	}
	a := args()
	for _, want := range []string{"--mode\nrpc", "--session-id\n4a0d6c4e", "--provider\nopenai-codex", "--model\n" + DefaultModels["openai-codex"], "--thinking\nminimal"} {
		if !strings.Contains(a, want) {
			t.Errorf("args missing %q:\n%s", want, a)
		}
	}
	var prompt struct {
		Type   string    `json:"type"`
		Images []piImage `json:"images"`
	}
	if err := json.Unmarshal([]byte(stdin()), &prompt); err != nil || prompt.Type != "prompt" || len(prompt.Images) != 1 {
		t.Fatalf("prompt = %+v, %v", prompt, err)
	}
}

func TestFilesAreWrittenAndChangesSyncedBack(t *testing.T) {
	dir := t.TempDir()
	auth := filepath.Join(dir, "agent", "auth.json")
	script := filepath.Join(dir, "pi")
	// A pi that refreshes its token mid-turn, as the real one does.
	os.WriteFile(script, []byte("#!/bin/sh\nhead -n1 >/dev/null\necho '{\"refreshed\":true}' > "+auth+"\necho '{\"type\":\"agent_settled\"}'\ncat >/dev/null\n"), 0o755)
	t.Setenv("HERMITATOR_PI_BIN", script)
	events := run(t, &turn.Request{
		Harness: turn.Pi,
		Prompt:  "hi",
		Files:   []turn.File{{Path: auth, Content: `{"old":true}`, Sync: true}},
	})
	files := ofType(events, turn.EventFile)
	if len(files) != 1 || !strings.Contains(files[0].Content, "refreshed") {
		t.Fatalf("file events = %+v", files)
	}
	if fi, err := os.Stat(auth); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("auth file mode = %v, %v", fi.Mode(), err)
	}
}

func TestSummarize(t *testing.T) {
	cases := []struct {
		in   map[string]any
		want string
	}{
		{map[string]any{"command": "npm   test\n --watch"}, "npm test --watch"},
		{map[string]any{"file_path": "/workspace/a.go", "content": "x"}, "/workspace/a.go"},
		{map[string]any{"limit": 3.0}, ""},
	}
	for _, c := range cases {
		if got := summarize("t", c.in); got != c.want {
			t.Errorf("summarize(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestClaudeUsageAndTodos(t *testing.T) {
	fake(t, "HERMITATOR_CLAUDE_BIN", "claude-usage-todos.jsonl")
	events := run(t, &turn.Request{Harness: turn.Claude, Prompt: "hi"})
	usage := ofType(events, turn.EventUsage)
	if len(usage) != 1 || len(usage[0].Windows) != 2 || usage[0].Windows[0].Name != "five_hour" || usage[0].Windows[1].Utilization != 0.64 {
		t.Fatalf("usage = %+v", usage)
	}
	todos := ofType(events, turn.EventTodos)
	if len(todos) != 1 || len(todos[0].Todos) != 3 || todos[0].Todos[1] != (turn.Todo{Content: "Run the tests", Status: "in_progress"}) {
		t.Fatalf("todos = %+v", todos)
	}
}

func TestCompact(t *testing.T) {
	args, stdin := fake(t, "HERMITATOR_PI_BIN", "pi-compact.jsonl")
	res := last(run(t, &turn.Request{Harness: turn.Pi, SessionID: "4a0d6c4e", Provider: "openai-codex", Compact: true, Prompt: "Keep the codeword."}))
	if res.Type != turn.EventResult || res.ContextTokens != 26484 || res.CostUSD < 0.0056 || !strings.Contains(res.Text, "43425") {
		t.Fatalf("pi compact = %+v", res)
	}
	if !strings.Contains(stdin(), `"customInstructions":"Keep the codeword."`) || !strings.Contains(args(), "--session-id\n4a0d6c4e") {
		t.Fatalf("pi was sent %q with %q", stdin(), args())
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	os.MkdirAll(filepath.Join(home, ".claude", "projects", "w"), 0o755)
	os.WriteFile(filepath.Join(home, ".claude", "projects", "w", "b2fbb8dd.jsonl"), nil, 0o644)
	args, _ = fake(t, "HERMITATOR_CLAUDE_BIN", "claude-compact.jsonl")
	res = last(run(t, &turn.Request{Harness: turn.Claude, SessionID: "b2fbb8dd", Compact: true, Model: "haiku", Prompt: "Keep the codeword."}))
	if res.Type != turn.EventResult || res.CostUSD != 0.0213 || !strings.Contains(res.Text, "36641") || res.ContextTokens != 0 {
		t.Fatalf("claude compact = %+v", res)
	}
	if a := args(); !strings.HasPrefix(a, "-p\n/compact Keep the codeword.\n--resume\nb2fbb8dd\n") || !strings.Contains(a, "--model\nhaiku") {
		t.Fatalf("claude args:\n%s", a)
	}
	// Nothing to compact without a transcript.
	if res := last(run(t, &turn.Request{Harness: turn.Claude, SessionID: "none", Compact: true})); res.Type != turn.EventError {
		t.Fatalf("compacting a missing conversation = %+v", res)
	}
}

// A turn with a spending limit stops partway at it, in both harnesses.
func TestBudget(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	os.MkdirAll(filepath.Join(home, ".claude", "projects", "w"), 0o755)
	os.WriteFile(filepath.Join(home, ".claude", "projects", "w", "b2fbb8dd.jsonl"), nil, 0o644)
	args, _ := fake(t, "HERMITATOR_CLAUDE_BIN", "claude-budget.jsonl")
	res := last(run(t, &turn.Request{Harness: turn.Claude, SessionID: "b2fbb8dd", Prompt: "build it", MaxCostUSD: 0.25, SessionCostUSD: 1.5}))
	if res.Type != turn.EventResult || res.StopReason != turn.StopBudget || !res.IsError || res.CostUSD != 1.76 {
		t.Fatalf("claude over budget = %+v", res)
	}
	// Claude Code counts the resumed session's running total against it.
	if a := args(); !strings.Contains(a, "--max-budget-usd\n1.7500\n") {
		t.Fatalf("claude args:\n%s", a)
	}
	run(t, &turn.Request{Harness: turn.Claude, SessionID: "new-one", Prompt: "hi", MaxCostUSD: 0.25, SessionCostUSD: 1.5})
	if a := args(); !strings.Contains(a, "--max-budget-usd\n0.2500\n") {
		t.Fatalf("a new session's budget:\n%s", a)
	}
	run(t, &turn.Request{Harness: turn.Claude, SessionID: "new-one", Prompt: "hi"})
	if strings.Contains(args(), "--max-budget-usd") {
		t.Fatal("a budget with no limit set")
	}

	fake(t, "HERMITATOR_PI_BIN", "pi-budget.jsonl")
	res = last(run(t, &turn.Request{Harness: turn.Pi, SessionID: "p1", Provider: "openai-codex", Prompt: "build it", MaxCostUSD: 0.05}))
	if res.Type != turn.EventResult || res.StopReason != turn.StopBudget || res.CostUSD < 0.0699 || res.CostUSD > 0.0701 || res.Text != "Still building." {
		t.Fatalf("pi over budget = %+v", res)
	}
	if rest, _ := os.ReadFile(filepath.Join(fakeDir, "rest")); !strings.Contains(string(rest), `{"type":"abort"}`) {
		t.Fatalf("pi was not told to stop: %q", rest)
	}
}

// pi ends a turn whose last answer hit the output limit; the result says
// so, and tells a full context, where pi leaves the model a few tokens to
// answer with, from an answer that ran long.
func TestPiCutOff(t *testing.T) {
	fake(t, "HERMITATOR_PI_BIN", "pi-cutoff.jsonl")
	res := last(run(t, &turn.Request{Harness: turn.Pi, SessionID: "p1", Provider: "openai-codex", Prompt: "make a video"}))
	if res.Type != turn.EventResult || res.StopReason != turn.StopLength || res.IsError || res.Text != "Continuing now to build the scene." {
		t.Fatalf("cut off = %+v", res)
	}
	fake(t, "HERMITATOR_PI_BIN", "pi-context-full.jsonl")
	res = last(run(t, &turn.Request{Harness: turn.Pi, SessionID: "p1", Provider: "openai-codex", Prompt: "what happened?"}))
	if res.Type != turn.EventResult || res.StopReason != turn.StopContextFull || res.Text != "" || res.ContextTokens != 310139 {
		t.Fatalf("context full = %+v", res)
	}
	fake(t, "HERMITATOR_PI_BIN", "pi-overflow.jsonl")
	res = last(run(t, &turn.Request{Harness: turn.Pi, SessionID: "p1", Provider: "coralbricks", Prompt: "make it great"}))
	if res.Type != turn.EventResult || res.StopReason != turn.StopContextFull || res.IsError || res.Text != "" || res.ContextTokens != 3145358 {
		t.Fatalf("refused as too long = %+v", res)
	}
	fake(t, "HERMITATOR_PI_BIN", "pi-turn.jsonl")
	if res := last(run(t, &turn.Request{Harness: turn.Pi, SessionID: "p1", Provider: "openai-codex", Prompt: "hi"})); res.StopReason != "" {
		t.Fatalf("a finished turn = %+v", res)
	}
}

// pi ends a turn on provider errors its retry patterns miss, such as Coral
// Bricks' "temporarily unavailable"; the harness waits and has it carry
// on. An error pi retried itself and gave up on ends the turn.
func TestPiRetriesTransientErrors(t *testing.T) {
	delays := piRetryDelays
	piRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { piRetryDelays = delays })
	dir := t.TempDir()
	unavailable := `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"Coral Bricks is temporarily unavailable. Please retry."}}`
	done := `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Here is the plan."}],"stopReason":"stop"}}`
	gaveUp := `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"429 no capacity for model; retry shortly"}}` +
		"\n" + `{"type":"auto_retry_end","success":false,"attempt":3}`
	settled := `{"type":"agent_settled"}`
	script := func(answers ...string) {
		body := "#!/bin/sh\n"
		for _, a := range answers {
			body += fmt.Sprintf("IFS= read -r line || exit 0\necho \"$line\" >> %s/prompts\ncat <<'EOF'\n%s\n%s\nEOF\n", dir, a, settled)
		}
		body += "cat >/dev/null\n"
		os.Remove(filepath.Join(dir, "prompts"))
		os.WriteFile(filepath.Join(dir, "pi"), []byte(body), 0o755)
		t.Setenv("HERMITATOR_PI_BIN", filepath.Join(dir, "pi"))
	}
	prompts := func() int {
		b, _ := os.ReadFile(filepath.Join(dir, "prompts"))
		return strings.Count(string(b), "\n")
	}

	script(unavailable, done)
	events := run(t, &turn.Request{Harness: turn.Pi, Prompt: "plan a video"})
	if res := last(events); res.Type != turn.EventResult || res.IsError || res.Text != "Here is the plan." {
		t.Fatalf("after a retry = %+v", res)
	}
	if n := prompts(); n != 2 {
		t.Fatalf("pi was sent %d prompts, not 2", n)
	}
	if tools := ofType(events, turn.EventTool); len(tools) != 1 || !strings.Contains(tools[0].Detail, "temporarily unavailable") {
		t.Fatalf("tool events = %+v", tools)
	}

	script(unavailable, unavailable, unavailable)
	if res := last(run(t, &turn.Request{Harness: turn.Pi, Prompt: "plan a video"})); !res.IsError || prompts() != 3 {
		t.Fatalf("after %d prompts, = %+v", prompts(), res)
	}

	script(gaveUp, done)
	if res := last(run(t, &turn.Request{Harness: turn.Pi, Prompt: "plan a video"})); !res.IsError || prompts() != 1 {
		t.Fatalf("pi gave up, then after %d prompts = %+v", prompts(), res)
	}
}

// pi has no Coral Bricks provider: turns on it load the extension that
// adds one from the tools bundle, and other turns do not.
func TestPiLoadsCoralBricksExtension(t *testing.T) {
	t.Setenv("HERMITATOR_TOOLS", "/tools")
	args, _ := fake(t, "HERMITATOR_PI_BIN", "pi-turn.jsonl")
	run(t, &turn.Request{Harness: turn.Pi, Provider: "coralbricks", Model: "deepseek-v4.1-flash-value", Prompt: "hi"})
	if !strings.Contains(args(), "--extension\n/tools/lib/pi-coralbricks-provider/index.ts\n--provider\ncoralbricks\n") {
		t.Fatalf("pi args:\n%s", args())
	}
	run(t, &turn.Request{Harness: turn.Pi, Provider: "deepseek", Prompt: "hi"})
	if strings.Contains(args(), "--extension") {
		t.Fatalf("pi args for another provider:\n%s", args())
	}
}

// A fork runs in a copy of the session, which Discard deletes afterwards.
func TestForkAndDiscard(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	args, _ := fake(t, "HERMITATOR_PI_BIN", "pi-turn.jsonl")
	events := run(t, &turn.Request{Harness: turn.Pi, SessionID: "p1", Provider: "openai-codex", Prompt: "look back", Fork: true})
	m := regexp.MustCompile(`--fork\np1\n--session-id\n([0-9a-f-]{36})\n`).FindStringSubmatch(args())
	if m == nil {
		t.Fatalf("pi args:\n%s", args())
	}
	if res := last(events); res.SessionID != m[1] {
		t.Fatalf("the fork's result names session %q, not %q", res.SessionID, m[1])
	}

	claude := filepath.Join(home, ".claude", "projects", "w", "c-fork.jsonl")
	pi := filepath.Join(home, ".pi", "agent", "sessions", "--w--", "2026-10-19T18-44-10-744Z_p-fork.jsonl")
	keep := filepath.Join(home, ".claude", "projects", "w", "c-main.jsonl")
	for _, f := range []string{claude, pi, keep} {
		os.MkdirAll(filepath.Dir(f), 0o755)
		os.WriteFile(f, nil, 0o644)
	}
	if res := last(run(t, &turn.Request{Harness: turn.Claude, SessionID: "missing", Prompt: "look back", Fork: true, Discard: true})); res.Type != turn.EventError {
		t.Fatalf("a throwaway fork of a missing conversation = %+v", res)
	}
	discardSession(turn.Claude, "c-fork")
	discardSession(turn.Pi, "p-fork")
	discardSession(turn.Claude, "*")
	for _, f := range []string{claude, pi} {
		if _, err := os.Stat(f); err == nil {
			t.Errorf("%s was kept", f)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("another session's transcript went too: %v", err)
	}
}

func TestClaudeReportsConversationSize(t *testing.T) {
	fake(t, "HERMITATOR_CLAUDE_BIN", "claude-turn.jsonl")
	// The last call of the captured turn read 2 + 9459 + 27004 tokens.
	if res := last(run(t, &turn.Request{Harness: turn.Claude, Prompt: "hi"})); res.ContextTokens != 36465 {
		t.Fatalf("context = %d", res.ContextTokens)
	}
}

func TestPiModelsKeepsAFileItCannotRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models.json")
	// pi allows comments; Go's JSON does not, so the file is set aside.
	agents := "{\n  // mine\n  \"providers\": {\"ollama\": {}}\n}"
	os.WriteFile(path, []byte(agents), 0o600)
	ours := `{"providers":{"custom-explabs":{"baseUrl":"https://api.experientiallabs.ai/v1"}}}`
	if got := mergePiModels(path, ours); got != ours {
		t.Fatalf("merged = %s", got)
	}
	if b, _ := os.ReadFile(path + ".bak"); string(b) != agents {
		t.Fatalf("backup = %q", b)
	}
	// With no file yet, the host's providers are the whole of it.
	if got := mergePiModels(filepath.Join(t.TempDir(), "models.json"), ours); got != ours {
		t.Fatalf("fresh = %s", got)
	}
}

func TestPiModelsReplacesTheHostsEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models.json")
	// An earlier turn left a user's provider, models added to OpenCode Go
	// and the Coral Bricks entry hermitator wrote before its extension
	// took over; the agent added ollama itself.
	os.WriteFile(path, []byte(`{"providers":{"ollama":{"baseUrl":"http://localhost:11434/v1"},
		"custom-gone":{"baseUrl":"https://gone.example.com/v1"},"opencode-go":{"models":[{"id":"removed-model"}]},
		"coralbricks":{"baseUrl":"https://inference.coralbricks.ai/v1","api":"openai-responses"}}}`), 0o600)
	got := mergePiModels(path, `{"providers":{}}`)
	var doc struct{ Providers map[string]json.RawMessage }
	if err := json.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Providers["ollama"]; !ok || len(doc.Providers) != 1 {
		t.Fatalf("merged = %s", got)
	}
}
