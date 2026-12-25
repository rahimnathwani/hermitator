package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/ids"
	"github.com/rahimnathwani/hermitator/internal/im"
	"github.com/rahimnathwani/hermitator/internal/media"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// LinkCodeTTL is how long a /link code stays valid.
const LinkCodeTTL = 24 * time.Hour

// LinkCode returns an agent's current /link code, minting one if needed.
func (m *Manager) LinkCode(ctx context.Context, agentID string, fresh bool) (string, time.Time, error) {
	if !fresh {
		if code, exp, err := m.store.LinkCode(ctx, agentID); err == nil {
			return code, exp, nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return "", time.Time{}, err
		}
	}
	code := ids.LinkCode()
	if err := m.store.PutLinkCode(ctx, agentID, code, LinkCodeTTL); err != nil {
		return "", time.Time{}, err
	}
	return code, time.Now().Add(LinkCodeTTL), nil
}

// HandleMessage routes one incoming chat message. It reports whether the
// message is queued for a turn: until the turn starts, a restart hands it
// over again (see the gateway).
//
// The owner is whoever the linked account belongs to: messages the account
// itself sends (when it is the owner's own number) and messages from the
// owner's other numbers (when it is a number dedicated to agents), and
// everything sent to an agent connected with an API key. Only the owner
// can run commands.
//
// A linked chat sends its agent everything. An unlinked direct chat from
// one of the owner's numbers goes to the account's fallback agent, if it
// has one. Everything else, including strangers messaging an agent's
// number, is ignored.
func (m *Manager) HandleMessage(ctx context.Context, msg im.Message) (queued bool) {
	acct, err := m.store.Account(ctx, msg.AccountID)
	if err != nil {
		return false
	}
	reply := func(text string) { chatRef{m: m, msg: msg}.send(text) }
	// Only its creator can write to an agent connected with an API key.
	owner := msg.FromMe || acct.AgentAPI() || m.store.IsOwnerNumber(ctx, acct.UserID, msg.SenderPhone)

	// A command sent as a reply is still a command; the quote and anything
	// it brought along are for the agent.
	cmd, isCmd := ParseCommand(msg.Typed())
	isCmd = isCmd && (msg.Media == nil || msg.Media.Quoted)
	if isCmd && cmd.Name == "link" {
		// A valid code proves its sender can see the agent's page, so it
		// is accepted from anyone; guessing is throttled.
		m.link(ctx, acct, msg, cmd.Arg, owner, reply)
		return false
	}
	if isCmd && cmd.Name == "agents" && owner {
		// Before routing: it is how an unlinked chat finds what to link.
		reply(m.agentsText(ctx, acct, msg))
		return false
	}
	if isCmd && cmd.Name == "host" && owner {
		// About the server, not an agent, so it works in any chat that is
		// the owner's alone to read; see hostcmd.Commands.Allowed.
		if m.host.Allowed(ctx, acct, msg) {
			m.host.Run(m.ctx, acct, msg, cmd.Arg, reply)
		}
		return false
	}

	route, err := m.store.Route(ctx, acct.ID, msg.Chat)
	var agentID string
	switch {
	case err == nil:
		agentID = route.AgentID
	case errors.Is(err, store.ErrNotFound):
		if acct.FallbackAgentID == "" || msg.FromMe || msg.IsGroup || !owner {
			return false
		}
		agentID = acct.FallbackAgentID
		route = nil
	default:
		m.log.Error("route lookup", "err", err)
		return false
	}
	msg.Owner = owner
	if route != nil && msg.IsGroup {
		if ag, err := m.store.Agent(ctx, agentID); err == nil && !(isCmd && (cmd.Name == "unlink" || cmd.Name == "close")) {
			m.tagChat(acct, ag, route, msg)
		}
	}

	switch {
	case msg.ReactsTo != "":
		if owner {
			m.reaction(ctx, agentID, msg)
		}
		return false
	case msg.Edits != "":
		m.edited(ctx, agentID, msg)
		return false
	}
	if isCmd && owner {
		return m.command(ctx, acct, agentID, route, msg, cmd, reply)
	}
	if owner && (msg.Media == nil || msg.Media.Quoted) {
		if ag, err := m.store.Agent(ctx, agentID); err == nil {
			if text, ok := NotACommand(msg.Typed(), harnessName(ag.Harness)); ok {
				reply(text)
				return false
			}
		}
	}
	if strings.TrimSpace(msg.Text) == "" && msg.Media == nil {
		return false
	}
	if route != nil {
		ag, err := m.store.Agent(ctx, agentID)
		if err != nil {
			return false
		}
		if route.History {
			m.recordHistory(acct.ID, msg.Chat, senderLabel(msg), historyText(msg), msg.Time)
		}
		if !triggers(route, ag, msg) {
			// Kept for the agent's next turn; nothing wakes up.
			m.hold(ctx, ag, msg)
			return false
		}
	}
	m.actor(agentID).do(func(a *actor) { a.enqueue(msg) })
	return true
}

