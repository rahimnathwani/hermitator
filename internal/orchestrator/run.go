package orchestrator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/ids"
	"github.com/rahimnathwani/hermitator/internal/im"
	"github.com/rahimnathwani/hermitator/internal/media"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/spool"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/turn"
	"github.com/rahimnathwani/hermitator/internal/vault"
	"github.com/rahimnathwani/hermitator/internal/wamd"
)

// waitedFor is how long a message may have waited before the agent is
// told its age. WhatsApp keeps messages for a device that is offline and
// delivers them all when it is back, so after an outage an instruction
// can arrive hours after it was typed.
const waitedFor = 10 * time.Minute

// quoteAfter is how long a turn may take before its reply quotes the
// message it answers. A quick answer in a direct chat follows its
// question; one that comes minutes later, or in a group, or after
// waiting behind another turn, needs saying what it is about.
const quoteAfter = time.Minute

// maxMessage is the longest single WhatsApp message hermitator sends.
// WhatsApp allows far more, but long walls of text are unreadable on a
// phone.
const maxMessage = 3500

const systemPrompt = `You are running inside hermitator: an isolated Linux machine (a gVisor sandbox) that is yours to use. %s

- Your final reply is delivered as a WhatsApp message, so keep it short and readable on a phone. WhatsApp formatting is *bold*, _italic_, ~strikethrough~ and ` + "```code```" + `. Do not use tables or headings.
- Files the user sends you are saved under %s; their paths appear in the message.
- To send the user a file (a screenshot, chart, PDF, archive...), run: whatsapp-send <path> [caption]
- /workspace is your working directory. The whole filesystem persists between conversations, including anything you install with apt, npm, pip or uv. Run as root; there is no sudo prompt.
- When nobody is talking to you the machine is suspended. Background processes you leave running (dev servers, databases) are frozen and continue when the next message arrives. Start them with their output redirected to a file, for example: nohup npm run dev > /tmp/dev.log 2>&1 &. The shell you start them from goes away at the end of your turn.
- For screenshots and browser automation there is Playwright for Python (from playwright.sync_api import sync_playwright) and for Node (require("playwright")), plus a chromium command for one-off captures. After taking a screenshot, look at it before sending it, so you know the page really loaded.
- Claude Code and pi come with this machine and are updated for you. Do not update or reinstall them yourself (npm install -g, claude update, pi update self): a copy you install hides every later update. Plugins, extensions, skills and MCP servers are yours to install.
- To do something later, run: hermitator-guest schedule --at 9am|--in 2h|--cron "0 9 * * 1-5" --name "short name" PROMPT. At that time PROMPT reaches you here as a message, in this conversation, and your reply goes to this chat. Times are the owner's (%s; TZ is set to it, so date shows their time). hermitator-guest tasks lists tasks, hermitator-guest unschedule ID cancels one. Schedule only what the user asked for or agreed to; hermitator tells them about every task you set.%s
- A background job freezes when the machine sleeps.%s For a fixed message when it ends, have the job finish with whatsapp-send --text "...", started as: nohup hermitator-guest hold -- sh -c 'CMD > /tmp/job.log 2>&1; whatsapp-send --text "done: ..."' >/dev/null 2>&1 &
- When you need the user to choose between a few options, ask with a poll they can tap: hermitator-guest ask "Deploy to production?" "Yes" "No" "Staging first". Their choice arrives as their next message. Use it for real decisions, not for every question.
- A table, chart or diagram wider than a phone screen is unreadable in WhatsApp. Render it to an image instead (HTML or Mermaid through Playwright), look at it, and send it with whatsapp-send.
- Each message starts you afresh in the same conversation, so anything you install or configure is loaded from the next message, not this one; say so when you install something. Add MCP servers for the whole machine (claude mcp add --scope user ...), not in a project .mcp.json, which needs approval you cannot give here. A server that signs in through a browser cannot sign in from here: tell the user to open your Terminal tab on the hermitator page, run claude, and sign in with /mcp.`

func (m *Manager) agentPrompt(spec *sandbox.Spec, loc *time.Location, last im.Message) string {
	who := "The user talks to you over WhatsApp."
	switch {
	case last.AccountID == "":
		who = "The user talks to you through hermitator's web console; their messages normally arrive over WhatsApp."
	case last.IsGroup && last.ChatName != "":
		who = fmt.Sprintf("You are in the WhatsApp group %q; each message is prefixed with its sender's name.", last.ChatName)
	case last.SenderName != "" && !last.FromMe:
		who = fmt.Sprintf("You are talking to %s over WhatsApp.", last.SenderName)
	}
	// What this sandbox's guest commands can do: one restored from a
	// checkpoint keeps the bundle it booted with, which may predate some.
	watch, notify := "", ""
	if m.newGuest(spec) {
		watch = " To watch for something (a failing build, a new issue), add --if 'COMMAND': at each time hermitator runs COMMAND here first and wakes you, with what it printed, only if it prints something, so checks that find nothing cost no model calls."
		notify = ` For a long one whose result you should look at (a test suite, a build, a deploy), start it as: nohup hermitator-guest notify --name "test suite" -- CMD > /tmp/job.log 2>&1 & and end your turn: it keeps the machine awake while CMD runs, then starts a new turn for you with its exit code and the end of its output, so you can tell the user how it went. Never wait or poll for it.`
	}
	prompt := fmt.Sprintf(systemPrompt, who, path.Join(m.rt.GuestShared(spec), turn.InboxDir), loc, watch, notify)
	if m.canSpeak() {
		prompt += "\n- To answer out loud, run: whatsapp-send --voice \"what to say\". It arrives as a voice note. Do that when the user sent a voice note and asked for voice back, or is plainly away from a screen; keep it short and plain, with nothing that only makes sense written down, and send anything they will need to read as text. An .ogg file sent with whatsapp-send also arrives as a voice note."
	}
	if m.newGuest(spec) {
		where := "the Browser tab of your page in hermitator"
		if m.cfg.PublicURL != "" {
			where = strings.TrimSuffix(m.cfg.PublicURL, "/") + BrowserPath(spec.ID)
		}
		prompt += "\n- When a site needs the user to sign in (a login, a CAPTCHA, a code sent to their phone), run: hermitator-guest browser URL. It opens URL in your own Chromium, which keeps its cookies; send the user " + where + ", where they can see and use it, and end your turn. When they say they are done, use the signed-in session from Playwright with chromium.connect_over_cdp(\"http://127.0.0.1:9222\") and browser.contexts[0]. Leave the browser running while you need the session (it sleeps with the machine; closing it ends sessions that last only until the browser closes); hermitator-guest browser --close quits it."
	}
	if m.Previews() {
		prompt += "\n- To let the user open a web server you run (a dev server, a demo), have it listen on 0.0.0.0 (vite --host, next dev -H 0.0.0.0) and run: hermitator-guest preview PORT. It prints a link to send them; it works from their phone, and opening it wakes this machine. Anyone with the link can see the page, so offer it for things meant to be seen."
		if m.newGuest(spec) {
			// Agents that spliced an app's own path and token into the
			// link by hand dropped its secret, or the app's token.
			prompt += " For a page other than the root, or an app that prints its own local link with a token, pass that instead (hermitator-guest preview http://localhost:4747/w/abc?t=xyz) and send the link it prints unchanged; never edit a preview link yourself."
		}
	}
	return prompt
}

