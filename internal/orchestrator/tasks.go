package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/rahimnathwani/hermitator/internal/ids"
	"github.com/rahimnathwani/hermitator/internal/im"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/schedule"
	"github.com/rahimnathwani/hermitator/internal/spool"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/turn"
	"github.com/rahimnathwani/hermitator/internal/vault"
)

// Scheduled tasks. The host keeps the timetable, so an agent with tasks
// still sleeps, and uses no memory, until one is due. A task runs as a
// message to the agent in the chat it was set up from, in the agent's
// usual conversation, and the reply is headed with the task's name.

const (
	// minTaskGap is the shortest time between runs of one task: anything
	// more frequent would keep the agent awake for good.
	minTaskGap    = 5 * time.Minute
	maxTaskAhead  = 366 * 24 * time.Hour
	schedulerTick = 20 * time.Second
	// lateAfter is how far past its time a run is called late.
	lateAfter = 2 * time.Minute
)

// noReply is what a scheduled run answers when there is nothing to say;
// hermitator then sends nothing.
const noReply = "NO_REPLY"

func (m *Manager) scheduler() {
	tick := time.NewTicker(schedulerTick)
	defer tick.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case now := <-tick.C:
			m.runDueTasks(now)
		}
	}
}

// runDueTasks starts every task whose time has come. A task missed while
// hermitator was down runs once when it is back.
func (m *Manager) runDueTasks(now time.Time) {
	due, err := m.store.DueTasks(m.ctx, now)
	if err != nil {
		m.log.Error("due tasks", "err", err)
		return
	}
	for _, t := range due {
		ag, err := m.store.Agent(m.ctx, t.AgentID)
		if err != nil {
			continue
		}
		loc := m.location(m.ctx, ag)
		var next time.Time
		if t.Cron != "" {
			if c, err := schedule.Parse(t.Cron); err == nil {
				next = c.Next(now, loc)
			}
		}
		m.store.TaskRan(m.ctx, t.ID, now, next)
		if !m.stillLinked(m.ctx, t) {
			m.store.SetTaskPaused(m.ctx, t.ID, true, time.Time{})
			m.log.Warn("paused a task whose chat is no longer linked", "agent", t.AgentID, "task", t.ID)
			continue
		}
		m.startTask(ag, t, now, loc, false)
		if spec, err := m.Spec(ag); err == nil {
			m.writeTasks(m.ctx, spec, ag)
		}
	}
}

// startTask runs a task now: its check if it has one, then its turn.
// Manual is for /tasks run, outside its schedule.
func (m *Manager) startTask(ag *store.Agent, t *store.Task, now time.Time, loc *time.Location, manual bool) {
	by := "the owner"
	if t.CreatedBy == store.TaskByAgent {
		by = "you"
	}
	when := "once"
	if t.Cron != "" {
		when = "on the schedule " + t.Cron
	}
	if manual {
		when = "now, because the owner asked for a run outside its schedule"
	} else if late := now.Sub(t.NextRun); late > lateAfter {
		// Most likely hermitator was down; a check of "the last hour",
		// say, should know.
		when += fmt.Sprintf(", %s late: it was due at %s", humanize(late), t.NextRun.In(loc).Format("Mon 15:04"))
	}
	msg := im.Message{
		AccountID: t.AccountID, Chat: t.ChatJID, Owner: true, Time: now, TaskName: t.Name, TaskID: t.ID,
		Prompt: fmt.Sprintf("[Scheduled task %q, set up by %s on %s, running %s. Do what it asks; your reply goes to this chat. "+
			"If this time there is nothing worth telling the owner, reply with just %s and nothing is sent.]\n\n%s",
			t.Name, by, t.CreatedAt.In(loc).Format("2 Jan 2006"), when, noReply, t.Prompt),
	}
	m.log.Info("running scheduled task", "agent", t.AgentID, "task", t.ID)
	if t.Check != "" {
		m.bg.Add(1)
		go func() {
			defer m.bg.Done()
			m.runCheck(ag, t, msg)
		}()
	} else {
		m.queueRun(t.AgentID, msg)
	}
}

