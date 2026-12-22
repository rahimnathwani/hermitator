package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rahimnathwani/hermitator/internal/turn"
)

// piEvent is the subset of `pi --mode rpc` output that hermitator reads.
type piEvent struct {
	Type     string         `json:"type"`
	ID       string         `json:"id"`
	Command  string         `json:"command"`
	Success  *bool          `json:"success"`
	Error    string         `json:"error"`
	Method   string         `json:"method"`
	ToolName string         `json:"toolName"`
	Args     map[string]any `json:"args"`
	Aborted  bool           `json:"aborted"`
	// Data is a command's answer; compact's has these.
	Data *struct {
		TokensBefore         int `json:"tokensBefore"`
		EstimatedTokensAfter int `json:"estimatedTokensAfter"`
		Usage                struct {
			Cost struct {
				Total float64 `json:"total"`
			} `json:"cost"`
		} `json:"usage"`
	} `json:"data"`
	Message *piMessage `json:"message"`
}

// piMessage is a model message, as message_end carries it.
type piMessage struct {
	Role         string `json:"role"`
	StopReason   string `json:"stopReason"`
	ErrorMessage string `json:"errorMessage"`
	Model        string `json:"model"`
	Content      []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Usage struct {
		Input      int `json:"input"`
		Output     int `json:"output"`
		CacheRead  int `json:"cacheRead"`
		CacheWrite int `json:"cacheWrite"`
		Cost       struct {
			Total float64 `json:"total"`
		} `json:"cost"`
	} `json:"usage"`
}

type piImage struct {
	Type     string `json:"type"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
}

// contextFullOutput is the fewest output tokens a cut-off answer has
// when the cause is the output limit rather than a full context. Once
// pi counts the context as filling the model's window it leaves the model
// its floor of output tokens (16 on the Responses API), and no real limit
// is that small.
const contextFullOutput = 64

// piRetryDelays are the waits before hermitator asks pi to carry on after
// a provider error that pi did not retry itself; there is one retry per
// entry. A variable so tests need not wait.
var piRetryDelays = []time.Duration{20 * time.Second, 60 * time.Second}

// piTransient matches provider errors that say to try again later. pi
// retries the ones it recognises, but its patterns miss some gateways'
// wording: Coral Bricks streams "Coral Bricks is temporarily unavailable.
// Please retry.", which pi takes as final and ends the turn on.
var piTransient = regexp.MustCompile(`(?i)temporarily unavailable|please retry|try again|retry shortly|no capacity|overloaded|server error|upstream|\b(429|500|502|503|504)\b`)

// piFinal matches errors that waiting does not fix, whatever else they say.
var piFinal = regexp.MustCompile(`(?i)quota|billing|balance|insufficient|credit|usage limit|api key|unauthori[sz]ed|forbidden|context|\b40[0134]\b`)

// piOverflow matches a provider's refusal of a request too big for the
// model's context window; piOverflowTokens finds the size it gives. pi
// compacts and tries once more, but what it keeps of the latest work can
// be the cause (one large image read), so the conversation stays stuck.
var (
	piOverflow       = regexp.MustCompile(`(?i)maximum context length|context[_ ]length[_ ]exceeded|exceeds? the (model's )?context|prompt is too long`)
	piOverflowTokens = regexp.MustCompile(`resulted in (\d+) tokens`)
)

// Extension dialogs that block until the RPC client answers. Nobody is at
// a keyboard, so hermitator cancels them.
var piDialogs = map[string]bool{"select": true, "confirm": true, "input": true, "editor": true}

func runPi(ctx context.Context, req *turn.Request, workdir string, emit Emit) error {
	args, sessionID := piArgs(req)
	cmd := exec.CommandContext(ctx, Getenv("HERMITATOR_PI_BIN", "pi"), args...)
	cmd.Dir = workdir
	cmd.Env = environ(req.Env)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	stderr := &tail{n: 4096}
	cmd.Stderr = stderr
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start pi: %w", err)
	}
	stdin := &lockedWriter{w: stdinPipe}
	stdin.writeLine(piCommand(req))

	// On abort, ask pi to stop cleanly before the context kills it.
	stopAbort := context.AfterFunc(ctx, func() {
		stdin.writeLine([]byte(`{"type":"abort"}`))
	})
	defer stopAbort()

	emit(turn.Event{Type: turn.EventStarted, SessionID: sessionID})
	s := &piStream{ctx: ctx, emit: emit, stdin: stdin, budget: req.MaxCostUSD}
	readLines(stdout, s.handle)
	waitErr := cmd.Wait()

	switch {
	case req.Compact && s.failed != "":
		emit(turn.Event{Type: turn.EventError, Text: "pi did not compact: " + s.failed, SessionID: sessionID})
	case req.Compact && s.compacted != "":
		emit(turn.Event{Type: turn.EventResult, Text: s.compacted, SessionID: sessionID, CostUSD: s.cost, ContextTokens: s.context})
	case s.failed != "":
		emit(turn.Event{Type: turn.EventError, Text: "pi rejected the prompt: " + s.failed, SessionID: sessionID})
	case s.overBudget:
		emit(turn.Event{Type: turn.EventResult, Text: s.lastText, SessionID: sessionID, CostUSD: s.cost, Model: s.modelUsed,
			ContextTokens: s.context, IsError: true, StopReason: turn.StopBudget})
	case !s.settled:
		msg := stderr.String()
		if ctx.Err() != nil {
			msg = "turn aborted"
		} else if msg == "" && waitErr != nil {
			msg = waitErr.Error()
		} else if msg == "" {
			msg = "pi exited before the turn finished"
		}
		emit(turn.Event{Type: turn.EventError, Text: msg, SessionID: sessionID})
	default:
		ev := turn.Event{Type: turn.EventResult, Text: s.lastText, SessionID: sessionID, CostUSD: s.cost, Model: s.modelUsed, ContextTokens: s.context}
		if s.lastText == "" && s.lastError != "" {
			ev.Text, ev.IsError = s.lastError, true
		}
		// pi ends the turn when an answer is cut off with no tool call in
		// it, so whatever the agent said last was not meant as its reply.
		if s.lastStop == "length" {
			ev.StopReason = turn.StopLength
			if s.lastOutput < contextFullOutput {
				ev.StopReason = turn.StopContextFull
			}
		}
		if s.lastStop == "error" && piOverflow.MatchString(s.lastError) {
			ev.Text, ev.IsError, ev.StopReason = s.lastText, false, turn.StopContextFull
			if m := piOverflowTokens.FindStringSubmatch(s.lastError); m != nil {
				ev.ContextTokens, _ = strconv.Atoi(m[1])
			}
		}
		emit(ev)
	}
	return nil
}