// Wrong /link codes allowed per sender per hour before hermitator stops
// answering them.
const linkAttempts = 5

// linkGuard throttles wrong /link codes per sender.
type linkGuard struct {
	mu       sync.Mutex
	failures map[string][]time.Time
}

func (g *linkGuard) blocked(sender string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	var recent []time.Time
	for _, t := range g.failures[sender] {
		if time.Since(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	if g.failures == nil {
		g.failures = map[string][]time.Time{}
	}
	g.failures[sender] = recent
	return len(recent) >= linkAttempts
}

func (g *linkGuard) fail(sender string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failures == nil {
		g.failures = map[string][]time.Time{}
	}
	g.failures[sender] = append(g.failures[sender], time.Now())
}

func (m *Manager) link(ctx context.Context, acct *store.Account, msg im.Message, arg string, owner bool, reply func(string)) {
	who := msg.Sender
	code := arg
	if !owner && m.links.blocked(who) {
		return
	}
	invalid := "That link code is not valid. Codes expire after a day; get a fresh one from the agent's page in hermitator."
	code = strings.ToUpper(strings.TrimSpace(code))
	if code == "" {
		if owner {
			reply("Usage: /link CODE, with the code from the agent's page in hermitator, or /link NAME for one of your agents (/agents lists them).")
		}
		return
	}
	// The owner may name the agent instead: they can already run anything
	// in it, so a code proves nothing more. A name is tried first, so a
	// name that happens to spell a live code does not use the code up.
	var ag *store.Agent
	var err error
	named, problem := (*store.Agent)(nil), ""
	if owner {
		named, problem = m.agentNamed(ctx, acct.UserID, arg)
	}
	if named != nil {
		ag = named
	} else {
		var agentID string
		agentID, err = m.store.ConsumeLinkCode(ctx, code)
		if err == nil {
			ag, err = m.store.Agent(ctx, agentID)
		} else if problem != "" {
			reply(problem)
			return
		}
	}
	if err != nil || ag.UserID != acct.UserID {
		if !owner {
			m.links.fail(who)
		}
		reply(invalid)
		return
	}
	route := &store.Route{AccountID: acct.ID, ChatJID: msg.Chat, ChatName: msg.ChatName, AgentID: ag.ID,
		OwnerTrigger: store.TriggerAll, OthersTrigger: store.TriggerNone}
	if msg.IsGroup && msg.GroupSize > 2 {
		// In a group with other people, the owner talks to them too.
		route.OwnerTrigger = store.TriggerMentions
	}
	if err := m.store.PutRoute(ctx, route); err != nil {
		reply("⚠️ Could not link this chat: " + err.Error())
		return
	}
	m.store.Audit(ctx, acct.UserID, acct.UserID, "route.link", fmt.Sprintf("agent=%s chat=%s", ag.ID, msg.Chat))
	if msg.IsGroup && !acct.Personal() && !acct.AgentAPI() {
		m.goBackground(func() { m.setTag(m.ctx, route, ag.Name) })
	}
	text := fmt.Sprintf("✅ Linked this chat to *%s* (%s). %s Change that with /listen or on the agent's page; /help lists commands.",
		ag.Name, harnessName(ag.Harness), describeTriggers(route, ag.Name))
	if !msg.FromMe && msg.SenderPhone != "" && !m.store.IsOwnerNumber(ctx, acct.UserID, msg.SenderPhone) {
		// Whoever had the code is the owner, writing from their own phone.
		if err := m.store.AddOwnerNumber(ctx, acct.UserID, msg.SenderPhone); err == nil {
			m.store.Audit(ctx, acct.UserID, acct.UserID, "number.add", "+"+msg.SenderPhone+" via /link")
			text += fmt.Sprintf("\n\nI will treat +%s as you from now on: its messages can run commands. You can change that in hermitator's settings.", msg.SenderPhone)
		}
	}
	reply(text)
}

// agentNamed finds one of the user's agents by name, or says why not.
func (m *Manager) agentNamed(ctx context.Context, userID, name string) (*store.Agent, string) {
	agents, _ := m.store.Agents(ctx, userID)
	var found []*store.Agent
	for _, a := range agents {
		if strings.EqualFold(a.Name, strings.TrimSpace(name)) {
			found = append(found, a)
		}
	}
	switch len(found) {
	case 1:
		return found[0], ""
	case 0:
		return nil, fmt.Sprintf("That is not a valid link code, and you have no agent called %q. /agents lists them.", strings.TrimSpace(name))
	}
	return nil, fmt.Sprintf("You have %d agents called %q; link this chat with the code from the agent's page instead.", len(found), strings.TrimSpace(name))
}

// agentsText lists the user's agents, and which this chat reaches.
func (m *Manager) agentsText(ctx context.Context, acct *store.Account, msg im.Message) string {
	agents, _ := m.store.Agents(ctx, acct.UserID)
	if len(agents) == 0 {
		return "You have no agents yet; create one in hermitator."
	}
	here := acct.FallbackAgentID
	if route, err := m.store.Route(ctx, acct.ID, msg.Chat); err == nil {
		here = route.AgentID
	}
	var b strings.Builder
	b.WriteString("*Your agents*\n")
	for i, a := range agents {
		st := m.Status(a.ID)
		state := st.State
		if state == "" {
			state = a.State
		}
		fmt.Fprintf(&b, "\n%d. *%s* · %s · %s", i+1, a.Name, harnessName(a.Harness), describeState(state, st.Busy))
		if a.ID == here {
			b.WriteString(" ← this chat")
		}
	}
	b.WriteString("\n\n/link NAME links this chat to one.")
	return b.String()
}

// command runs an owner's command; it reports whether one queued a turn.
func (m *Manager) command(ctx context.Context, acct *store.Account, agentID string, route *store.Route, msg im.Message, cmd Command, reply func(string)) (queued bool) {
	ag, err := m.store.Agent(ctx, agentID)
	if err != nil {
		return false
	}
	switch cmd.Name {
	case "help":
		reply(commandHelp(cmd.Arg))
	case "retry":
		return m.retry(ctx, agentID, msg, reply)
	case "tasks":
		m.tasksCommand(ctx, ag, cmd.Arg, reply)
	case "in", "at", "every":
		m.scheduleCommand(ctx, ag, msg, cmd.Name, cmd.Arg, reply)
	case "preview", "previews":
		m.previewCommand(ctx, agentID, cmd, reply)
	case "history":
		m.historyCommand(route, cmd.Arg, reply)
	case "usage":
		reply(m.usageText(ctx, ag))
	case "plan":
		reply(m.planText(ag, threadOf(msg, agentID)))
	case "sessions":
		m.sessionsCommand(ctx, ag, threadOf(msg, agentID), reply)
	case "resume":
		m.resumeCommand(ctx, ag, threadOf(msg, agentID), cmd.Arg, reply)
	case "fork":
		m.forkCommand(ctx, ag, threadOf(msg, agentID), reply)
	case "timezone":
		m.timezoneCommand(ctx, ag, cmd.Arg, reply)
	case "sh":
		go m.shell(agentID, chatRef{m: m, msg: msg}, cmd.Arg)
	case "md":
		go m.renderCommand(m.ctx, agentID, chatRef{m: m, msg: msg}, msg, cmd.Arg)
	case "remember":
		go m.remember(ctx, ag, cmd.Arg, reply)
	case "awake":
		go m.awakeCommand(agentID, cmd.Arg, m.location(ctx, ag), reply)
	case "get":
		go m.getFile(agentID, chatRef{m: m, msg: msg}, cmd.Arg, reply)
	case "git":
		go m.gitCommand(agentID, cmd.Arg, reply)
	case "upgrade":
		m.upgradeCommand(ctx, acct, ag, cmd.Arg, reply)
	case "restart":
		m.restartCommand(ctx, acct, ag, cmd.Arg, reply)
	case "chat":
		// Not on the account's message queue: WhatsApp can take seconds.
		m.goBackground(func() { m.chatCommand(m.ctx, acct, ag, msg, cmd.Arg, reply) })
	case "close":
		m.goBackground(func() { m.closeCommand(m.ctx, acct, ag, route, msg, cmd.Arg, reply) })
	case "unlink":
		m.unlinkCommand(ctx, acct, ag, route, msg, reply)
	case "sleep":
		m.sleepCommand(ctx, ag, reply)
	case "stop":
		m.stopCommand(ag, msg, cmd.Arg, reply)
	case "new":
		m.newCommand(ctx, ag, msg, reply)
	case "status":
		reply(m.statusText(ctx, ag, threadOf(msg, agentID)))
	case "compact":
		m.compactCommand(ctx, ag, threadOf(msg, agentID), reply)
	case "listen":
		m.listen(ctx, route, ag, cmd.Arg, reply)
	case "model":
		m.modelCommand(ctx, ag, cmd.Arg, reply)
	case "effort":
		m.effortCommand(ctx, ag, cmd.Arg, reply)
	case "provider":
		m.providerCommand(ctx, acct, ag, cmd.Arg, reply)
	case "once":
		return m.onceCommand(ctx, ag, msg, cmd.Arg, reply)
	case "switch":
		m.switchCommand(ctx, acct, ag, cmd.Arg, reply)
	}
	return false
}

func (m *Manager) statusText(ctx context.Context, ag *store.Agent, key store.ThreadKey) string {
	st := m.Status(ag.ID)
	state := st.State
	if state == "" {
		state = ag.State
	}
	var b strings.Builder
	fmt.Fprintf(&b, "*%s* · %s", ag.Name, harnessName(ag.Harness))
	if ag.Harness == store.HarnessPi {
		fmt.Fprintf(&b, " (%s)", catalog.ProviderOrDefault(ag.PiProvider))
	}
	_, _, def := m.modelChoices(ctx, ag)
	fmt.Fprintf(&b, "\nModel: %s", describeModel(ag, def))
	fmt.Fprintf(&b, "\nState: %s", describeState(state, st.Busy))
	here, busyHere := st.In(key)
	elsewhere := len(st.Turns)
	if busyHere {
		elsewhere--
		if !here.Since.IsZero() {
			fmt.Fprintf(&b, " for %s", humanize(time.Since(here.Since)))
		}
		if here.Doing != "" {
			fmt.Fprintf(&b, " (last step: %s)", clip(here.Doing, 120))
		}
		if elsewhere > 0 {
			fmt.Fprintf(&b, ", and in %s", count(elsewhere, "other chat"))
		}
	} else if elsewhere > 0 {
		fmt.Fprintf(&b, " in %s, not this one", count(elsewhere, "other chat"))
	}
	if st.Queued > 0 {
		fmt.Fprintf(&b, ", %d message(s) queued", st.Queued)
	}
	if th, err := m.store.Thread(ctx, key); err == nil && th.ContextTokens > 0 {
		fmt.Fprintf(&b, "\nConversation: about %dk tokens (/compact shrinks it)", (th.ContextTokens+500)/1000)
	}
	if spec, err := m.Spec(ag); err == nil {
		if size, err := dirSize(spec.Dir + "/upper"); err == nil {
			fmt.Fprintf(&b, "\nDisk: %s of changes on top of %s", media.HumanSize(size), ag.Image)
		}
	}
	if note := m.diskStatus(ag.ID); note != "" {
		b.WriteString("\n" + note)
	}
	if !ag.LastActive.IsZero() {
		fmt.Fprintf(&b, "\nLast active: %s ago", time.Since(ag.LastActive).Round(time.Second))
	}
	if turns, err := m.store.Turns(ctx, ag.ID, 1); err == nil && len(turns) == 1 {
		t := turns[0]
		fmt.Fprintf(&b, "\nLast turn: %s, %d tool calls, %s", t.Status, t.Tools, t.Duration().Round(time.Second))
		if t.Model != "" {
			fmt.Fprintf(&b, " on %s", t.Model)
		}
	}
	return b.String()
}

func describeState(state string, busy bool) string {
	switch {
	case busy:
		return "working"
	case state == sandbox.Running:
		return "awake, idle"
	case state == sandbox.Checkpointed:
		return "asleep, background processes saved (0 MB RAM)"
	default:
		return "asleep (0 MB RAM)"
	}
}

func harnessName(h string) string {
	switch h {
	case store.HarnessPi:
		return "pi"
	case store.HarnessAgy:
		return "Antigravity"
	}
	return "Claude Code"
}

// dirSize adds up the sizes of regular files under dir.
func dirSize(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				total += fi.Size()
			}
		}
		return nil
	})
	return total, err
}