// runTurn runs one turn for a batch of messages and delivers the reply.
// It reports whether the sandbox was left running.
func (m *Manager) runTurn(a *actor, t *activeTurn, batch []im.Message) bool {
	ctx, cancel := context.WithTimeout(m.ctx, m.cfg.MaxTurn)
	defer cancel()
	r := &turnRun{m: m, a: a, t: t, batch: batch, last: batch[len(batch)-1], chat: m.turnChat(batch)}
	if !r.load(ctx) {
		return false
	}
	// From here the batch is answered, if only with an error: a restart
	// must not hand it over again (an interrupted turn offers /retry).
	stopTyping := r.acknowledge(ctx)
	defer stopTyping()
	if problem := r.ready(ctx); problem != "" {
		return r.fail(ctx, problem)
	}

	prompt, sent, images, held, fork := r.compose(ctx)
	rec := r.record(ctx, prompt)
	req := m.turnRequest(ctx, t, r.agent, r.spec, r.th, batch, r.creds, sent, images, fork)
	client, err := r.submit(ctx, req)
	if err != nil {
		return m.finish(ctx, r.chat, rec, nil, "⚠️ Could not hand the turn to the sandbox: "+err.Error(), false)
	}
	m.releaseHeld(ctx, held)

	out := r.follow(ctx, &client, rec)
	// A turn stopped at MaxTurn has used up ctx, and wrapping up with it
	// failed silently: the turn stayed "running" in the database, and the
	// next restart told its chat it had been cut short.
	ctx, wrapUp := context.WithTimeout(m.ctx, time.Minute)
	defer wrapUp()
	r.tidy(ctx, &client, out)
	r.account(ctx, rec, out.result, prompt)
	return r.conclude(ctx, &client, rec, out, req.MaxCostUSD)
}

// turnRun is one turn on its way through runTurn's steps.
type turnRun struct {
	m     *Manager
	a     *actor
	t     *activeTurn
	batch []im.Message
	last  im.Message
	chat  chatRef
	// Set by load.
	agent *store.Agent
	log   *slog.Logger
	key   store.ThreadKey
	th    *store.Thread
	// Set by ready.
	spec   *sandbox.Spec
	creds  vault.Credentials
	wake   string
	wakeMS int
}

// load reads the agent and the conversation the batch belongs to.
func (r *turnRun) load(ctx context.Context) bool {
	agent, err := r.m.store.Agent(ctx, r.a.id)
	if err != nil {
		r.m.log.Error("turn for unknown agent", "agent", r.a.id, "err", err)
		return false
	}
	r.agent = agent
	r.log = r.m.log.With("agent", agent.ID, "turn", r.t.id)
	r.key = threadOf(r.last, agent.ID)
	r.th, err = r.m.store.Thread(ctx, r.key)
	if err != nil {
		r.log.Error("load conversation", "err", err)
		r.th = &store.Thread{ThreadKey: r.key}
	}
	return true
}

// acknowledge marks the batch taken and shows the chat and the panel that
// the agent is on it. The returned func stops the typing indicator.
func (r *turnRun) acknowledge(ctx context.Context) (stopTyping func()) {
	r.m.answered(r.batch...)
	for _, msg := range r.batch {
		chatRef{m: r.m, msg: msg}.markRead()
	}
	r.chat.react("⏳")
	stopTyping = r.chat.typing(ctx)
	r.m.hub.publish(r.a.id, UIEvent{Kind: "turn_start", TurnID: r.t.id, Input: summarizeBatch(r.batch)})
	return stopTyping
}

// fail ends a turn that could not start, saying why in the chat.
func (r *turnRun) fail(ctx context.Context, text string) bool {
	r.chat.send(text)
	r.chat.react("❌")
	r.m.hub.publish(r.a.id, UIEvent{Kind: "turn_end", TurnID: r.t.id, Status: store.TurnError, Output: text})
	if !r.chat.ok() {
		r.m.recordFailed(ctx, r.t.id, r.agent, r.batch, text)
	}
	return false
}

// ready checks the turn may run, gathers its credentials and wakes the
// sandbox, or says in a chat-ready sentence why not.
func (r *turnRun) ready(ctx context.Context) (problem string) {
	m := r.m
	if over := m.overCap(ctx, r.agent); over != "" {
		return over
	}
	creds, problem := m.vault.For(ctx, r.agent)
	if problem != "" {
		return problem
	}
	r.chat.redact = vault.NewRedactor(creds.Redact)

	spec, err := m.Spec(r.agent)
	if err != nil {
		r.log.Error("spec", "err", err)
		return "⚠️ This agent's sandbox is misconfigured: " + err.Error()
	}
	m.vault.UsePlaceholders(ctx, r.agent, spec.TrustsEgress(), &creds)
	if creds.Placeholders && r.agent.Harness == store.HarnessAgy {
		// The proxy cannot yet stand in for a Google sign-in, and handing
		// agy the real token would break the promise the setting makes.
		return "⚠️ Antigravity cannot run while *Keep them out of the sandbox* is on in Settings: it needs its Google token inside. Turn that off, or /switch this agent to claude or pi."
	}
	woke := time.Now()
	wake, err := m.rt.Wake(ctx, spec)
	if err != nil {
		r.log.Error("wake", "err", err)
		return "⚠️ Could not start the sandbox: " + err.Error()
	}
	r.spec, r.creds, r.wake, r.wakeMS = spec, creds, wake, int(time.Since(woke).Milliseconds())
	r.a.do(func(a *actor) { a.setState(sandbox.Running) })
	return ""
}

// compose builds the prompt: prompt is what was asked, as /retry and
// /sessions keep it, and sent is what the agent gets, with a note about
// turns running beside it. held are the messages it now covers.
func (r *turnRun) compose(ctx context.Context) (prompt, sent string, images []turn.Image, held []*store.HeldMessage, fork bool) {
	m := r.m
	prompt, images = m.buildPrompt(ctx, r.spec, r.batch)
	if r.last.AccountID != "" {
		held, _ = m.store.Held(ctx, r.last.AccountID, r.last.Chat)
	}
	if context := m.heldContext(ctx, r.spec, held); context != "" {
		prompt = context + "\n\n" + prompt
	}
	if r.th.SessionID == "" {
		r.th.SessionID = ids.UUID()
		m.store.SetThreadSession(ctx, r.key, r.th.SessionID)
	}
	var beside []time.Time
	r.a.call(func(a *actor) error {
		fork = a.forkNext[r.key]
		delete(a.forkNext, r.key)
		for _, o := range a.turns {
			if o != r.t && !o.started.IsZero() { // not a look before sleep
				beside = append(beside, o.started)
			}
		}
		return nil
	})
	sent = prompt
	if note := alongside(beside, m.location(ctx, r.agent)); note != "" {
		sent = note + "\n\n" + prompt
	}
	return prompt, sent, images, held, fork
}

// record stores the turn as started.
func (r *turnRun) record(ctx context.Context, prompt string) *store.Turn {
	rec := &store.Turn{
		ID: r.t.id, AgentID: r.agent.ID, AccountID: r.last.AccountID, ChatJID: r.last.Chat,
		Harness: r.agent.Harness, SessionID: r.th.SessionID, Input: clip(prompt, 4000), Prompt: prompt, Wake: r.wake, WakeMS: r.wakeMS,
	}
	if err := r.m.store.CreateTurn(ctx, rec); err != nil {
		r.log.Error("record turn", "err", err)
	}
	r.log.Info("turn started", "harness", r.agent.Harness, "wake", r.wake, "wake_ms", r.wakeMS, "messages", len(r.batch))
	return rec
}

// submit hands the turn to the guest as a spool job.
func (r *turnRun) submit(ctx context.Context, req turn.Request) (spool.Client, error) {
	m := r.m
	m.writeTasks(ctx, r.spec, r.agent)
	system := req.SystemPrompt
	r.a.do(func(a *actor) {
		if a.lastSystem == nil {
			a.lastSystem = map[store.ThreadKey]string{}
		}
		a.lastSystem[r.key] = system
	})
	stdin, _ := json.Marshal(req)
	client := r.spec.Spool()
	if err := client.Submit(spool.Job{ID: r.t.id, Argv: []string{"hermitator-guest", "turn"}, Stdin: stdin}); err != nil {
		return client, err
	}
	r.t.submitted(&client)
	if r.agent.Harness == store.HarnessClaude || r.agent.Harness == store.HarnessAgy {
		t := r.t
		steer := chatKey(r.last)
		r.a.do(func(a *actor) {
			if a.turns[t.key] == t {
				t.steerTo = steer
			}
		})
	}
	return client, nil
}

