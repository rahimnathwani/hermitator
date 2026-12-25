package orchestrator

import (
	"context"
	"fmt"
	"strings"

	"github.com/rahimnathwani/hermitator/internal/im"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// A second thing to work on with the same agent needs a second chat,
// since each chat is one conversation (see docs/architecture.md). /chat
// makes it: a group of the owner and the agents' number, linked already.
// /close is the way out of one. In such a group the number carries the
// agent's name as its member tag, because the group is named after the
// work, and one number speaks for every agent.

// chatCommand handles /chat [NAME].
func (m *Manager) chatCommand(ctx context.Context, acct *store.Account, ag *store.Agent, msg im.Message, name string, reply func(string)) {
	switch {
	case acct.AgentAPI():
		reply("WhatsApp gives an agent made in its settings one chat only, and no groups. With a number of its own (hermitator's WhatsApp page), /chat works.")
		return
	case acct.Personal():
		reply("/chat makes a group of you and the agents' number, and here that is your own number. Make a group yourself instead, and send /link " + ag.Name + " in it.")
		return
	}
	phones := []string{msg.SenderPhone}
	if msg.FromMe {
		// Typed on the agents' own phone.
		phones, _ = m.store.OwnerNumbers(ctx, acct.UserID)
	}
	if len(phones) == 0 || phones[0] == "" {
		reply("I do not know your number, so I cannot add you to a group. Add it in hermitator's settings.")
		return
	}
	if name = strings.Join(strings.Fields(name), " "); name == "" {
		routes, _ := m.store.RoutesForAgent(ctx, ag.ID)
		name = fmt.Sprintf("%s %d", ag.Name, len(routes)+1)
	}

	group, err := m.msgr.CreateGroup(ctx, acct.ID, name, phones)
	if err != nil {
		m.log.Warn("create a group for /chat", "agent", ag.ID, "err", err)
		reply("⚠️ Could not make the group: " + err.Error() + "\n\nYou can make one yourself, add this number, and send /link " + ag.Name + " in it.")
		return
	}
	route := &store.Route{AccountID: acct.ID, ChatJID: group.Chat, ChatName: group.Name, AgentID: ag.ID,
		OwnerTrigger: store.TriggerAll, OthersTrigger: store.TriggerNone}
	if err := m.store.PutRoute(ctx, route); err != nil {
		m.msgr.LeaveGroup(ctx, acct.ID, group.Chat)
		reply("⚠️ Could not link the new group: " + err.Error())
		return
	}
	m.store.Audit(ctx, acct.UserID, acct.UserID, "route.link", fmt.Sprintf("agent=%s chat=%s via /chat", ag.ID, group.Chat))
	m.setTag(ctx, route, ag.Name)

	hello := fmt.Sprintf("💬 This is *%s* (%s), in a conversation of its own. It has the same files as in your other chats, but does not know what was said there. Send it the first message here.", ag.Name, harnessName(ag.Harness))
	oneAtATime := false
	m.actor(ag.ID).call(func(a *actor) error { oneAtATime = a.parallel() == 1; return nil })
	if oneAtATime {
		hello += "\n\nIt works on one thing at a time, so while it is busy in another chat, messages here wait their turn."
	}
	hello += "\n\n/close when you are done with this group."
	chatRef{m: m, msg: im.Message{AccountID: acct.ID, Chat: group.Chat, IsGroup: true}}.send(hello)

	if group.Invite != "" {
		reply("💬 Made the group *" + group.Name + "* for *" + ag.Name + "*, but your WhatsApp privacy settings do not let this number add you. Join it here: " + group.Invite)
		return
	}
	reply("💬 Made the group *" + group.Name + "*; *" + ag.Name + "* is waiting for you there.")
}

// closeCommand handles /close [yes]: the agents' number leaves the group.
func (m *Manager) closeCommand(ctx context.Context, acct *store.Account, ag *store.Agent, route *store.Route, msg im.Message, arg string, reply func(string)) {
	switch {
	case !msg.IsGroup || route == nil:
		reply("/close is for leaving a group. In a direct chat, /unlink disconnects *" + ag.Name + "*.")
		return
	case acct.Personal() || acct.AgentAPI():
		reply("This is your own number, so /close would take you out of the group. /unlink disconnects *" + ag.Name + "* from it instead.")
		return
	}
	key := threadOf(msg, ag.ID)
	busy := false
	m.actor(ag.ID).call(func(a *actor) error {
		busy = a.turns[key] != nil
		for _, p := range a.pending {
			busy = busy || threadOf(p, ag.ID) == key
		}
		return nil
	})
	if busy {
		reply("*" + ag.Name + "* is still working on something from this chat. Send /stop first, or wait for it to finish.")
		return
	}
	// A task answers in the chat it was made in, so it would go on running
	// with nowhere to answer.
	tasks, _ := m.store.Tasks(ctx, ag.ID)
	here := 0
	for _, t := range tasks {
		if t.AccountID == acct.ID && t.ChatJID == msg.Chat && !t.NextRun.IsZero() {
			here++
		}
	}
	if here > 0 {
		reply("*" + ag.Name + "* has " + count(here, "scheduled task") + " that would answer in this chat. Delete them first: /tasks lists them.")
		return
	}
	if !strings.EqualFold(strings.TrimSpace(arg), "yes") {
		text := fmt.Sprintf("This unlinks *%s* and takes its number out of this group. Its files stay as they are, and so does what is written here, but /sessions and /resume cannot bring this conversation back in another chat. The group stays in your list until you delete it.", ag.Name)
		if msg.GroupSize > 2 {
			text += " The other people in it stay too."
		}
		reply(text + "\n\nSend /close yes to go ahead.")
		return
	}
	reply("👋 Leaving. You can delete this group now.")
	if err := m.msgr.LeaveGroup(ctx, acct.ID, msg.Chat); err != nil {
		m.log.Warn("leave a group for /close", "agent", ag.ID, "err", err)
		reply("⚠️ Could not leave, so *" + ag.Name + "* is still linked here: " + err.Error())
		return
	}
	m.store.DeleteRoute(ctx, acct.ID, msg.Chat)
	m.store.Audit(ctx, acct.UserID, acct.UserID, "route.unlink", fmt.Sprintf("agent=%s chat=%s via /close", ag.ID, msg.Chat))
}

// tagChat keeps the member tag of the agents' number in a linked group at
// the agent's name, also after the agent is renamed. A group with other
// people in it is left alone until it has been tagged by a /link: they
// would see it.
func (m *Manager) tagChat(acct *store.Account, ag *store.Agent, route *store.Route, msg im.Message) {
	if route == nil || !msg.IsGroup || acct.Personal() || acct.AgentAPI() || route.Tag == ag.Name {
		return
	}
	if route.Tag == "" && msg.GroupSize != 2 {
		return
	}
	m.goBackground(func() { m.setTag(m.ctx, route, ag.Name) })
}

// setTag sets, or with an empty tag removes, the member tag of the agents'
// number in a chat. When it fails, the next message there tries again.
func (m *Manager) setTag(ctx context.Context, route *store.Route, tag string) {
	key := route.AccountID + "\x00" + route.ChatJID
	if _, busy := m.tagging.LoadOrStore(key, true); busy {
		return
	}
	defer m.tagging.Delete(key)
	if err := m.msgr.TagSelf(ctx, route.AccountID, route.ChatJID, tag); err != nil {
		m.log.Warn("set the member tag", "chat", route.ChatJID, "err", err)
		return
	}
	m.store.SetRouteTag(ctx, route.AccountID, route.ChatJID, tag)
}

// Unlink disconnects a chat from its agent.
func (m *Manager) Unlink(ctx context.Context, route *store.Route) error {
	if err := m.store.DeleteRoute(ctx, route.AccountID, route.ChatJID); err != nil {
		return err
	}
	if route.Tag != "" {
		m.goBackground(func() { m.setTag(m.ctx, route, "") })
	}
	return nil
}