// queueRun queues a scheduled run for its agent's next turn.
func (m *Manager) queueRun(agentID string, msg im.Message) {
	m.actor(agentID).do(func(a *actor) {
		// A run still waiting, or still going, makes another pointless:
		// a long turn would otherwise come out to a pile of them.
		if a.hasTask(msg.TaskID) {
			m.log.Info("skipped a scheduled run; the last one has not finished", "agent", a.id, "task", msg.TaskID)
			return
		}
		a.enqueue(msg)
	})
}

// checkTimeout bounds a task's check.
const checkTimeout = 2 * time.Minute

// runCheck runs a task's check, and its turn only if the check printed
// something. The check wakes the sandbox, but no model: a watcher that
// finds nothing costs a restore and a few seconds of memory. A failing
// check is reported once, until it works again.
func (m *Manager) runCheck(ag *store.Agent, t *store.Task, msg im.Message) {
	m.mu.Lock()
	busy := m.checking[t.ID]
	m.checking[t.ID] = true
	m.mu.Unlock()
	if busy {
		return
	}
	defer func() {
		m.mu.Lock()
		delete(m.checking, t.ID)
		m.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(m.ctx, checkTimeout)
	defer cancel()
	res, red, err := m.check(ctx, ag, t.Check)
	if err == nil && res.Exit != 0 {
		detail := strings.TrimSpace(res.Stderr + "\n" + res.Stdout)
		err = fmt.Errorf("exit code %d: %s", res.Exit, clip(detail, 500))
	}
	if err != nil {
		m.log.Warn("task check failed", "agent", ag.ID, "task", t.ID, "err", err)
		if !t.CheckFailing {
			chat := chatRef{m: m, msg: im.Message{AccountID: t.AccountID, Chat: t.ChatJID}, redact: red}
			chat.send(fmt.Sprintf("⚠️ The check for scheduled task *%s* failed, so it did not run: %s\n\nIt is tried again at the next time; you will hear once it works. /tasks lists it.",
				t.Name, red.Apply(err.Error())))
			m.store.SetTaskCheckFailing(ctx, t.ID, true)
		}
		return
	}
	if t.CheckFailing {
		m.store.SetTaskCheckFailing(ctx, t.ID, false)
		chatRef{m: m, msg: im.Message{AccountID: t.AccountID, Chat: t.ChatJID}}.send("✅ The check for scheduled task *" + t.Name + "* works again.")
	}
	out := strings.TrimSpace(res.Stdout)
	if out == "" {
		return
	}
	msg.Prompt += "\n\nIts check (" + t.Check + ") printed:\n```\n" + out + "\n```"
	m.queueRun(ag.ID, msg)
}

// check runs a task's check command in the agent's sandbox, with the
// owner's secrets and GitHub token but no model credentials.
func (m *Manager) check(ctx context.Context, ag *store.Agent, command string) (*turn.CheckResult, vault.Redactor, error) {
	release, err := m.holdAwake(ctx, ag.ID, false)
	if err != nil {
		return nil, vault.Redactor{}, err
	}
	defer release()
	spec, err := m.Spec(ag)
	if err != nil {
		return nil, vault.Redactor{}, err
	}
	creds := vault.Credentials{Env: map[string]string{}}
	m.vault.Extra(ctx, ag, &creds)
	m.vault.UsePlaceholders(ctx, ag, spec.TrustsEgress(), &creds)
	red := vault.NewRedactor(creds.Redact)
	env := map[string]string{"TZ": m.location(ctx, ag).String()}
	for k, v := range creds.Env {
		env[k] = v
	}
	stdin, _ := json.Marshal(turn.CheckRequest{Command: command, Env: env})
	out, exit, err := spec.Spool().Run(ctx, spool.Job{ID: "check-" + ids.New(), Argv: []string{"hermitator-guest", "check"}, Stdin: stdin})
	if err != nil {
		return nil, red, err
	}
	var res turn.CheckResult
	if json.Unmarshal(out, &res) != nil {
		return nil, red, fmt.Errorf("it ended without a result (%s)", exit)
	}
	return &res, red, nil
}

// stillLinked reports whether the task's chat still reaches its agent.
func (m *Manager) stillLinked(ctx context.Context, t *store.Task) bool {
	if route, err := m.store.Route(ctx, t.AccountID, t.ChatJID); err == nil {
		return route.AgentID == t.AgentID
	}
	acct, err := m.store.Account(ctx, t.AccountID)
	return err == nil && acct.FallbackAgentID == t.AgentID
}

func (m *Manager) location(ctx context.Context, ag *store.Agent) *time.Location {
	if u, err := m.store.User(ctx, ag.UserID); err == nil {
		return u.Location()
	}
	return time.UTC
}

// newTask validates a schedule request and works out the first run.
func (m *Manager) newTask(ctx context.Context, ag *store.Agent, chat chatRef, req turn.HostRequest, by string) (*store.Task, error) {
	if !chat.ok() {
		return nil, errors.New("tasks need a WhatsApp chat to run in, and this message did not come from one")
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return nil, errors.New("say what the task should do")
	}
	if len(prompt) > 4000 {
		return nil, errors.New("the prompt is over 4000 characters; keep the detail in a file and point to it")
	}
	loc, now := m.location(ctx, ag), time.Now()
	t := &store.Task{AgentID: ag.ID, AccountID: chat.msg.AccountID, ChatJID: chat.msg.Chat, Prompt: prompt, CreatedBy: by}
	switch {
	case req.Cron != "":
		c, err := schedule.Parse(req.Cron)
		if err != nil {
			return nil, err
		}
		if gap := c.MinGap(now, loc); gap < minTaskGap {
			return nil, fmt.Errorf("%q runs every %s; the most often a task may run is every %s", req.Cron, gap, minTaskGap)
		}
		t.Cron, t.NextRun = c.String(), c.Next(now, loc)
		if t.NextRun.IsZero() {
			return nil, fmt.Errorf("%q never runs", req.Cron)
		}
	case req.At != "":
		at, err := turn.ParseAt(req.At, now, loc)
		if err != nil {
			return nil, err
		}
		t.NextRun = at
	case req.In != "":
		d, err := time.ParseDuration(req.In)
		if err != nil {
			return nil, fmt.Errorf("%q is not a duration; use one such as 45m or 2h30m", req.In)
		}
		t.NextRun = now.Add(d)
	default:
		return nil, errors.New("say when: --cron, --at or --in")
	}
	if !t.NextRun.After(now) {
		return nil, fmt.Errorf("%s is in the past", t.NextRun.In(loc).Format("Mon 2 Jan 15:04"))
	}
	if t.NextRun.Sub(now) > maxTaskAhead {
		return nil, errors.New("that is more than a year away")
	}
	t.Check = strings.TrimSpace(req.If)
	if len(t.Check) > 1000 {
		return nil, errors.New("the --if command is over 1000 characters; put it in a script and run that")
	}
	t.Name = strings.TrimSpace(req.Name)
	if t.Name == "" {
		t.Name = clip(strings.Join(strings.Fields(prompt), " "), 60)
	}
	t.Name = clip(t.Name, 80)
	if err := m.store.CreateTask(ctx, t); errors.Is(err, store.ErrTooManyTasks) {
		return nil, fmt.Errorf("this agent already has %d tasks; cancel some first", store.MaxTasks)
	} else if err != nil {
		return nil, err
	}
	return t, nil
}

// describeTask is one line for the chat and the agent's task list.
func describeTask(t *store.Task, loc *time.Location) string {
	when := "once"
	if t.Cron != "" {
		when = "cron " + t.Cron
	}
	next := "paused"
	if !t.Paused {
		next = "next " + t.NextRun.In(loc).Format("Mon 2 Jan 15:04")
	}
	if t.Check != "" {
		next += ", only if its check finds something"
	}
	return fmt.Sprintf("%s (%s, %s)", t.Name, when, next)
}

// writeTasks keeps the agent's copy of its task list current, for
// `hermitator-guest tasks`.
func (m *Manager) writeTasks(ctx context.Context, spec *sandbox.Spec, ag *store.Agent) {
	list, err := m.store.Tasks(ctx, ag.ID)
	if err != nil {
		return
	}
	loc := m.location(ctx, ag)
	out := []turn.TaskInfo{}
	for _, t := range list {
		sched := "once"
		if t.Cron != "" {
			sched = t.Cron
		}
		out = append(out, turn.TaskInfo{ID: shortID(t.ID), Name: t.Name, Schedule: sched, Paused: t.Paused,
			NextRun: t.NextRun.In(loc).Format("2006-01-02 15:04 MST"), By: t.CreatedBy, Prompt: clip(t.Prompt, 300), If: clip(t.Check, 300)})
	}
	data, _ := json.MarshalIndent(out, "", "  ")
	writeShared(spec, turn.TasksFile, data)
}

func shortID(id string) string { return id[:min(6, len(id))] }

// findTask finds an agent's task by its short ID or its number in /tasks.
func (m *Manager) findTask(ctx context.Context, agentID, ref string) (*store.Task, error) {
	list, err := m.store.Tasks(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if n, err := strconv.Atoi(ref); err == nil && n >= 1 && n <= len(list) {
		return list[n-1], nil
	}
	for _, t := range list {
		if ref != "" && strings.HasPrefix(t.ID, ref) {
			return t, nil
		}
	}
	return nil, store.ErrNotFound
}

// handleRequests answers what guest commands asked of the host, except
// what skip (if set) says another running turn asked: that turn answers
// its own, in its own chat.
func (m *Manager) handleRequests(ctx context.Context, spec *sandbox.Spec, ag *store.Agent, chat chatRef, skip func(turnID string) bool) {
	root, err := spec.Shared()
	if err != nil {
		return
	}
	defer root.Close()
	dir, err := root.Open(turn.RequestsDir)
	if err != nil {
		return
	}
	entries, _ := dir.ReadDir(-1)
	dir.Close()
	for _, e := range entries {
		name := e.Name()
		path := turn.RequestsDir + "/" + name
		if strings.HasSuffix(name, ".answer.json") {
			// The guest gave up waiting; don't let answers pile up.
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > 10*time.Minute {
				root.Remove(path)
			}
			continue
		}
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") || !e.Type().IsRegular() {
			continue
		}
		raw, err := readRegular(root, path)
		var req turn.HostRequest
		if err == nil {
			err = json.Unmarshal(raw, &req)
		}
		if skip != nil && err == nil && skip(req.Turn) {
			continue
		}
		root.Remove(path)
		answer := turn.HostAnswer{}
		if err != nil {
			answer.Message = "unreadable request: " + err.Error()
		} else {
			answer = m.answer(ctx, spec, ag, m.originChat(ctx, ag.ID, req.Turn, chat), req)
		}
		data, _ := json.Marshal(answer)
		root.WriteFile(strings.TrimSuffix(path, ".json")+".answer.json", data, 0o644)
	}
}

func (m *Manager) answer(ctx context.Context, spec *sandbox.Spec, ag *store.Agent, chat chatRef, req turn.HostRequest) turn.HostAnswer {
	loc := m.location(ctx, ag)
	switch req.Op {
	case "schedule":
		t, err := m.newTask(ctx, ag, chat, req, store.TaskByAgent)
		if err != nil {
			return turn.HostAnswer{Message: "Not scheduled: " + err.Error()}
		}
		m.writeTasks(ctx, spec, ag)
		// The owner hears about it from hermitator, not only the agent.
		chat.send("📅 Scheduled by " + ag.Name + ": " + describeTask(t, loc) + ". /tasks to see or cancel it.")
		return turn.HostAnswer{OK: true, Message: fmt.Sprintf("Scheduled as %s: %s. The owner has been told.", shortID(t.ID), describeTask(t, loc))}
	case "unschedule":
		t, err := m.findTask(ctx, ag.ID, req.Task)
		if err != nil {
			return turn.HostAnswer{Message: "No task " + req.Task + "; see hermitator-guest tasks."}
		}
		m.store.DeleteTask(ctx, t.ID)
		m.writeTasks(ctx, spec, ag)
		chat.send("📅 " + ag.Name + " cancelled a task: " + t.Name + ".")
		return turn.HostAnswer{OK: true, Message: "Cancelled " + t.Name + "."}
	case "poll":
		return m.poll(ctx, chat, req)
	case "wake":
		return m.wake(ag, chat, req)
	case "preview":
		link, err := m.NewPreview(ctx, ag.ID, req.Port)
		if err != nil {
			return turn.HostAnswer{Message: "No preview link: " + err.Error()}
		}
		return turn.HostAnswer{OK: true, Message: link}
	}
	return turn.HostAnswer{Message: "unknown request " + req.Op}
}

// maxWakesPerHour caps the turns an agent's background jobs may start, so
// a loop of them cannot run up a bill while nobody watches.
const maxWakesPerHour = 6

// wake starts a turn for a background job's report, in the chat the
// agent last talked in.
func (m *Manager) wake(ag *store.Agent, chat chatRef, req turn.HostRequest) turn.HostAnswer {
	if !chat.ok() {
		return turn.HostAnswer{Message: "There is no chat to report in; tell the user in your next reply."}
	}
	a := m.actor(ag.ID)
	a.outbox.Lock()
	now := time.Now()
	recent := a.wakes[:0]
	for _, t := range a.wakes {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	a.wakes = recent
	full := len(recent) >= maxWakesPerHour
	if !full {
		a.wakes = append(a.wakes, now)
	}
	a.outbox.Unlock()
	if full {
		return turn.HostAnswer{Message: fmt.Sprintf("Not started: background jobs have already started %d turns in the last hour.", maxWakesPerHour)}
	}
	name := clip(strings.TrimSpace(req.Name), 80)
	if name == "" {
		name = "background job"
	}
	msg := im.Message{AccountID: chat.msg.AccountID, Chat: chat.msg.Chat, Owner: true, Time: now, JobName: name, Prompt: clip(req.Prompt, 6000)}
	a.do(func(a *actor) { a.enqueue(msg) })
	return turn.HostAnswer{OK: true, Message: "Reported; a turn will start to tell the user."}
}

// poll sends a multiple-choice question as a WhatsApp poll; the answer
// comes back as the user's next message.
func (m *Manager) poll(ctx context.Context, chat chatRef, req turn.HostRequest) turn.HostAnswer {
	q := strings.TrimSpace(req.Question)
	var opts []string
	seen := map[string]bool{}
	for _, o := range req.Options {
		o = strings.TrimSpace(o)
		if o != "" && !seen[o] {
			seen[o] = true
			opts = append(opts, o)
		}
	}
	switch {
	case !chat.ok():
		return turn.HostAnswer{Message: "Polls go to a WhatsApp chat, and this conversation is not in one; ask in your reply instead."}
	case q == "" || len(q) > 255:
		return turn.HostAnswer{Message: "The question must be between 1 and 255 characters."}
	case len(opts) < 2 || len(opts) > 12:
		return turn.HostAnswer{Message: "A poll needs between 2 and 12 different options."}
	}
	for _, o := range opts {
		if len(o) > 100 {
			return turn.HostAnswer{Message: "Each option must be at most 100 characters."}
		}
	}
	if err := m.msgr.SendPoll(ctx, chat.msg.AccountID, chat.msg.Chat, chat.redact.Apply(q), opts); err != nil {
		return turn.HostAnswer{Message: "Could not send the poll: " + err.Error()}
	}
	return turn.HostAnswer{OK: true, Message: "Sent. The answer arrives as the user's next message, like [Answer to your poll \"" + q + "\": " + opts[0] + "]; end your turn now and wait for it."}
}

// tasksCommand handles /tasks.
func (m *Manager) tasksCommand(ctx context.Context, ag *store.Agent, arg string, reply func(string)) {
	loc := m.location(ctx, ag)
	verb, ref, _ := strings.Cut(strings.TrimSpace(arg), " ")
	verb = strings.ToLower(verb)
	if verb != "" {
		t, err := m.findTask(ctx, ag.ID, strings.TrimSpace(ref))
		if err != nil {
			reply("No such task. /tasks lists them with their numbers.")
			return
		}
		switch verb {
		case "pause":
			m.PauseTask(ctx, ag, t, true)
			reply("⏸ Paused: " + t.Name + ".")
		case "resume":
			next, _ := m.PauseTask(ctx, ag, t, false)
			reply("▶️ Resumed: " + t.Name + ", next " + next.In(loc).Format("Mon 2 Jan 15:04") + ".")
		case "delete", "cancel", "rm":
			m.DeleteTask(ctx, ag, t)
			reply("🗑 Deleted: " + t.Name + ".")
		case "run":
			if !m.stillLinked(ctx, t) {
				reply("Its chat no longer reaches *" + ag.Name + "*, so there is nowhere for it to answer.")
				return
			}
			// Its next scheduled run stays as it was.
			m.startTask(ag, t, time.Now(), loc, true)
			reply("▶️ Running now: " + t.Name + ".")
		default:
			reply("Use /tasks, /tasks pause N, /tasks resume N, /tasks run N or /tasks delete N.")
		}
		return
	}
	list, _ := m.store.Tasks(ctx, ag.ID)
	if len(list) == 0 {
		reply("*" + ag.Name + "* has no scheduled tasks. Ask it to do something later, for example \"every weekday at 9, check CI and tell me\", or use /in 2h, /at 9am or /every.")
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "*%s's scheduled tasks* (%s)\n", ag.Name, loc)
	for i, t := range list {
		fmt.Fprintf(&b, "\n%d. %s", i+1, describeTask(t, loc))
	}
	b.WriteString("\n\n/tasks pause N, /tasks resume N, /tasks run N, /tasks delete N")
	reply(b.String())
}

// scheduleCommand handles /in, /at and /every: a task set up from the
// chat, with no model call to turn the request into a schedule.
func (m *Manager) scheduleCommand(ctx context.Context, ag *store.Agent, msg im.Message, name, arg string, reply func(string)) {
	req, usage := turn.HostRequest{}, ""
	switch name {
	case "in":
		usage = "Usage: /in DURATION MESSAGE, for example /in 2h check whether the deploy finished"
		d, prompt, _ := strings.Cut(arg, " ")
		req.In, req.Prompt = days(d), prompt
	case "at":
		usage = "Usage: /at TIME MESSAGE, for example /at 9am summarise the overnight CI runs, or /at 2026-11-02 14:00 ..."
		when, prompt, _ := strings.Cut(arg, " ")
		// A date needs its time too: "2026-11-02 14:00 MESSAGE".
		if clock, rest, ok := strings.Cut(prompt, " "); ok && len(when) == len("2006-01-02") && strings.Count(when, "-") == 2 {
			when, prompt = when+" "+clock, rest
		}
		// "9:30 pm" is one time, as is "9:30pm".
		if half, rest, _ := strings.Cut(prompt, " "); strings.EqualFold(half, "am") || strings.EqualFold(half, "pm") {
			when, prompt = when+half, rest
		}
		req.At, req.Prompt = when, prompt
	case "every":
		usage = "Usage: /every CRON: MESSAGE, for example /every 0 9 * * 1-5: check CI and tell me if anything failed"
		cron, prompt, ok := strings.Cut(arg, ":")
		if !ok {
			reply(usage)
			return
		}
		req.Cron, req.Prompt = strings.TrimSpace(cron), prompt
	}
	if strings.TrimSpace(req.Prompt) == "" || (req.In == "" && req.At == "" && req.Cron == "") {
		reply(usage)
		return
	}
	if msg.QuotedText != "" {
		// Sent as a reply, the task is about the message replied to; its
		// name still comes from what was typed.
		req.Name = clip(strings.Join(strings.Fields(req.Prompt), " "), 60)
		req.Prompt = im.QuoteText(msg.QuotedText, strings.TrimSpace(req.Prompt))
	}
	t, err := m.newTask(ctx, ag, chatRef{m: m, msg: msg}, req, store.TaskByOwner)
	if err != nil {
		reply("Not scheduled: " + err.Error() + ".\n\n" + usage)
		return
	}
	m.refreshTasks(ctx, ag)
	reply("📅 Scheduled: " + describeTask(t, m.location(ctx, ag)) + ". /tasks to see or cancel it.")
}

// days lets a duration be given in days, which time.ParseDuration does
// not take: "2d" is "48h".
func days(d string) string {
	if n, err := strconv.Atoi(strings.TrimSuffix(d, "d")); err == nil && strings.HasSuffix(d, "d") && n > 0 {
		return strconv.Itoa(n*24) + "h"
	}
	return d
}

// timezoneCommand handles /timezone.
func (m *Manager) timezoneCommand(ctx context.Context, ag *store.Agent, arg string, reply func(string)) {
	u, err := m.store.User(ctx, ag.UserID)
	if err != nil {
		return
	}
	arg = strings.TrimSpace(arg)
	if arg == "" {
		reply(fmt.Sprintf("Schedules use %s; it is %s there. Change it with /timezone Europe/London (any IANA name).", u.Location(), time.Now().In(u.Location()).Format("Mon 15:04")))
		return
	}
	loc, err := time.LoadLocation(arg)
	if err != nil || arg == "Local" {
		reply(fmt.Sprintf("%q is not a time zone name; use one like Europe/London or America/Los_Angeles.", arg))
		return
	}
	m.store.SetTimezone(ctx, u.ID, loc.String())
	reply(fmt.Sprintf("🕐 Schedules now use %s, where it is %s. Existing tasks keep their next run until it comes round.", loc, time.Now().In(loc).Format("Mon 15:04")))
}

// PauseTask pauses or resumes a task. A resumed task runs next at its
// schedule's next time, or, for a one-off whose time has passed, in a
// minute.
func (m *Manager) PauseTask(ctx context.Context, ag *store.Agent, t *store.Task, paused bool) (time.Time, error) {
	var next time.Time
	if !paused {
		next = time.Now().Add(time.Minute)
		if t.Cron != "" {
			if c, err := schedule.Parse(t.Cron); err == nil {
				next = c.Next(time.Now(), m.location(ctx, ag))
			}
		} else if t.NextRun.After(time.Now()) {
			next = t.NextRun
		}
	}
	err := m.store.SetTaskPaused(ctx, t.ID, paused, next)
	m.refreshTasks(ctx, ag)
	return next, err
}

// DeleteTask removes a task.
func (m *Manager) DeleteTask(ctx context.Context, ag *store.Agent, t *store.Task) error {
	err := m.store.DeleteTask(ctx, t.ID)
	m.refreshTasks(ctx, ag)
	return err
}

// Location is the time zone an agent's schedules use: its owner's.
func (m *Manager) Location(ctx context.Context, ag *store.Agent) *time.Location {
	return m.location(ctx, ag)
}

func (m *Manager) refreshTasks(ctx context.Context, ag *store.Agent) {
	if spec, err := m.Spec(ag); err == nil {
		m.writeTasks(ctx, spec, ag)
	}
}