// unlinkCommand handles /unlink.
func (m *Manager) unlinkCommand(ctx context.Context, acct *store.Account, ag *store.Agent, route *store.Route, msg im.Message, reply func(string)) {
	if route == nil {
		reply("This chat is not linked; it reaches *" + ag.Name + "* as the account's fallback agent. Change that in hermitator.")
		return
	}
	m.Unlink(ctx, route)
	m.store.Audit(ctx, acct.UserID, acct.UserID, "route.unlink", fmt.Sprintf("agent=%s chat=%s", ag.ID, msg.Chat))
	reply("Unlinked this chat from *" + ag.Name + "*.")
}

// sleepCommand handles /sleep.
func (m *Manager) sleepCommand(ctx context.Context, ag *store.Agent, reply func(string)) { // Asking it to sleep overrides /awake.
	m.setAwake(m.actor(ag.ID), nil)
	state, err := m.Sleep(ctx, ag.ID)
	switch {
	case errors.Is(err, ErrBusy):
		reply("*" + ag.Name + "* is busy. Send /stop all first, or wait for it to finish.")
	case err != nil:
		reply("⚠️ Could not suspend: " + err.Error())
	case state == sandbox.Checkpointed:
		reply("😴 *" + ag.Name + "* is checkpointed to disk with its background processes. It uses no memory until the next message.")
	default:
		reply("😴 *" + ag.Name + "* is stopped. It uses no memory until the next message.")
	}
}