// turnOutcome is how following a turn's job ended, and what tidy needs.
type turnOutcome struct {
	exit       spool.Exit
	err        error
	died       bool
	result     *turn.Event
	filesSent  *atomic.Int32
	others     func(turnID string) bool
	stopOutbox func()
}

// follow reads the turn's events until its job ends, delivering what the
// agent sends meanwhile and keeping the chat posted.
func (r *turnRun) follow(ctx context.Context, client *spool.Client, rec *store.Turn) turnOutcome {
	m, t, chat := r.m, r.t, r.chat
	// A turn that runs on for a while gets one progress note in the chat,
	// edited in place as the work moves on: edits make no sound on the
	// phone, so the owner can glance without being nagged. Set before any
	// goroutine below takes its copy of chat.
	note := &progressNote{}
	chat.note = note
	r.chat = chat

	out := turnOutcome{filesSent: &atomic.Int32{}, others: r.a.othersLive(t.id)}
	out.stopOutbox = m.deliverDuringTurn(ctx, r.spec, r.agent, chat, out.filesSent, out.others)
	followCtx, stopFollow := context.WithCancel(ctx)
	died := m.watchSandbox(followCtx, stopFollow, r.spec)
	if chat.ok() && !chat.quiet {
		go m.keepProgressNote(followCtx, chat, t, note)
	}
	t.progress.Store(&stallState{at: time.Now()})
	go m.warnStall(followCtx, chat, &t.progress)

	events := &turnEvents{ctx: ctx, m: m, a: r.a, t: t, agent: r.agent, rec: rec, chat: chat, key: r.key}
	out.exit, out.err = client.Follow(followCtx, t.id, events.handle)
	stopFollow()
	out.died, out.result = died.Load(), events.result
	return out
}

// tidy finishes what follow started once the job has ended: messages the
// turn did not take, the outbox, the agent's requests, and the job.
func (r *turnRun) tidy(ctx context.Context, client *spool.Client, out turnOutcome) {
	m := r.m
	m.requeueUnsteered(r.a, r.t, client, r.last)
	out.stopOutbox()
	out.filesSent.Add(int32(m.deliverOutbox(ctx, r.spec, r.chat, out.others)))
	m.handleRequests(ctx, r.spec, r.agent, r.chat, out.others)
	if out.err != nil && !out.died {
		client.Cancel(r.t.id, 15*time.Second)
	} else {
		client.Remove(r.t.id)
	}
}

// account records what the turn's result says about its conversation.
func (r *turnRun) account(ctx context.Context, rec *store.Turn, result *turn.Event, prompt string) {
	m := r.m
	m.store.TouchThread(ctx, r.key)
	if result == nil || result.Type != turn.EventResult {
		return
	}
	if reviewable(r.batch) {
		m.store.CountReviewTurn(ctx, r.key)
	}
	m.accountSession(ctx, r.agent, r.th, result, prompt)
	if result.ContextTokens > 0 {
		rec.ContextTokens = result.ContextTokens
		m.store.SetThreadContext(ctx, r.key, result.ContextTokens)
	}
}

// conclude delivers the turn's reply, or says why there is none.
func (r *turnRun) conclude(ctx context.Context, client *spool.Client, rec *store.Turn, out turnOutcome, budget float64) bool {
	m, chat, result := r.m, r.chat, out.result
	switch {
	case out.died:
		return m.finish(ctx, chat, rec, nil, "⚠️ The sandbox stopped in the middle of the turn (out of memory?).", false)
	case errors.Is(out.err, context.DeadlineExceeded):
		return m.finish(ctx, chat, rec, nil, fmt.Sprintf("⚠️ The turn ran for over %s and was stopped.", m.cfg.MaxTurn), true)
	case out.err != nil:
		return m.finish(ctx, chat, rec, nil, "⚠️ Lost track of the turn: "+out.err.Error(), true)
	case r.t.wasAborted():
		rec.Status = store.TurnAborted
		return m.finish(ctx, chat, rec, result, "", true)
	case result == nil:
		detail := strings.TrimSpace(client.Stderr(r.t.id, 600))
		if detail == "" {
			detail = out.exit.String()
		}
		return m.finish(ctx, chat, rec, nil, "⚠️ The agent exited without replying: "+detail, true)
	case result.StopReason == turn.StopBudget:
		return m.finish(ctx, chat, rec, result, fmt.Sprintf("💸 Stopped partway: this turn reached the $%.2f left under your spending limit. "+
			"Raise the limit in hermitator's Settings, then send /retry to carry on.", budget), true)
	case result.StopReason == turn.StopLength || result.StopReason == turn.StopContextFull:
		return m.finish(ctx, chat, rec, result, m.cutOff(ctx, r.agent, result), true)
	case result.Type == turn.EventResult && !result.IsError && strings.TrimSpace(result.Text) == "" && out.filesSent.Load() == 0:
		// Said nothing and sent nothing: from the chat, indistinguishable
		// from a turn that failed, so it counts as one.
		rec.CostUSD = result.CostUSD
		return m.finish(ctx, chat, rec, nil, "⚠️ The agent finished without replying. Send /retry to try again.", true)
	}
	return m.finish(ctx, chat, rec, result, "", true)
}

// cutOff says why a turn ended at the model's limits rather than where
// the agent meant to stop, and what the owner can do about it.
func (m *Manager) cutOff(ctx context.Context, agent *store.Agent, result *turn.Event) string {
	if result.StopReason == turn.StopLength {
		return "✂️ The model wrote as much as it may in one answer and was cut off, so the turn ended there. " +
			"Send /retry, or ask it to carry on in smaller steps."
	}
	size := ""
	if result.ContextTokens > 0 {
		size = fmt.Sprintf(" (about %dk tokens)", (result.ContextTokens+500)/1000)
	}
	msg := "⚠️ This conversation" + size + " no longer fits the model's context window, so the model has no room left to answer, " +
		"and every message here will end the same way. Send /new to start this chat's conversation afresh; the agent's files and memory stay."
	// pi takes 128k tokens for a model whose window nobody gave it, and
	// the provider may well take more: it just read this much.
	if name, ok := catalog.CustomName(agent.PiProvider); ok {
		if p, err := m.store.Provider(ctx, agent.UserID, name); err == nil && p.ContextWindow == 0 {
			msg += " Your provider " + name + " has no context window set, so pi assumes 128k tokens. If its models take more, set it at " +
				strings.TrimSuffix(m.cfg.PublicURL, "/") + "/settings?provider=" + name + "#providers and send /retry."
		}
	}
	return msg
}

// alongside tells a turn about the others running beside it, started at
// the given times. They share its machine, files and processes, and two
// agents editing one checkout, or one resetting what the other builds
// on, undo each other's work. It says nothing of what they were asked or
// where: that may be another group's business, and the agent could
// repeat it here.
func alongside(started []time.Time, loc *time.Location) string {
	if len(started) == 0 {
		return ""
	}
	slices.SortFunc(started, time.Time.Compare)
	times := make([]string, len(started))
	for i, s := range started {
		times[i] = s.In(loc).Format("15:04")
	}
	what := "something else in another of your conversations, started at " + times[0]
	if len(started) > 1 {
		what = fmt.Sprintf("%d other things in other conversations of yours, started at %s", len(started), strings.Join(times, ", "))
	}
	return "[From hermitator: you are also working on " + what + ", on this same machine. " +
		"You share the workspace, files and running processes with that work, so files can change while you use them. " +
		"Before changing a file or a git checkout, look at its current state rather than assume it is as you left it. " +
		"Do not run git commands that would disturb other work in a checkout (checkout, switch, reset, stash, rebase, clean); " +
		"for code changes of your own, work in a separate git worktree. Do not mention the other work unless asked.]"
}

