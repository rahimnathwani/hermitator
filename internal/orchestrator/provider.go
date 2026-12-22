package orchestrator

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// providerCommand handles /provider, pi's counterpart of /model one level
// up: bare, it numbers the providers the owner has a key or login for;
// /provider N or NAME switches. The model goes back to the new provider's
// default, since model names rarely carry over, and the conversation
// carries on, as it does when the panel changes provider. A provider can
// refuse or miscount an old conversation's images or reasoning, so the
// reply says how to start afresh.
func (m *Manager) providerCommand(ctx context.Context, acct *store.Account, ag *store.Agent, arg string, reply func(string)) {
	if ag.Harness != store.HarnessPi {
		reply(fmt.Sprintf("*%s* uses %s, which has no providers to choose from. /switch pi first.", ag.Name, harnessName(ag.Harness)))
		return
	}
	ready := m.vault.Ready(ctx, ag.UserID)
	var usable, missing []catalog.Provider
	for _, p := range m.vault.Providers(ctx, ag.UserID, func(p string) []string { return m.cfg.Images.PiModels(ag.Image, p) }) {
		if ready[p.ID] {
			usable = append(usable, p)
		} else {
			missing = append(missing, p)
		}
	}
	current := catalog.ProviderOrDefault(ag.PiProvider)
	arg = strings.TrimSpace(arg)
	if arg == "" {
		reply(providerList(ag, current, usable, missing))
		return
	}
	var pick *catalog.Provider
	if n, err := strconv.Atoi(arg); err == nil {
		if n < 1 || n > len(usable) {
			reply(fmt.Sprintf("There is no provider %d. /provider lists them with their numbers; then /provider N.", n))
			return
		}
		pick = &usable[n-1]
	} else if p := matchProvider(usable, arg); p != nil {
		pick = p
	} else if p := matchProvider(missing, arg); p != nil {
		reply(fmt.Sprintf("There is no key or login for %s yet. Add one in the panel, under Settings, then /provider %s.", p.Short, arg))
		return
	} else {
		reply(fmt.Sprintf("I do not know a provider called %q. /provider lists the ones you can use.", arg))
		return
	}
	if pick.ID == current {
		reply(fmt.Sprintf("*%s* already uses %s.", ag.Name, pick.Short))
		return
	}
	if err := m.store.SetAgentProvider(ctx, ag.ID, pick.ID, ""); err != nil {
		reply("⚠️ Could not save that: " + err.Error())
		return
	}
	ag.PiProvider, ag.Model = pick.ID, ""
	m.store.Audit(ctx, acct.UserID, acct.UserID, "agent.provider", fmt.Sprintf("agent=%s provider=%s", ag.ID, pick.ID))
	reply(fmt.Sprintf("🔌 From the next message, *%s* uses %s, with %s. The conversation carries on; if the next turn fails on it, /new starts afresh. /model lists %s's models.",
		ag.Name, pick.Short, describeModel(ag, pick.DefaultModel), pick.Short))
}

// matchProvider finds a provider by its ID or its name, ignoring case and
// spaces, so "coral bricks", "coralbricks" and "Coral Bricks" all work.
func matchProvider(ps []catalog.Provider, name string) *catalog.Provider {
	squash := func(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), "")) }
	want := squash(name)
	for i, p := range ps {
		if want == squash(p.ID) || want == squash(p.Short) || want == squash(p.Name) {
			return &ps[i]
		}
	}
	return nil
}

// providerList is /provider's answer: the usable providers numbered, the
// current one marked, then the ones still waiting for a key.
func providerList(ag *store.Agent, current string, usable, missing []catalog.Provider) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*%s* uses %s through pi.\n", ag.Name, catalog.ProviderName(current))
	for i, p := range usable {
		note := ""
		if p.ID == current {
			note = " (current)"
		}
		fmt.Fprintf(&b, "\n%d. %s%s", i+1, p.Short, note)
	}
	if len(usable) > 0 {
		b.WriteString("\n\n/provider N switches to one; the model goes back to its default and the conversation carries on.")
	}
	if len(missing) > 0 {
		names := make([]string, len(missing))
		for i, p := range missing {
			names[i] = p.Short
		}
		fmt.Fprintf(&b, "\nNo key or login yet for %s: add one in the panel, under Settings.", strings.Join(names, ", "))
	}
	return b.String()
}
