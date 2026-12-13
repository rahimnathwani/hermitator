package orchestrator

import (
	"context"
	"fmt"
	"strings"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// fitHarness drops a model or effort that only made sense for the harness
// an agent is leaving: "opus" means nothing to pi, nor "minimal" to Claude.
func fitHarness(prev, next *store.Agent) {
	if prev.Harness == next.Harness {
		return
	}
	if next.Model == prev.Model {
		next.Model = ""
	}
	if !catalog.ValidEffort(next.Harness, next.Effort) {
		next.Effort = ""
	}
}

// describeModel says what an agent runs; def is its default model, if
// hermitator knows it.
func describeModel(ag *store.Agent, def string) string {
	model := ag.Model
	if model == "" {
		model = "the default model"
		if def != "" {
			model = "the default model (" + def + ")"
		}
	}
	effort := ag.Effort
	if effort == "" {
		effort = "default"
	}
	return fmt.Sprintf("%s at %s effort", model, effort)
}

// modelCommand handles /model.
func (m *Manager) modelCommand(ctx context.Context, ag *store.Agent, arg string, reply func(string)) {
	suggested, all, def := m.modelChoices(ctx, ag)
	choices := strings.Join(suggested, ", ")
	switch {
	case ag.Harness == store.HarnessClaude:
		choices += ", or a full model ID"
	case len(all) > len(suggested):
		choices += fmt.Sprintf(", or any of the %d other models pi lists for %s", len(all)-len(suggested), catalog.ProviderName(ag.PiProvider))
	}
	arg = strings.TrimSpace(arg)
	if arg == "" {
		reply(fmt.Sprintf("*%s* uses %s.\nChange it with /model NAME: %s. /model default goes back to the default.", ag.Name, describeModel(ag, def), choices))
		return
	}
	model := arg
	if strings.EqualFold(arg, "default") {
		model = ""
	} else if ag.Harness == store.HarnessClaude || ag.Harness == store.HarnessAgy {
		model = strings.ToLower(model)
	}
	if err := m.store.SetAgentModel(ctx, ag.ID, model, ag.Effort); err != nil {
		reply("⚠️ Could not save that: " + err.Error())
		return
	}
	ag.Model = model
	text := fmt.Sprintf("🧠 From the next message, *%s* uses %s. The conversation carries on.", ag.Name, describeModel(ag, def))
	if model != "" && !catalog.KnownModel(ag.Harness, all, model) {
		text += fmt.Sprintf("\n\nI do not recognise %q; if it is wrong, the next turn will fail with the provider's own error. Usual choices: %s.", model, choices)
	}
	reply(text)
}

// effortCommand handles /effort.
func (m *Manager) effortCommand(ctx context.Context, ag *store.Agent, arg string, reply func(string)) {
	levels := strings.Join(catalog.Efforts(ag.Harness), ", ")
	_, _, def := m.modelChoices(ctx, ag)
	arg = strings.ToLower(strings.TrimSpace(arg))
	if arg == "" {
		reply(fmt.Sprintf("*%s* uses %s.\nChange it with /effort LEVEL: %s. /effort default goes back to the default.", ag.Name, describeModel(ag, def), levels))
		return
	}
	effort := arg
	if effort == "default" {
		effort = ""
	}
	if !catalog.ValidEffort(ag.Harness, effort) {
		reply(fmt.Sprintf("%s does not take %q. Levels: %s.", harnessName(ag.Harness), arg, levels))
		return
	}
	if err := m.store.SetAgentModel(ctx, ag.ID, ag.Model, effort); err != nil {
		reply("⚠️ Could not save that: " + err.Error())
		return
	}
	ag.Effort = effort
	reply(fmt.Sprintf("🧠 From the next message, *%s* uses %s.", ag.Name, describeModel(ag, def)))
}

// parseOnce splits "/once opus max: review this" into overrides and the
// message. The colon is optional: leading words that name a model the
// agent is likely to run or an effort level are taken as overrides.
func parseOnce(ag *store.Agent, suggested []string, arg string) (model, effort, text string) {
	take := func(word string) bool {
		w := strings.ToLower(word)
		switch {
		case effort == "" && catalog.ValidEffort(ag.Harness, w):
			effort = w
		case model == "" && (catalog.KnownModel(ag.Harness, suggested, w) || catalog.KnownModel(ag.Harness, suggested, word)):
			model = word
			if ag.Harness == store.HarnessClaude {
				model = w
			}
		default:
			return false
		}
		return true
	}
	if head, rest, ok := strings.Cut(arg, ":"); ok && len(strings.Fields(head)) <= 2 {
		words := strings.Fields(head)
		all := true
		for _, w := range words {
			if !take(w) {
				all = false
			}
		}
		if all {
			return model, effort, strings.TrimSpace(rest)
		}
		model, effort = "", ""
	}
	words := strings.Fields(arg)
	i := 0
	for i < len(words) && i < 2 && take(words[i]) {
		i++
	}
	rest := arg
	for _, w := range words[:i] {
		rest = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rest), w))
	}
	return model, effort, rest
}

// modelChoices lists the models an agent is likely to be told to run,
// every model it can be (all, a superset), and what it runs when none is
// set ("" when the harness decides).
func (m *Manager) modelChoices(ctx context.Context, ag *store.Agent) (suggested, all []string, def string) {
	switch ag.Harness {
	case store.HarnessClaude:
		return catalog.ClaudeModels, catalog.ClaudeModels, ""
	case store.HarnessAgy:
		return catalog.AgyModels, catalog.AgyModels, ""
	}
	if name, ok := catalog.CustomName(ag.PiProvider); ok {
		p, err := m.store.Provider(ctx, ag.UserID, name)
		if err != nil {
			return nil, nil, ""
		}
		own := catalog.OwnProvider(p)
		return own.Models, own.Models, own.DefaultModel
	}
	provider := catalog.ProviderOrDefault(ag.PiProvider)
	var extra []string
	if e, err := m.store.AllExtraModels(ctx, ag.UserID); err == nil && e[provider] != nil {
		extra = e[provider].Models
	}
	suggested, all = catalog.PiChoices(provider, m.cfg.Images.PiModels(ag.Image, provider), extra)
	return suggested, all, catalog.DefaultModelFor(provider)
}