// turnChat is where a turn's replies go: the chat of its last message,
// marked for a scheduled task or background job, quiet when only
// scheduled runs asked, and quoting the message when that is unclear.
func (m *Manager) turnChat(batch []im.Message) chatRef {
	last := batch[len(batch)-1]
	chat := chatRef{m: m, msg: last}
	switch {
	case last.TaskName != "":
		chat.prefix = "⏰ *" + last.TaskName + "*\n\n"
	case last.JobName != "":
		chat.prefix = "🔔 *" + last.JobName + "*\n\n"
	}
	chat.quiet = true
	for _, msg := range batch {
		chat.quiet = chat.quiet && msg.TaskID != ""
	}
	if last.IsGroup || last.Queued {
		chat.quote = quoteOf(last)
	}
	return chat
}

// turnRequest is what the guest is asked to run.
func (m *Manager) turnRequest(ctx context.Context, t *activeTurn, agent *store.Agent, spec *sandbox.Spec, th *store.Thread, batch []im.Message,
	creds vault.Credentials, prompt string, images []turn.Image, fork bool) turn.Request {
	last := batch[len(batch)-1]
	// The agent's clock shows the owner's time, which schedules use too.
	loc := m.location(ctx, agent)
	env := map[string]string{"TZ": loc.String()}
	for k, v := range creds.Env {
		env[k] = v
	}
	for k, v := range m.turnEnv(ctx, spec, t.id, th) {
		env[k] = v
	}
	// /once overrides the agent's model and effort for this turn.
	model, effort := cmp.Or(agent.Model, creds.Model), agent.Effort
	for _, msg := range batch {
		if msg.Model != "" {
			model = msg.Model
		}
		if msg.Effort != "" {
			effort = msg.Effort
		}
	}
	return turn.Request{
		Harness:      agent.Harness,
		SessionID:    th.SessionID,
		Prompt:       prompt,
		Images:       images,
		Model:        model,
		Effort:       effort,
		Fork:         fork,
		Provider:     agent.PiProvider,
		SystemPrompt: m.agentPrompt(spec, loc, last) + credentialsNote(creds) + m.historyNote(ctx, spec, agent, last) + harnessNote(agent.Harness),
		SteerID:      t.id,
		Env:          env,
		Files:        creds.Files,
		// overCap only looks before the turn; this stops a runaway in it.
		MaxCostUSD:     m.allowance(ctx, agent),
		SessionCostUSD: th.SessionCost,
	}
}

// releaseHeld marks held messages read once the agent has them: they are
// no longer held.
func (m *Manager) releaseHeld(ctx context.Context, held []*store.HeldMessage) {
	if len(held) == 0 {
		return
	}
	ids := make([]string, len(held))
	for i, h := range held {
		ids[i] = h.ID
		chatRef{m: m, msg: im.Message{AccountID: h.AccountID, Chat: h.ChatJID, Sender: h.Sender, ID: h.MessageID}}.markRead()
	}
	m.store.Release(ctx, ids)
}

// deliverDuringTurn sends files as soon as the agent queues them, and
// answers its requests, until the returned function is called; that
// waits for the last delivery to finish.
func (m *Manager) deliverDuringTurn(ctx context.Context, spec *sandbox.Spec, agent *store.Agent, chat chatRef, filesSent *atomic.Int32, skip func(string) bool) (stop func()) {
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				filesSent.Add(int32(m.deliverOutbox(ctx, spec, chat, skip)))
				m.handleRequests(ctx, spec, agent, chat, skip)
			}
		}
	}()
	return func() { close(done); <-stopped }
}

// watchSandbox reports a sandbox that stops mid-turn, cancelling the
// follow: its job never writes an exit record then.
func (m *Manager) watchSandbox(ctx context.Context, stopFollow context.CancelFunc, spec *sandbox.Spec) *atomic.Bool {
	var died atomic.Bool
	go func() {
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if st, err := m.rt.State(ctx, spec); err == nil && st != sandbox.Running {
					died.Store(true)
					stopFollow()
					return
				}
			}
		}
	}()
	return &died
}

// warnStall tells the chat once when a turn shows no sign of progress. A
// quiet turn may be a slow build, so it only ever warns.
func (m *Manager) warnStall(ctx context.Context, chat chatRef, progress *atomic.Pointer[stallState]) {
	tick := time.NewTicker(m.cfg.StallAfter / 10)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			p := progress.Load()
			if time.Since(p.at) >= m.cfg.StallAfter {
				last := ""
				if p.doing != "" {
					last = " (last step: " + clip(p.doing, 120) + ")"
				}
				chat.send(fmt.Sprintf("⏳ No sign of progress for %s%s. It may just be slow; /stop ends the turn.", humanize(time.Since(p.at)), last))
				return
			}
		}
	}
}

// turnEvents takes in the guest's events for one turn as they arrive.
type turnEvents struct {
	ctx   context.Context
	m     *Manager
	a     *actor
	t     *activeTurn
	agent *store.Agent
	rec   *store.Turn
	chat  chatRef
	key   store.ThreadKey
	// result is the turn's result or error event, once one arrives.
	result *turn.Event
}

func (e *turnEvents) handle(line []byte) {
	var ev turn.Event
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	m, ctx := e.m, e.ctx
	ev.Text, ev.Detail = e.chat.redact.Apply(ev.Text), e.chat.redact.Apply(ev.Detail)
	doing := e.t.progress.Load().doing
	if ev.Type == turn.EventTool {
		doing = strings.TrimSpace(ev.Tool + " " + ev.Detail)
	}
	e.t.progress.Store(&stallState{at: time.Now(), doing: doing})
	if ev.Model != "" {
		e.rec.Model = ev.Model
	}
	switch ev.Type {
	case turn.EventTool:
		e.rec.Tools++
	case turn.EventFile:
		m.vault.SyncFile(ctx, e.agent.UserID, ev)
		return // never publish credentials
	case turn.EventUsage:
		m.recordUsage(ctx, e.agent, ev.Windows, e.chat)
		return
	case turn.EventReply:
		e.chat.sendAgent(ev.Text)
	case turn.EventTodos:
		todos, key := ev.Todos, e.key
		e.a.do(func(a *actor) {
			if a.plans == nil {
				a.plans = map[store.ThreadKey]plan{}
			}
			a.plans[key] = plan{todos: todos, at: time.Now()}
		})
	case turn.EventResult, turn.EventError:
		r := ev
		e.result = &r
	}
	m.hub.publish(e.agent.ID, UIEvent{Kind: "event", TurnID: e.t.id, Event: &ev})
}

// requeueUnsteered stops steering into the turn: messages from now on
// queue for the next one, and ones that reached the spool but not the
// harness join them.
func (m *Manager) requeueUnsteered(a *actor, t *activeTurn, client *spool.Client, last im.Message) {
	a.call(func(a *actor) error { t.steerTo = ""; return nil })
	t.steering.Wait()
	for _, data := range client.Unsteered(t.id) {
		var s turn.Steer
		if json.Unmarshal(data, &s) == nil && s.Text != "" {
			again := im.Message{AccountID: last.AccountID, Chat: last.Chat, ThreadAccount: last.ThreadAccount, ThreadChat: last.ThreadChat,
				Sender: last.Sender, Owner: true, Time: time.Now(), Prompt: s.Text}
			a.do(func(a *actor) { a.enqueue(again) })
		}
	}
}

// accountSession records which session the turn continued and turns the
// harness's cost figure into this turn's own cost.
//
// Claude Code reports a running total for the whole session, restored
// when a session is resumed, so the turn's cost is the increase since the
// last total. A total lower than the last one means Claude started over
// and the figure stands on its own. pi reports per turn already.
func (m *Manager) accountSession(ctx context.Context, ag *store.Agent, th *store.Thread, result *turn.Event, prompt string) {
	sid := result.SessionID
	if sid == "" {
		sid = th.SessionID
	}
	m.store.SessionTurn(ctx, th.ThreadKey, sid, ag.Harness, clip(prompt, 200))
	m.accountCost(ctx, ag, th, result, sid)
}

