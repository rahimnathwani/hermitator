package web

import (
	"context"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// problem is a reason an agent cannot answer, with where to fix it. The
// panel shows it wherever the agent is, rather than leaving the owner to
// find out from a failed message.
type problem struct {
	Short  string // for a row in a list
	Text   string
	Href   string
	Action string
	// Soft is something likely to clear up without help.
	Soft bool
}

// problems lists what keeps an agent from answering.
func (s *Server) problems(ctx context.Context, a *store.Agent, ready map[string]bool, routes []*store.Route, accounts []*store.Account) []problem {
	var out []problem
	if p := missingCredential(a, ready); p != nil {
		out = append(out, *p)
	}
	uses := map[string]bool{}
	for _, rt := range routes {
		uses[rt.AccountID] = true
	}
	for _, acct := range accounts {
		if !uses[acct.ID] && acct.FallbackAgentID != a.ID {
			continue
		}
		name := accountName(acct)
		switch {
		case acct.Status == store.AccountLoggedOut && acct.AgentAPI():
			out = append(out, problem{Short: "WhatsApp key rejected", Text: "WhatsApp no longer accepts the key for " + name + ", so messages to it do not reach " + a.Name + ".",
				Href: "/accounts", Action: "Replace the key"})
		case acct.Status == store.AccountLoggedOut:
			out = append(out, problem{Short: "WhatsApp logged out", Text: name + " is logged out of WhatsApp, so messages through it do not reach " + a.Name + ".",
				Href: "/accounts", Action: "Link it again"})
		case !s.Gateway.Connected(acct.ID):
			out = append(out, problem{Short: "WhatsApp offline", Text: name + " is not connected to WhatsApp right now. hermitator keeps trying; messages arrive once it is back.",
				Href: "/accounts", Action: "See WhatsApp", Soft: true})
		}
	}
	return out
}

func missingCredential(a *store.Agent, ready map[string]bool) *problem {
	switch a.Harness {
	case store.HarnessClaude:
		if !ready[store.HarnessClaude] {
			return &problem{Short: "No Claude token", Text: a.Name + " cannot answer: Claude Code needs a Claude token.", Href: "/settings#claude", Action: "Add a Claude token"}
		}
	case store.HarnessAgy:
		if !ready[store.HarnessAgy] {
			return &problem{Short: "Not signed in to Google", Text: a.Name + " cannot answer: Antigravity needs a Google sign-in.", Href: "/settings#antigravity", Action: "Sign in with Google"}
		}
	case store.HarnessPi:
		id := providerOrCodex(a.PiProvider)
		if ready[id] {
			return nil
		}
		if id == catalog.ProviderCodex {
			return &problem{Short: "ChatGPT not connected", Text: a.Name + " cannot answer: ChatGPT is not connected.", Href: "/settings#" + id, Action: "Connect ChatGPT"}
		}
		name := catalog.ProviderName(id)
		return &problem{Short: "No " + name + " key", Text: a.Name + " cannot answer: there is no key for " + name + ".", Href: "/settings#" + id, Action: "Add a key"}
	}
	return nil
}

// attention says which sections of the menu have something to fix.
func (s *Server) attention(ctx context.Context, userID string) map[string]bool {
	accounts, _ := s.Store.Accounts(ctx, userID)
	for _, a := range accounts {
		if a.Status == store.AccountLoggedOut {
			return map[string]bool{"accounts": true}
		}
	}
	return nil
}

// accountName is what to call a WhatsApp account: a number, or the name of
// an agent made in WhatsApp, which has none.
func accountName(a *store.Account) string {
	if a.AgentAPI() {
		if a.PushName == "" {
			return "your WhatsApp agent"
		}
		return a.PushName
	}
	return "+" + a.Phone
}