// piArgs are pi's flags for a turn, and the session the turn runs in: a
// fork gets a new one.
func piArgs(req *turn.Request) (args []string, sessionID string) {
	args = []string{"--mode", "rpc"}
	sessionID = req.SessionID
	switch {
	case req.Fork && req.SessionID != "":
		// pi copies the history into a new session with the ID it is given.
		sessionID = newSessionID()
		args = append(args, "--fork", req.SessionID, "--session-id", sessionID)
	case req.SessionID != "":
		args = append(args, "--session-id", req.SessionID)
	}
	model := req.Model
	if model == "" {
		model = DefaultModels[req.Provider]
	}
	if ext, ok := HostProviders[req.Provider]; ok {
		args = append(args, "--extension", filepath.Join(Getenv("HERMITATOR_TOOLS", turn.ToolsDir), "lib", ext))
	}
	if req.Provider != "" && model != "" {
		args = append(args, "--provider", req.Provider)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if req.Effort != "" {
		args = append(args, "--thinking", req.Effort)
	}
	if req.SystemPrompt != "" {
		args = append(args, "--append-system-prompt", req.SystemPrompt)
	}
	return args, sessionID
}

// piCommand is the RPC command that starts the turn: the prompt with its
// images, or a compaction.
func piCommand(req *turn.Request) []byte {
	if req.Compact {
		compact := map[string]any{"id": "turn", "type": "compact"}
		if req.Prompt != "" {
			compact["customInstructions"] = req.Prompt
		}
		b, _ := json.Marshal(compact)
		return b
	}
	var images []piImage
	for _, img := range req.Images {
		data, err := readImage(img)
		if err != nil {
			continue
		}
		images = append(images, piImage{Type: "image", Data: data, MimeType: img.MIME})
	}
	b, _ := json.Marshal(map[string]any{"id": "turn", "type": "prompt", "message": req.Prompt, "images": images})
	return b
}

// piStream follows pi's RPC events through a turn, answering what needs
// an answer on stdin, and keeps what the outcome is made of.
type piStream struct {
	ctx   context.Context
	emit  Emit
	stdin *lockedWriter
	// budget is the turn's MaxCostUSD; 0 is none.
	budget float64

	lastText  string
	lastError string
	// lastStop and lastOutput are the last answer's stop reason and the
	// tokens it wrote.
	lastStop   string
	lastOutput int
	cost       float64
	modelUsed  string
	settled    bool
	failed     string
	context    int
	compacted  string
	// overBudget is set once the turn has spent its budget.
	overBudget bool
	// piGaveUp is set when pi retried the last error itself and stopped;
	// retries counts hermitator's own retries in this turn.
	piGaveUp bool
	retries  int
}

func (s *piStream) handle(line []byte) {
	var ev piEvent
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	switch ev.Type {
	case "response":
		if ev.Command == "prompt" && ev.Success != nil && !*ev.Success {
			s.failed = ev.Error
			s.stdin.Close()
		}
		if ev.Command == "compact" && ev.Success != nil {
			if *ev.Success && ev.Data != nil {
				s.cost += ev.Data.Usage.Cost.Total
				s.context = ev.Data.EstimatedTokensAfter
				s.compacted = fmt.Sprintf("compacted %d tokens to about %d", ev.Data.TokensBefore, ev.Data.EstimatedTokensAfter)
			} else {
				s.failed = ev.Error
			}
			s.settled = true
			s.stdin.Close()
		}
	case "extension_ui_request":
		if piDialogs[ev.Method] {
			resp, _ := json.Marshal(map[string]any{"type": "extension_ui_response", "id": ev.ID, "cancelled": true})
			s.stdin.writeLine(resp)
		}
	case "tool_execution_start":
		s.emit(turn.Event{Type: turn.EventTool, Tool: ev.ToolName, Detail: summarize(ev.ToolName, ev.Args)})
	case "message_end":
		s.messageEnd(ev.Message)
	case "auto_retry_end":
		if ev.Success != nil && !*ev.Success {
			s.piGaveUp = true
		}
	case "agent_settled":
		if !ev.Aborted && s.retryLater() {
			return
		}
		s.settled = true
		// Closing stdin is pi's signal for an orderly shutdown.
		s.stdin.Close()
	}
}

// messageEnd takes in one finished model message: its cost, size and
// text, stopping the turn once it is over budget.
func (s *piStream) messageEnd(m *piMessage) {
	if m == nil || m.Role != "assistant" {
		return
	}
	s.cost += m.Usage.Cost.Total
	if s.budget > 0 && s.cost >= s.budget && !s.overBudget {
		s.overBudget = true
		s.stdin.writeLine([]byte(`{"type":"abort"}`))
	}
	if u := m.Usage; u.Input+u.CacheRead+u.CacheWrite > 0 {
		s.context = u.Input + u.CacheRead + u.CacheWrite
	}
	if m.Model != "" {
		s.modelUsed = m.Model
	}
	s.lastStop, s.lastOutput = m.StopReason, m.Usage.Output
	s.piGaveUp = false
	if m.StopReason == "error" || m.StopReason == "aborted" {
		s.lastError = m.ErrorMessage
	}
	var sb strings.Builder
	for _, c := range m.Content {
		if c.Type == "text" {
			sb.WriteString(c.Text)
		}
	}
	if text := strings.TrimSpace(sb.String()); text != "" {
		s.lastText = text
		s.emit(turn.Event{Type: turn.EventText, Text: text})
	}
}

// retryLater decides whether a turn that ended on a provider error should
// carry on instead, and if so asks pi to, after a wait; it reports whether
// it did. It leaves alone errors pi has already retried and given up on,
// since pi waits between its own attempts, so more would only stretch a
// lasting outage into a longer one.
func (s *piStream) retryLater() bool {
	if s.lastStop != "error" || s.piGaveUp || s.overBudget || s.retries >= len(piRetryDelays) ||
		!piTransient.MatchString(s.lastError) || piFinal.MatchString(s.lastError) {
		return false
	}
	delay := piRetryDelays[s.retries]
	s.retries++
	s.emit(turn.Event{Type: turn.EventTool, Tool: "retry",
		Detail: fmt.Sprintf("the model provider failed (%s); trying again in %s", s.lastError, delay)})
	msg, _ := json.Marshal(map[string]any{"type": "prompt", "message": "(The model provider failed with a temporary error, \"" +
		s.lastError + "\", and has been retried. Carry on with the task from where you left off.)"})
	go func() {
		select {
		case <-time.After(delay):
			s.stdin.writeLine(msg)
		case <-s.ctx.Done():
			// pi is idle, so an abort would do nothing; closing stdin
			// ends it, and the turn reports that it was aborted.
			s.stdin.Close()
		}
	}()
	return true
}

// lockedWriter serialises writes to pi's stdin, which the event loop and
// the abort hook both use, and tolerates writes after close.
type lockedWriter struct {
	mu     sync.Mutex
	w      io.WriteCloser
	closed bool
}

func (l *lockedWriter) writeLine(b []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		l.w.Write(append(b, '\n'))
	}
}

func (l *lockedWriter) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		l.closed = true
		l.w.Close()
	}
}