// accountCost turns the harness's cost figure into the run's own cost.
func (m *Manager) accountCost(ctx context.Context, ag *store.Agent, th *store.Thread, result *turn.Event, sid string) {
	if ag.Harness != store.HarnessClaude {
		if sid != th.SessionID {
			m.store.SetThreadSession(ctx, th.ThreadKey, sid)
		}
		if result.CostUSD > 0 {
			m.store.AddSessionCost(ctx, ag.ID, sid, result.CostUSD)
		}
		return
	}
	total := result.CostUSD
	if sid == th.SessionID && total >= th.SessionCost {
		result.CostUSD = total - th.SessionCost
	}
	m.store.SetThreadSessionCost(ctx, th.ThreadKey, sid, total)
	m.store.SetSessionCost(ctx, ag.ID, sid, total)
}

// finish records the outcome of a turn, then delivers it.
func (m *Manager) finish(ctx context.Context, chat chatRef, rec *store.Turn, result *turn.Event, failure string, running bool) bool {
	if result != nil {
		// What is stored and shown is as clean as what is sent.
		r := *result
		r.Text = chat.redact.Apply(r.Text)
		result = &r
	}
	var deliver func()
	switch {
	case rec.Status == store.TurnAborted:
		if result != nil {
			rec.Output, rec.CostUSD = result.Text, result.CostUSD
		}
		deliver = func() { chat.react("⏹") }
	case result != nil && result.StopReason == turn.StopBudget:
		// Stopped at the spending limit: what it spent getting there counts.
		rec.Status, rec.Output, rec.CostUSD = store.TurnError, failure, result.CostUSD
		deliver = func() { chat.send(failure); chat.react("❌") }
	case result != nil && failure != "":
		// Cut off by the model's limits: what the agent said on the way
		// still goes out, then why it went no further, since its last words
		// may promise work it will not do.
		rec.Status, rec.Output, rec.CostUSD = store.TurnError, strings.TrimSpace(result.Text+"\n\n"+failure), result.CostUSD
		deliver = func() {
			if strings.TrimSpace(result.Text) != "" {
				chat.sendAgent(result.Text)
			}
			chat.send(failure)
			chat.react("❌")
		}
	case failure != "":
		rec.Status, rec.Output = store.TurnError, failure
		deliver = func() { chat.send(failure); chat.react("❌") }
	case result.Type == turn.EventError || result.IsError:
		rec.Status, rec.Output, rec.CostUSD = store.TurnError, result.Text, result.CostUSD
		deliver = func() { chat.sendAgent("⚠️ " + result.Text); chat.react("❌") }
	default:
		rec.Status, rec.Output, rec.CostUSD = store.TurnOK, result.Text, result.CostUSD
		deliver = func() {
			if chat.quiet && strings.Trim(result.Text, " \t\n.*`") == noReply {
				return // a scheduled run with nothing to report
			}
			// No text is fine when the agent's answer was the files it sent.
			if strings.TrimSpace(result.Text) != "" {
				chat.sendAgent(result.Text)
			}
			chat.react("✅")
		}
	}
	if !rec.StartedAt.IsZero() && chat.quote == nil && time.Since(rec.StartedAt) >= quoteAfter {
		chat.quote = quoteOf(chat.msg)
	}
	if chat.note != nil {
		chat.note.finish(chat, rec)
	}
	if !rec.StartedAt.IsZero() {
		m.store.FinishTurn(ctx, rec)
		defer m.capWarning(ctx, chat, rec)
		m.store.TouchAgent(ctx, rec.AgentID)
		m.hub.publish(rec.AgentID, UIEvent{Kind: "turn_end", TurnID: rec.ID, Status: rec.Status, Output: clip(rec.Output, 4000)})
		m.log.Info("turn finished", "agent", rec.AgentID, "turn", rec.ID, "status", rec.Status, "tools", rec.Tools,
			"duration", rec.Duration().Round(time.Millisecond).String(), "cost_usd", rec.CostUSD)
	}
	deliver()
	return running
}

// summarizeBatch is a short description of what arrived, for the UI.
func summarizeBatch(batch []im.Message) string {
	var parts []string
	for _, msg := range batch {
		if msg.Media != nil {
			parts = append(parts, "["+msg.Media.Kind+"]")
		}
		if t := strings.TrimSpace(msg.Text); t != "" {
			parts = append(parts, t)
		}
	}
	return clip(strings.Join(parts, "\n"), 4000)
}

// buildPrompt turns a batch of chat messages into one prompt, saving any
// attachments into the sandbox's inbox.
func (m *Manager) buildPrompt(ctx context.Context, spec *sandbox.Spec, batch []im.Message) (string, []turn.Image) {
	// Messages are labelled with their sender whenever there is anyone but
	// the owner to tell apart. That also means nobody else's message can
	// start with a slash and be taken as a harness command.
	senders := map[string]bool{}
	labelled := batch[len(batch)-1].IsGroup
	for _, msg := range batch {
		senders[msg.Sender] = true
		labelled = labelled || !msg.Owner
	}
	labelled = labelled || len(senders) > 1
	var parts []string
	var images []turn.Image
	for i, msg := range batch {
		if msg.Prompt != "" {
			parts = append(parts, msg.Prompt)
			continue
		}
		var lines []string
		if msg.Media != nil {
			note, img := m.saveMedia(ctx, spec, msg, i)
			if msg.Media.Quoted {
				note = "[From the message replied to:] " + note
			}
			lines = append(lines, note)
			if img != nil {
				images = append(images, *img)
			}
		}
		if t := strings.TrimSpace(msg.Text); t != "" {
			lines = append(lines, t)
		}
		if len(lines) == 0 {
			continue
		}
		body := strings.Join(lines, "\n")
		// A message that waited, behind an outage or a long turn, is
		// never dropped; the agent is told how old it is and judges
		// whether it still wants doing.
		if !msg.Time.IsZero() && time.Since(msg.Time) >= waitedFor {
			body = "[Sent " + ago(msg.Time) + " ago] " + body
		}
		if labelled {
			name := msg.SenderName
			if name == "" {
				name = "someone"
			}
			body = "[" + name + "] " + body
		}
		parts = append(parts, body)
	}
	return strings.Join(parts, "\n\n"), images
}

func (m *Manager) saveMedia(ctx context.Context, spec *sandbox.Spec, msg im.Message, seq int) (string, *turn.Image) {
	md := msg.Media
	data, err := md.Fetch(ctx)
	if err != nil {
		return fmt.Sprintf("[The user sent a %s that could not be downloaded: %v]", md.Kind, err), nil
	}
	ts := msg.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	name := media.FileName(md.FileName, md.MIME, ts, seq)
	if err := spec.WriteShared(path.Join(turn.InboxDir, name), data); err != nil {
		return fmt.Sprintf("[The user sent a %s that could not be saved: %v]", md.Kind, err), nil
	}
	guest := path.Join(m.rt.GuestShared(spec), turn.InboxDir, name)
	size := media.HumanSize(int64(len(data)))

	switch {
	case md.Kind == "image" && media.InlineImage(md.MIME):
		return "[Image attached, also saved at " + guest + "]", &turn.Image{Path: path.Join(turn.InboxDir, name), MIME: md.MIME}
	case md.Kind == "audio" && m.stt != nil && m.stt.Available():
		// A note the user dictated and a recording they forwarded read
		// differently: the first speaks to the agent, the second is material.
		what := "Audio file"
		if md.Voice {
			what = "Voice note"
		}
		text, err := m.transcribe(ctx, spec.ID, data, name)
		if err != nil {
			m.log.Warn("transcription failed", "err", err)
			return fmt.Sprintf("[%s saved at %s (%s); transcription failed]", what, guest, size), nil
		}
		return fmt.Sprintf("[%s, transcribed: %q. Audio saved at %s]", what, text, guest), nil
	case md.Kind == "audio":
		return fmt.Sprintf("[Audio saved at %s (%s, %s)]", guest, md.MIME, size), nil
	default:
		return fmt.Sprintf("[File saved at %s (%s, %s)]", guest, md.MIME, size), nil
	}
}