// stopCommand handles /stop and /stop all.
func (m *Manager) stopCommand(ag *store.Agent, msg im.Message, arg string, reply func(string)) {
	if strings.EqualFold(arg, "all") {
		aborted, n := m.StopAll(ag.ID)
		switch {
		case aborted:
			reply("⏹ Stopped what was running and withdrew " + count(n, "waiting message") + ".")
		case n > 0:
			reply("⏹ Nothing was running; withdrew " + count(n, "waiting message") + ".")
		default:
			reply("Nothing is running or waiting.")
		}
		return
	}
	// Only this chat's: a turn in another chat is someone else's
	// conversation, which /stop all ends too.
	switch aborted, others := m.AbortIn(threadOf(msg, ag.ID)); {
	case aborted:
		reply("⏹ Stopping the current turn.")
	case others > 0:
		reply("Nothing is running in this chat. *" + ag.Name + "* is working in " + count(others, "other chat") + "; /stop all stops that too.")
	default:
		reply("Nothing is running.")
	}
}

// newCommand handles /new.
func (m *Manager) newCommand(ctx context.Context, ag *store.Agent, msg im.Message, reply func(string)) {
	if err := m.NewSession(ctx, threadOf(msg, ag.ID)); err != nil {
		reply("*" + ag.Name + "* is busy. Send /stop first, or wait for it to finish.")
		return
	}
	reply("🧹 The next message starts a fresh conversation. Files in the sandbox are untouched, and /sessions can bring this one back.")
}

