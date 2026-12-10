package orchestrator

import (
	"context"
	"time"

	"github.com/rahimnathwani/hermitator/internal/hostcmd"
	"github.com/rahimnathwani/hermitator/internal/im"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// SetHost enables /host. Call it before Start, which tells whoever asked
// for a restart that it is over.
func (m *Manager) SetHost(h hostcmd.Ops) { m.host.Ops = h }

// hostAgents shows /host the agents' activity.
type hostAgents struct{ m *Manager }

func (h hostAgents) Activity(agentID string) (string, bool) {
	st := h.m.Status(agentID)
	return st.State, st.Busy
}

func (h hostAgents) NewerImage(a *store.Agent) string { return h.m.NewerImage(a) }

// tellRestarted tells whoever asked for a restart that this process is
// up. WhatsApp connects after Start, so it keeps trying for a while.
func (m *Manager) tellRestarted() {
	account, chat, text, ok := m.host.RestartNotice()
	if !ok {
		return
	}
	m.goLoop(func() {
		for range 60 {
			if _, err := m.msgr.SendText(m.ctx, account, chat, text); err == nil {
				return
			}
			select {
			case <-m.ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
		}
	})
}

// NotifyOperators sends text to every host operator, in the chat each
// one's WhatsApp number would use to reach them.
func (m *Manager) NotifyOperators(ctx context.Context, text string) {
	users, err := m.store.HostOperators(ctx)
	if err != nil {
		return
	}
	for _, u := range users {
		if !m.notifyUser(ctx, u.ID, text) {
			m.log.Info("host operator has no WhatsApp number to tell", "user", u.Email)
		}
	}
}

// notifyUser sends text to a user directly: on their own number's chat
// with itself, or from their agents' number to the first number they
// message it from. It reports whether there was anywhere to send it.
func (m *Manager) notifyUser(ctx context.Context, userID, text string) bool {
	accounts, err := m.store.Accounts(ctx, userID)
	if err != nil {
		return false
	}
	numbers, _ := m.store.OwnerNumbers(ctx, userID)
	for _, a := range accounts {
		if a.Status != store.AccountConnected {
			continue
		}
		var chat string
		switch {
		case a.Personal() && a.Phone != "":
			chat = a.Phone + "@s.whatsapp.net"
		case !a.Personal() && len(numbers) > 0:
			chat = numbers[0] + "@s.whatsapp.net"
		default:
			continue
		}
		chatRef{m: m, msg: im.Message{AccountID: a.ID, Chat: chat}}.send(text)
		return true
	}
	return false
}