// transcribe works on a private copy: the copy in the inbox belongs to the
// agent, which could swap it for something else.
func (m *Manager) transcribe(ctx context.Context, agentID string, data []byte, name string) (string, error) {
	f, err := os.CreateTemp("", "hermitator-audio-*"+filepath.Ext(name))
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	vocabulary := ""
	if ag, err := m.store.Agent(ctx, agentID); err == nil {
		vocabulary = ag.Vocabulary
	}
	return m.stt.Transcribe(ctx, f.Name(), vocabulary)
}

// maxOutboxFile is the largest file an agent can send.
const maxOutboxFile = 100 << 20

func readShared(spec *sandbox.Spec, name string) ([]byte, error) {
	root, err := spec.Shared()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return readRegular(root, name)
}

// deliverOutbox sends every file the agent has queued.
// deliverOutbox sends what is queued in the outbox, except what skip
// (if set) says belongs to another running turn: that turn sends its
// own, to its own chat.
func (m *Manager) deliverOutbox(ctx context.Context, spec *sandbox.Spec, chat chatRef, skip func(turnID string) bool) (sentFiles int) {
	return m.deliverQueued(ctx, spec, chat, "", skip)
}

// deliverQueued sends what is queued in the outbox; with only set, just
// what was queued under that turn ID.
func (m *Manager) deliverQueued(ctx context.Context, spec *sandbox.Spec, chat chatRef, only string, skip func(turnID string) bool) (sentFiles int) {
	// A turn and the background tick may both look; only one at a time
	// may, or a file could go out twice.
	a := m.actor(spec.ID)
	a.outbox.Lock()
	defer a.outbox.Unlock()
	root, err := spec.Shared()
	if err != nil {
		return 0
	}
	defer root.Close()
	dir, err := root.Open(turn.OutboxDir)
	if err != nil {
		return 0
	}
	names, _ := dir.Readdirnames(-1)
	dir.Close()
	root.MkdirAll(turn.OutboxDir+"/sent", 0o755)
	in := func(n string) string { return turn.OutboxDir + "/" + n }
	sent := func(n string) string { return turn.OutboxDir + "/sent/" + n }
	for _, name := range names {
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".meta.json") {
			continue
		}
		var meta turn.OutboxMeta
		raw, err := root.ReadFile(in(name))
		if err == nil {
			err = json.Unmarshal(raw, &meta)
		}
		if only != "" && (err != nil || meta.Turn != only) {
			continue
		}
		if skip != nil && err == nil && skip(meta.Turn) {
			continue
		}
		chat := m.originChat(ctx, spec.ID, meta.Turn, chat)
		if err == nil && meta.File == "" && strings.TrimSpace(meta.Voice) != "" {
			m.speak(ctx, chat, clip(meta.Voice, maxMessage))
			sentFiles++
			root.Rename(in(name), sent(name))
			continue
		}
		if err == nil && meta.File == "" && strings.TrimSpace(meta.Text) != "" {
			chat.sendAgent(clip(meta.Text, maxMessage))
			sentFiles++
			root.Rename(in(name), sent(name))
			continue
		}
		file := filepath.Base(meta.File)
		if err != nil || meta.File == "" || file == "." || file == "/" {
			root.Rename(in(name), sent(name))
			continue
		}
		data, err := readRegular(root, in(file))
		if err == nil {
			err = chat.sendFile(displayName(file), data, chat.redact.Apply(meta.Caption))
		}
		if err != nil {
			m.log.Warn("send outbox file", "agent", spec.ID, "file", file, "err", err)
			chat.send(fmt.Sprintf("⚠️ Could not send %s: %v", displayName(file), err))
		} else {
			sentFiles++
		}
		root.Rename(in(file), sent(file))
		root.Rename(in(name), sent(name))
		m.hub.publish(spec.ID, UIEvent{Kind: "event", Event: &turn.Event{Type: "sent", Text: file}})
	}
	return sentFiles
}

// speak sends text as a voice note, or as text when it cannot be spoken:
// a reply the user cannot hear is still better than none.
func (m *Manager) speak(ctx context.Context, chat chatRef, text string) {
	text = chat.redact.Apply(strings.TrimSpace(text))
	if m.canSpeak() {
		data, err := m.tts.Speak(ctx, text)
		if err == nil {
			err = chat.sendFile("voice.ogg", data, "")
		}
		if err == nil {
			if chat.ok() {
				m.recordHistory(chat.msg.AccountID, chat.msg.Chat, "you (the agent)", "[voice note] "+text, time.Now())
			}
			return
		}
		m.log.Warn("voice reply; sending it as text", "err", err)
	}
	chat.sendAgent(text)
}

// originChat is the chat of the turn that something in the sandbox came
// from, directly or through a background job that turn started, so
// output reaches the chat that asked for it rather than whichever spoke
// last. The turn ID comes from the sandbox, so it only counts for one of
// this agent's turns in a chat still linked to it; otherwise, or for a
// turn from the web console, it is def.
func (m *Manager) originChat(ctx context.Context, agentID, turnID string, def chatRef) chatRef {
	if turnID == "" {
		return def
	}
	rec, err := m.store.Turn(ctx, turnID)
	if err != nil || rec.AgentID != agentID || rec.AccountID == "" ||
		(rec.AccountID == def.msg.AccountID && rec.ChatJID == def.msg.Chat) {
		return def
	}
	route, err := m.store.Route(ctx, rec.AccountID, rec.ChatJID)
	if err != nil || route.AgentID != agentID {
		return def
	}
	return chatRef{m: m, msg: im.Message{AccountID: rec.AccountID, Chat: rec.ChatJID}, redact: def.redact}
}

// readRegular reads a regular file of at most maxOutboxFile bytes.
func readRegular(root *os.Root, name string) ([]byte, error) {
	// Non-blocking, so a FIFO the agent put there cannot stall the open;
	// the check below then refuses it.
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	if fi.Size() > maxOutboxFile {
		return nil, fmt.Errorf("it is %d MB; the limit is %d MB", fi.Size()>>20, maxOutboxFile>>20)
	}
	return io.ReadAll(io.LimitReader(f, maxOutboxFile))
}

// chatRef is where a turn's output goes. Turns started from the web UI
// have no chat; their output is only shown there.
type chatRef struct {
	m   *Manager
	msg im.Message
	// prefix starts the agent's messages: a scheduled task's name.
	prefix string
	// quiet allows a reply of NO_REPLY, which sends nothing: the turn
	// answers scheduled runs and nobody else.
	quiet bool
	// redact keeps secret values out of what the agent sends.
	redact vault.Redactor
	// quote, when set, is the message the next text sent attaches to.
	quote *im.Quote
	// note is the turn's progress message, if it has one yet.
	note *progressNote
}

// progressRenew is how old a progress note may get before a fresh one
// is sent: WhatsApp only lets a message be edited for so long.
const progressRenew = 15 * time.Minute

// progressNote is the one message in the chat that says how a long turn
// is going.
type progressNote struct {
	mu   sync.Mutex
	id   string
	at   time.Time
	last string
}

// keepProgressNote sends the turn's progress note once the turn has run
// for ProgressAfter, then edits it whenever its step or its age changes.
func (m *Manager) keepProgressNote(ctx context.Context, chat chatRef, t *activeTurn, note *progressNote) {
	tick := time.NewTicker(m.cfg.ProgressEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		elapsed := time.Since(t.started)
		if elapsed < m.cfg.ProgressAfter {
			continue
		}
		text := "🔧 Working for " + humanize(elapsed)
		if p := t.progress.Load(); p != nil && p.doing != "" {
			text += ": " + clip(p.doing, 120)
		}
		note.update(chat, text)
	}
}