// onceCommand handles /once, which runs one message with another model
// or effort; it reports whether the message was queued.
func (m *Manager) onceCommand(ctx context.Context, ag *store.Agent, msg im.Message, arg string, reply func(string)) (queued bool) {
	_, all, _ := m.modelChoices(ctx, ag)
	model, effort, text := parseOnce(ag, all, arg)
	if text == "" {
		reply("Usage: /once [MODEL] [EFFORT]: MESSAGE, for example /once opus max: review this design")
		return
	}
	once := msg
	once.Text, once.Model, once.Effort = text, model, effort
	if msg.QuotedText != "" {
		once.Text = im.QuoteText(msg.QuotedText, text)
	}
	// Asking explicitly wakes the agent whatever the chat's settings.
	m.actor(ag.ID).do(func(a *actor) { a.enqueue(once) })
	return true
}

// switchCommand handles /switch, which moves an agent to another harness.
func (m *Manager) switchCommand(ctx context.Context, acct *store.Account, ag *store.Agent, arg string, reply func(string)) {
	target := strings.ToLower(arg)
	if target != store.HarnessClaude && target != store.HarnessPi && target != store.HarnessAgy {
		reply("Usage: /switch claude, /switch pi or /switch agy")
		return
	}
	if target == ag.Harness {
		reply("*" + ag.Name + "* already uses " + harnessName(target) + ".")
		return
	}
	err := m.actor(ag.ID).call(func(a *actor) error {
		if a.busy() {
			return ErrBusy
		}
		prev := *ag
		ag.Harness = target
		fitHarness(&prev, ag)
		if err := m.store.UpdateAgentSettings(ctx, ag); err != nil {
			return err
		}
		a.forgetThreads()
		return m.store.ClearThreads(ctx, ag.ID)
	})
	if err != nil {
		reply("Could not switch: " + err.Error())
		return
	}
	m.store.Audit(ctx, acct.UserID, acct.UserID, "agent.switch", fmt.Sprintf("agent=%s harness=%s", ag.ID, target))
	reply("🔀 *" + ag.Name + "* now uses " + harnessName(target) + ", starting a fresh conversation in the same workspace.")
}
