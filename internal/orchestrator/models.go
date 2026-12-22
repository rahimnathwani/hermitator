package orchestrator

import (
	"context"
	"fmt"
	"slices"
	"strconv"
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

// modelCommand handles /model. Bare, it lists the usual models numbered,
// like /sessions, so a phone need not type an ID: /model N picks one.
// A name still works, including one the list leaves out.
func (m *Manager) modelCommand(ctx context.Context, ag *store.Agent, arg string, reply func(string)) {
	suggested, all, def := m.modelChoices(ctx, ag)
	numbered := numberedModels(suggested, all)
	others := ""
	switch {
	case ag.Harness == store.HarnessClaude:
		others = "a full model ID"
	case len(all) > len(numbered):
		others = fmt.Sprintf("any of the %d other models %s offers", len(all)-len(numbered), catalog.ProviderName(ag.PiProvider))
	}
	arg = strings.TrimSpace(arg)
	if arg == "" {
		reply(modelList(ag, numbered, def, others))
		return
	}
	model := arg
	if n, err := strconv.Atoi(arg); err == nil {
		if n < 1 || n > len(numbered) {
			reply(fmt.Sprintf("There is no model %d. /model lists them with their numbers; then /model N.", n))
			return
		}
		model = numbered[n-1]
	} else if strings.EqualFold(arg, "default") {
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
		text += fmt.Sprintf("\n\nI do not recognise %q; if it is wrong, the next turn will fail with the provider's own error. Send /model to see the usual choices.", model)
	}
	reply(text)
}

// numberedListMax is the most models /model numbers. A provider with
// more (OpenRouter has hundreds) gets its usual ones numbered, and the
// rest by name.
const numberedListMax = 20

// numberedModels are the models /model numbers: the usual ones first,
// then, if the whole list is short enough to read on a phone, the rest.
func numberedModels(suggested, all []string) []string {
	if len(all) > numberedListMax {
		return suggested
	}
	out := slices.Clone(suggested)
	for _, m := range all {
		if !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
}

// modelList is /model's answer: what the agent uses, then its usual
// models numbered, marking the current one and the default.
func modelList(ag *store.Agent, suggested []string, def, others string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*%s* uses %s.\n", ag.Name, describeModel(ag, def))
	for i, id := range suggested {
		var notes []string
		if id == ag.Model || ag.Model == "" && id == def {
			notes = append(notes, "current")
		}
		if id == def {
			notes = append(notes, "default")
		}
		note := ""
		if len(notes) > 0 {
			note = " (" + strings.Join(notes, ", ") + ")"
		}
		fmt.Fprintf(&b, "\n%d. %s%s", i+1, id, note)
	}
	if len(suggested) > 0 {
		b.WriteString("\n\n/model N switches to one; /model default goes back to the default.")
	} else {
		b.WriteString("\n/model default goes back to the default.")
	}
	if others != "" {
		b.WriteString(" For " + others + ", send /model NAME.")
	} else if len(suggested) == 0 {
		b.WriteString(" Send /model NAME to choose one.")
	}
	return b.String()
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