// update sends the note, or edits it, so that it says text.
func (n *progressNote) update(chat chatRef, text string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if text == n.last {
		return
	}
	ctx := chat.m.ctx
	if n.id != "" && time.Since(n.at) < progressRenew {
		if err := chat.m.msgr.Edit(ctx, chat.msg.AccountID, chat.msg.Chat, n.id, text); err != nil {
			chat.m.log.Debug("edit progress note", "err", err)
			return
		}
		n.last = text
		return
	}
	id, err := chat.m.msgr.SendNote(ctx, chat.msg.AccountID, chat.msg.Chat, text)
	if err != nil || id == "" {
		chat.m.log.Debug("send progress note", "err", err)
		return
	}
	n.id, n.at, n.last = id, time.Now(), text
}

// finish turns the note into a one-line record of how the turn ended,
// if there is a note; the reaction on the message says the rest.
func (n *progressNote) finish(chat chatRef, rec *store.Turn) {
	n.mu.Lock()
	has := n.id != ""
	n.mu.Unlock()
	if !has {
		return
	}
	took := humanize(rec.Duration())
	steps := fmt.Sprintf("%d steps", rec.Tools)
	if rec.Tools == 1 {
		steps = "1 step"
	}
	var text string
	switch rec.Status {
	case store.TurnOK:
		text = "✅ Done in " + took + ", " + steps
	case store.TurnAborted:
		text = "⏹ Stopped after " + took + ", " + steps
	default:
		text = "❌ Failed after " + took + ", " + steps
	}
	n.update(chat, text)
}

// quoteOf is the quote for a reply to msg, or nil for a message that
// cannot be quoted (one from a scheduled task, or the web console).
func quoteOf(msg im.Message) *im.Quote {
	if msg.ID == "" || msg.AccountID == "" {
		return nil
	}
	text := strings.TrimSpace(msg.Text)
	if msg.Media != nil && text == "" {
		text = "[" + msg.Media.Kind + "]"
	}
	return &im.Quote{MessageID: msg.ID, Sender: msg.Sender, Text: clip(text, 200)}
}

func (c chatRef) ok() bool { return c.msg.AccountID != "" && c.msg.Chat != "" }

// send delivers a message hermitator wrote, already in WhatsApp format.
func (c chatRef) send(text string) { c.deliver(text) }

// deliver sends text and returns the IDs of the messages it went out as.
func (c chatRef) deliver(text string) (sent []string) {
	if !c.ok() || strings.TrimSpace(text) == "" {
		return nil
	}
	parts := wamd.Split(text, maxMessage)
	ids, err := c.m.store.QueueSends(c.m.ctx, c.msg.AccountID, c.msg.Chat, parts, time.Now().Add(sendingFor))
	if err != nil {
		c.m.log.Warn("record a text before sending it", "err", err)
		ids = nil
	}
	for i, part := range parts {
		var id string
		var err error
		if q := c.quote; q != nil && i == 0 {
			id, err = c.m.msgr.SendReply(c.m.ctx, c.msg.AccountID, c.msg.Chat, part, *q)
		} else {
			id, err = c.m.msgr.SendText(c.m.ctx, c.msg.AccountID, c.msg.Chat, part)
		}
		if err != nil {
			c.m.log.Warn("send reply; will try again", "chat", c.msg.Chat, "err", err)
			if ids != nil {
				for _, id := range ids[i:] {
					c.m.store.SendFailed(c.m.ctx, id, time.Now().Add(c.m.cfg.ResendInterval))
				}
			}
			return sent
		}
		sent = append(sent, id)
		if ids != nil {
			c.m.store.DeleteSend(c.m.ctx, ids[i])
		}
	}
	return sent
}

// sendAgent delivers the agent's Markdown, converted for WhatsApp.
func (c chatRef) sendAgent(text string) {
	text = c.redact.Apply(text)
	c.sendMarkdown(c.prefix+wamd.Format(text), text)
	if c.ok() {
		c.m.recordHistory(c.msg.AccountID, c.msg.Chat, "you (the agent)", text, time.Now())
	}
}

// sendMarkdown sends text and remembers the Markdown it came from, for
// /md to render.
func (c chatRef) sendMarkdown(text, md string) {
	if ids := c.deliver(text); len(ids) > 0 {
		c.m.replies.add(c.msg.AccountID+"\x00"+c.msg.Chat, md, ids)
	}
}

func (c chatRef) sendFile(name string, data []byte, caption string) error {
	if !c.ok() {
		return nil
	}
	return c.m.msgr.SendFile(c.m.ctx, c.msg.AccountID, c.msg.Chat, name, data, caption)
}

func (c chatRef) react(emoji string) {
	if !c.ok() || c.msg.ID == "" {
		return
	}
	if err := c.m.msgr.React(c.m.ctx, c.msg.AccountID, c.msg.Chat, c.msg.Sender, c.msg.ID, emoji); err != nil {
		c.m.log.Debug("react", "err", err)
	}
}

func (c chatRef) markRead() {
	if c.ok() && c.msg.ID != "" && !c.msg.FromMe {
		c.m.msgr.MarkRead(c.m.ctx, c.msg.AccountID, c.msg.Chat, c.msg.Sender, c.msg.ID)
	}
}

