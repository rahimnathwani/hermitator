// Package catalog lists what agents can run: the models and effort levels
// each harness accepts, the pi providers hermitator configures, and the
// rules for providers users add themselves. It holds no state.
package catalog

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/rahimnathwani/hermitator/internal/harness"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/turn"
)

// What the harnesses accept. Model lists are suggestions: anything else is
// passed through, so new models work without a hermitator release.
var (
	// ClaudeModels are the aliases Claude Code resolves to its latest
	// models, then full IDs of models newer than its aliases know:
	// Claude Code 2.1.348 still takes "opus" to mean claude-opus-5-5.
	// Drop an ID once an image's Claude Code resolves its alias to it.
	ClaudeModels = []string{"fable", "opus", "sonnet", "haiku", "claude-opus-5-6"}
	// ClaudeEfforts are Claude Code's --effort levels.
	ClaudeEfforts = []string{"low", "medium", "high", "xhigh", "max"}
	// AgyModels are what Antigravity offers, without a thinking level;
	// AgyEfforts are its thinking levels.
	AgyModels  = []string{"gemini-4-neon", "gemini-4-argon", "gemini-4-hydrogen", "gemini-3.8-flash", "claude-opus-5-5", "claude-sonnet-5-5", "gpt-oss-120b-medium"}
	AgyEfforts = []string{"low", "medium", "high", "xhigh"}
	// PiEfforts are pi's --thinking levels.
	PiEfforts = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
	// PiModels are shortcuts to a pi provider's models, for those whose
	// catalogue is too long to offer whole; see PiChoices.
	PiModels = map[string][]string{
		ProviderCodex:       {"gpt-6.1-sol", "gpt-6-sol", "gpt-6-luna", "gpt-6-astra", "gpt-5.6-terra", "gpt-5.6-sol", "gpt-5.6-luna", "gpt-5.5"},
		ProviderDeepSeek:    {"deepseek-v4-pro", "deepseek-flash"},
		ProviderCoralBricks: {"deepseek-v4.1-flash", "deepseek-v4.1-flash-value", "deepseek-v4.1-flash-fast", "qwen4-35b-a3b", "qwen4-35b-a3b-value", "amazon-ergo-1.0"},
		ProviderOpenCodeGo:  {"kimi-k3.1-pro", "glm-5.4", "qwen4-max", "deepseek-v4-pro", "mimo-v2.6-pro", "gpt-6-luna", "gemini-4-argon"},
		ProviderOpenRouter:  {"~anthropic/claude-sonnet-latest", "~anthropic/claude-opus-latest", "~openai/gpt-sol-latest", "~google/gemini-pro-latest", "~deepseek/deepseek-pro-latest", "~moonshotai/kimi-latest", "~z-ai/glm-latest"},
	}
)

// Efforts lists the effort levels a harness accepts.
func Efforts(harness string) []string {
	switch harness {
	case store.HarnessPi:
		return PiEfforts
	case store.HarnessAgy:
		return AgyEfforts
	}
	return ClaudeEfforts
}

// smallCatalog is the most models a pi provider can list for all of them
// to be offered as choices; past it, PiModels' shortcuts are.
const smallCatalog = 12

// PiChoices works out the models offered for an agent on one of
// hermitator's pi providers. known are the models pi in the agent's image
// lists for it, nil when they could not be read, and extra the ones its
// owner added because pi does not list them yet. suggested are the few to
// choose from; all is every model the agent can be told to run.
//
// Taking them from the image keeps up with providers without a hermitator
// release: a pi with a new model reaches an agent with its image.
func PiChoices(provider string, known, extra []string) (suggested, all []string) {
	provider = ProviderOrDefault(provider)
	if provider == ProviderCoralBricks && known == nil {
		// pi's own catalogue does not have it; its extension does.
		known = CoralBricksModels()
	}
	switch {
	case known != nil && len(known) <= smallCatalog:
		// Newest first, near enough: "gpt-6.2-sol" sorts after "gpt-6.1-sol".
		suggested = slices.Clone(known)
		slices.Sort(suggested)
		slices.Reverse(suggested)
	case known != nil:
		for _, m := range PiModels[provider] {
			if slices.Contains(known, m) {
				suggested = append(suggested, m)
			}
		}
	default:
		suggested = slices.Clone(PiModels[provider])
	}
	for _, m := range extra {
		if !slices.Contains(suggested, m) {
			suggested = append(suggested, m)
		}
	}
	all = slices.Clone(suggested)
	for _, m := range known {
		if !slices.Contains(all, m) {
			all = append(all, m)
		}
	}
	return suggested, all
}