// typing shows the typing indicator until the returned func is called.
func (c chatRef) typing(ctx context.Context) func() {
	if !c.ok() {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		tick := time.NewTicker(8 * time.Second)
		defer tick.Stop()
		for {
			c.m.msgr.Typing(ctx, c.msg.AccountID, c.msg.Chat, true)
			select {
			case <-done:
				c.m.msgr.Typing(c.m.ctx, c.msg.AccountID, c.msg.Chat, false)
				return
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	var once bool
	return func() {
		if !once {
			once = true
			close(done)
		}
	}
}

// displayName strips the timestamp whatsapp-send prefixes to file names.
func displayName(file string) string {
	if stamp, rest, ok := strings.Cut(file, "-"); ok && rest != "" && strings.Trim(stamp, "0123456789") == "" {
		return rest
	}
	return file
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// tellInterrupted tells each chat whose turn a restart cut short, once
// WhatsApp is back: until then sends fail, so it tries for a few minutes.
func (m *Manager) tellInterrupted(turns []*store.Turn) {
	const text = "⚠️ hermitator restarted while working on your last message, so it stopped partway. Send /retry to run it again."
	pending := map[[2]string]bool{}
	for _, t := range turns {
		if t.AccountID != "" && t.ChatJID != "" {
			pending[[2]string{t.AccountID, t.ChatJID}] = true
		}
	}
	for try := 0; try < 12 && len(pending) > 0; try++ {
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(m.cfg.RetryNoticeDelay):
		}
		for chat := range pending {
			if _, err := m.msgr.SendText(m.ctx, chat[0], chat[1], text); err == nil {
				delete(pending, chat)
			}
		}
	}
}

// retry runs the last turn in this chat again, if it did not succeed; it
// reports whether it queued one.
func (m *Manager) retry(ctx context.Context, agentID string, msg im.Message, reply func(string)) bool {
	last, err := m.store.LastChatTurn(ctx, agentID, msg.AccountID, msg.Chat)
	switch {
	case errors.Is(err, store.ErrNotFound):
		reply("There is nothing to retry in this chat yet.")
		return false
	case err != nil:
		reply("⚠️ Could not look up the last message: " + err.Error())
		return false
	case last.Status == store.TurnRunning:
		reply("It is still working on that one.")
		return false
	case last.Status == store.TurnOK:
		reply("The last message here went through, so there is nothing to retry.")
		return false
	case last.Prompt == "":
		reply("That message is from before hermitator kept enough to retry it. Please send it again.")
		return false
	}
	why := "failed"
	switch last.Status {
	case store.TurnInterrupted:
		why = "was cut short by a restart"
	case store.TurnAborted:
		why = "was stopped"
	}
	again := msg
	again.Text, again.Media = "", nil
	again.Prompt = "(The user asked to retry this message; the previous attempt " + why +
		". Check what was already done before repeating any step.)\n\n" + last.Prompt
	m.actor(agentID).do(func(a *actor) { a.enqueue(again) })
	return true
}

// steer passes a message to the running turn: the harness reads it from
// the spool and takes it in as it works.
func (m *Manager) steer(agentID string, t *activeTurn, seq int, msg im.Message) {
	ctx := m.ctx
	ag, err := m.store.Agent(ctx, agentID)
	if err != nil {
		return
	}
	spec, err := m.Spec(ag)
	if err != nil {
		return
	}
	chat := chatRef{m: m, msg: msg}
	chat.markRead()
	text, _ := m.buildPrompt(ctx, spec, []im.Message{msg})
	if text == "" {
		return
	}
	text = "[Sent while you were working on the above:]\n" + text
	data, _ := json.Marshal(turn.Steer{Text: text})
	if err := spec.Spool().Steer(t.id, seq, data); err != nil {
		m.log.Warn("steer", "agent", agentID, "err", err)
		return
	}
	chat.react("👀")
	m.answered(msg)
	m.hub.publish(agentID, UIEvent{Kind: "steer", TurnID: t.id, Input: summarizeBatch([]im.Message{msg})})
}

// answered marks chat messages as taken by a turn, so a restart does not
// hand them over again.
func (m *Manager) answered(msgs ...im.Message) {
	for _, msg := range msgs {
		if msg.AccountID != "" && msg.ID != "" {
			m.store.InboundDone(m.ctx, msg.AccountID, msg.ID)
		}
	}
}

// credentialsNote tells the agent about the secrets and accounts it has.
func credentialsNote(c vault.Credentials) string {
	var b strings.Builder
	if len(c.Names) > 0 {
		fmt.Fprintf(&b, "\n- The owner has given you these secrets as environment variables: %s. Use them by name in commands; never print their values or send them anywhere they are not meant for. hermitator removes them from your replies.", strings.Join(c.Names, ", "))
	}
	if c.GitHub != "" {
		fmt.Fprintf(&b, "\n- git and gh can reach GitHub as %s: GH_TOKEN is set, and git over https uses it.", c.GitHub)
	}
	if c.Env["GIT_AUTHOR_NAME"] != "" {
		fmt.Fprintf(&b, "\n- Your commits are authored as %s <%s>.", c.Env["GIT_AUTHOR_NAME"], c.Env["GIT_AUTHOR_EMAIL"])
	}
	return b.String()
}

// harnessNote is what one harness needs to be told that the others do
// not. Antigravity ends every process a command started in the
// background as soon as that command returns, unless it was handed to
// the machine's init first, which a subshell does; and its own
// scheduler cannot run while the machine sleeps.
func harnessNote(harness string) string {
	if harness != store.HarnessAgy {
		return ""
	}
	return "\n- Here, a command you run ends any process it left running in the background when it returns, nohup or not. To leave something running past the command (a dev server, a watcher, hermitator-guest notify or hold), start it detached in a subshell, exactly like this: (setsid nohup CMD > /tmp/job.log 2>&1 < /dev/null &). Use that form wherever these instructions say nohup ... &." +
		"\n- For anything later, use hermitator-guest schedule, never your own /schedule or timers: those stop while this machine sleeps." +
		"\n- Add MCP servers with agy mcp add."
}

// stallState is when a turn last showed progress, and what it was doing.
type stallState struct {
	at    time.Time
	doing string
}

// historyNote points the agent at its earlier conversations and, where
// the chat keeps one, at its history file.
func (m *Manager) historyNote(ctx context.Context, spec *sandbox.Spec, ag *store.Agent, last im.Message) string {
	var b strings.Builder
	b.WriteString("\n- A long conversation is summarised before you sleep, and the summary keeps little of what tools showed you. When you learn something that will matter later (a cause found, a value, where something lives), say it in a few words in your reply.")
	b.WriteString("\n- Each chat you are in has a conversation of its own; this one is with this chat only. Files on this machine, and your memory file, are shared by all of them.")
	switch ag.Harness {
	case store.HarnessClaude:
		b.WriteString("\n- Full transcripts of your conversations, including what was summarised and what came before a /new, are in ~/.claude/projects/ (one .jsonl per conversation).")
	case store.HarnessPi:
		b.WriteString("\n- Full transcripts of your conversations, including what was summarised and what came before a /new, are in ~/.pi/agent/sessions/.")
	case store.HarnessAgy:
		b.WriteString("\n- Full transcripts of your conversations, including what was summarised and what came before a /new, are SQLite databases in ~/.gemini/antigravity-cli/conversations/.")
	}
	if m.newGuest(spec) {
		b.WriteString(" When someone refers to something from before, or you need a detail a summary dropped, look it up before guessing: hermitator-guest recall WORDS lists the newest messages containing all of WORDS in this chat's conversations and history file, and hermitator-guest recall --show REF reads the messages around one. recall --all searches your other chats too; other people may be in those, so do that only when the owner asks.")
	} else {
		b.WriteString(" Search them when someone refers to something from before.")
	}
	if key := threadOf(last, ag.ID); key.AccountID != "" {
		if route, err := m.store.Route(ctx, key.AccountID, key.ChatJID); err == nil && route.History {
			fmt.Fprintf(&b, "\n- Everything said in this chat since its history was turned on, other people's messages included, is in %s; hermitator-guest recall searches it too.",
				path.Join(m.rt.GuestShared(spec), historyFile(route)))
		}
	}
	return b.String()
}

// turnEnv tells guest commands which turn and conversation they run in,
// background jobs included: whatsapp-send and requests report to the chat
// whose turn started them, and recall searches that chat's conversations
// unless asked for all.
func (m *Manager) turnEnv(ctx context.Context, spec *sandbox.Spec, turnID string, th *store.Thread) map[string]string {
	sessions := []string{th.SessionID}
	if list, err := m.store.Sessions(ctx, th.ThreadKey, 200); err == nil {
		for _, c := range list {
			if c.SessionID != th.SessionID {
				sessions = append(sessions, c.SessionID)
			}
		}
	}
	env := map[string]string{turn.EnvTurn: turnID, turn.EnvSessions: strings.Join(sessions, ",")}
	if th.AccountID != "" {
		if route, err := m.store.Route(ctx, th.AccountID, th.ChatJID); err == nil {
			env[turn.EnvHistory] = path.Join(m.rt.GuestShared(spec), historyFile(route))
		}
	}
	return env
}

// newGuest reports whether the sandbox runs the current guest bundle, with
// every command the prompt may mention, or one it booted with earlier.
func (m *Manager) newGuest(spec *sandbox.Spec) bool {
	booted := spec.BootedTools()
	return booted == "" || booted == m.cfg.Tools
}

// recordFailed records a turn that could not run and had no chat to say
// so in, so one nobody was watching (from the web console, or a new
// agent's setup) still shows on the agent's page why it did not run.
func (m *Manager) recordFailed(ctx context.Context, id string, agent *store.Agent, batch []im.Message, why string) {
	var input []string
	for _, msg := range batch {
		input = append(input, msg.Text)
	}
	prompt := strings.Join(input, "\n")
	rec := &store.Turn{ID: id, AgentID: agent.ID, Harness: agent.Harness, Input: clip(prompt, 4000), Prompt: prompt}
	if m.store.CreateTurn(ctx, rec) == nil {
		rec.Status, rec.Output = store.TurnError, why
		m.store.FinishTurn(ctx, rec)
	}
}