// ValidEffort reports whether a harness accepts an effort level; "" means
// its default.
func ValidEffort(harness, effort string) bool {
	return effort == "" || slices.Contains(Efforts(harness), effort)
}

// KnownModel reports whether model is one an agent on harness is likely
// to be told to run.
func KnownModel(harness string, suggested []string, model string) bool {
	if harness == store.HarnessClaude && strings.HasPrefix(model, "claude-") {
		return true
	}
	return slices.Contains(suggested, model)
}

// DefaultModelFor returns the model pi uses for a provider when none is set.
func DefaultModelFor(provider string) string {
	for _, p := range PiProviders {
		if p.ID == ProviderOrDefault(provider) {
			return p.DefaultModel
		}
	}
	return ""
}

// Pi providers hermitator configures.
const (
	ProviderCodex      = "openai-codex"
	ProviderDeepSeek   = "deepseek"
	ProviderOpenRouter = "openrouter"
	ProviderOpenCodeGo = "opencode-go"
)

// PiProviders lists the pi providers offered in the UI, with their
// default models.
var PiProviders = []Provider{
	{ID: ProviderCodex, Name: "ChatGPT subscription (Codex)", Short: "ChatGPT", DefaultModel: harness.DefaultModels[ProviderCodex]},
	{ID: ProviderDeepSeek, Name: "DeepSeek API", Short: "DeepSeek", DefaultModel: harness.DefaultModels[ProviderDeepSeek]},
	{ID: ProviderOpenRouter, Name: "OpenRouter API", Short: "OpenRouter", DefaultModel: harness.DefaultModels[ProviderOpenRouter]},
	{ID: ProviderOpenCodeGo, Name: "OpenCode Go subscription", Short: "OpenCode Go", DefaultModel: harness.DefaultModels[ProviderOpenCodeGo]},
	{ID: ProviderCoralBricks, Name: "Coral Bricks API", Short: "Coral Bricks", DefaultModel: harness.DefaultModels[ProviderCoralBricks]},
}

// ProviderName is a pi provider's short name, or a user's provider's own.
func ProviderName(id string) string {
	if name, ok := CustomName(id); ok {
		return name
	}
	for _, p := range PiProviders {
		if p.ID == ProviderOrDefault(id) {
			return p.Short
		}
	}
	return id
}

// ProviderOrDefault is the pi provider an agent uses: its own, or ChatGPT.
func ProviderOrDefault(p string) string {
	if p == "" {
		return ProviderCodex
	}
	return p
}

const customPrefix = turn.CustomProviderPrefix

// CustomProvider is the pi provider ID of a user's provider.
func CustomProvider(name string) string { return customPrefix + name }

// CustomName returns the name of a user's provider from its pi provider
// ID, if it is one.
func CustomName(provider string) (string, bool) { return strings.CutPrefix(provider, customPrefix) }

// ProviderKeyEnv is the variable a user's provider's key reaches the
// sandbox as.
func ProviderKeyEnv(name string) string {
	return "HERMITATOR_PROVIDER_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_")) + "_KEY"
}

// ProviderAPI is an API a user's provider can speak. Tag is the word
// that follows a model's ID in the provider form when that model speaks
// it and the provider's other models do not.
type ProviderAPI struct{ ID, Name, Tag string }

// ProviderAPIs are the APIs a user's provider can speak.
var ProviderAPIs = []ProviderAPI{
	{store.APIResponses, "Responses", "responses"},
	{store.APICompletions, "Chat Completions", "completions"},
	{store.APIMessages, "Messages", "messages"},
}

func apiByTag(word string) (ProviderAPI, bool) {
	i := slices.IndexFunc(ProviderAPIs, func(a ProviderAPI) bool { return strings.EqualFold(a.Tag, word) })
	if i < 0 {
		return ProviderAPI{}, false
	}
	return ProviderAPIs[i], true
}

// ParseModels reads a Models box: IDs separated by lines, commas or
// spaces, each optionally followed by the tag of the API its model speaks.
// apis holds the models whose API is not def, the one their provider
// speaks ("" when it has none of its own).
func ParseModels(text, def string) (models []string, apis map[string]string, err error) {
	words := strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' })
	tagged := map[string]string{}
	for _, w := range words {
		if a, ok := apiByTag(w); ok {
			if len(models) == 0 {
				return nil, nil, fmt.Errorf("%s goes after the ID of the model that speaks that API, like claude-sonnet-4-6 messages", a.Tag)
			}
			tagged[models[len(models)-1]] = a.ID
			continue
		}
		if !slices.Contains(models, w) {
			models = append(models, w)
		}
	}
	if len(models) > 50 || slices.ContainsFunc(models, func(id string) bool { return len(id) > 200 }) {
		return nil, nil, fmt.Errorf("list at most 50 model IDs, one per line, like qwen3.8-27b")
	}
	for id, api := range tagged {
		if api != def {
			if apis == nil {
				apis = map[string]string{}
			}
			apis[id] = api
		}
	}
	return models, apis, nil
}

// ModelLines are a provider's models as the form shows them: one per
// line, each followed by its API's tag when it differs from the
// provider's.
func ModelLines(p *store.Provider) []string { return Lines(p.Models, p.ModelAPIs) }

// Lines writes models back the way ParseModels reads them, one per line.
func Lines(models []string, apis map[string]string) []string {
	var out []string
	for _, id := range models {
		line := id
		for _, a := range ProviderAPIs {
			if a.ID == apis[id] {
				line += " " + a.Tag
			}
		}
		out = append(out, line)
	}
	return out
}

// ModelBaseURL is the base URL pi is given for one of p's models. OpenAI's
// clients add the endpoint to a base that ends in /v1; Anthropic's adds
// /v1/messages to one that does not. A provider serving both, such as
// https://api.example.com/v1, so has its Messages models under
// https://api.example.com.
func ModelBaseURL(p *store.Provider, id string) string {
	base := p.BaseURL
	switch {
	case p.ModelAPI(id) == store.APIMessages:
		return strings.TrimSuffix(base, "/v1")
	case p.API == store.APIMessages && !strings.HasSuffix(base, "/v1"):
		return base + "/v1"
	}
	return base
}

// Provider is a pi provider an agent can choose: one of hermitator's or
// one its owner added.
type Provider struct {
	ID, Name, Short, DefaultModel string
	// Models are the ones to choose from; All is every one it can run.
	Models, All []string
	// Custom is set for the owner's own providers.
	Custom bool
}

// OwnProvider describes one of a user's providers as a choice.
func OwnProvider(p *store.Provider) Provider {
	out := Provider{ID: CustomProvider(p.Name), Name: p.Name, Short: p.Name, Models: p.Models, All: p.Models, Custom: true}
	if len(p.Models) > 0 {
		out.DefaultModel = p.Models[0]
	}
	return out
}

var providerNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,29}$`)

// CleanProvider checks a provider a user typed in and tidies it, or
// explains in a sentence what is wrong with it.
func CleanProvider(p *store.Provider) error {
	p.Name = strings.ToLower(strings.TrimSpace(p.Name))
	if !providerNameRE.MatchString(p.Name) {
		return fmt.Errorf("a provider's name is up to 30 lowercase letters, digits and dashes, starting with a letter, like explabs")
	}
	if !slices.ContainsFunc(ProviderAPIs, func(a ProviderAPI) bool { return a.ID == p.API }) {
		return fmt.Errorf("choose the API the provider speaks")
	}
	u, err := url.Parse(strings.TrimSpace(p.BaseURL))
	if err != nil || u.Scheme != "https" || !ValidHost(u.Hostname()) || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("the base URL is the https address the API lives under, like https://api.example.com/v1")
	}
	// People paste the endpoint from the provider's docs; pi adds that part.
	path := strings.TrimRight(u.Path, "/")
	for _, endpoint := range []string{"/responses", "/chat/completions", "/messages"} {
		path = strings.TrimSuffix(path, endpoint)
	}
	u.Path, u.RawPath = path, ""
	p.BaseURL = u.String()
	models, apis, err := ParseModels(strings.Join(p.Models, " "), p.API)
	if err != nil {
		return err
	}
	if len(models) == 0 {
		return fmt.Errorf("list the IDs of the models it serves, one per line, like qwen3.8-27b")
	}
	p.Models, p.ModelAPIs = models, apis
	if p.ContextWindow < 0 || p.ContextWindow > 100_000_000 {
		return fmt.Errorf("the context window is a number of tokens, like 262144; leave it empty if you do not know it")
	}
	return nil
}

// ValidHost reports whether h looks like a host name a secret may go to.
func ValidHost(h string) bool {
	if len(h) == 0 || len(h) > 253 || strings.ContainsAny(h, "/:@ ") || !strings.Contains(h, ".") {
		return false
	}
	for _, part := range strings.Split(h, ".") {
		if part == "" || len(part) > 63 {
			return false
		}
	}
	return true
}
