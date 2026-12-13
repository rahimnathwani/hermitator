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
	// ClaudeModels are the aliases Claude Code resolves to its latest models.
	ClaudeModels = []string{"fable", "opus", "sonnet", "haiku"}
	// ClaudeEfforts are Claude Code's --effort levels.
	ClaudeEfforts = []string{"low", "medium", "high", "xhigh", "max"}
	// AgyModels are what Antigravity offers, without a thinking level;
	// AgyEfforts are its thinking levels.
	AgyModels  = []string{"gemini-4-neon", "gemini-4-argon", "gemini-4-hydrogen", "gemini-3.8-flash", "claude-opus-5-5", "claude-sonnet-5-5", "gpt-oss-120b-medium"}
	AgyEfforts = []string{"low", "medium", "high", "xhigh"}
	// PiEfforts are pi's --thinking levels.
	PiEfforts = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
	// PiModels are suggestions per pi provider.
	PiModels = map[string][]string{
		ProviderCodex:      {"gpt-6.1-sol", "gpt-6-sol", "gpt-6-luna", "gpt-6-astra", "gpt-5.6-terra", "gpt-5.6-sol", "gpt-5.6-luna", "gpt-5.5"},
		ProviderDeepSeek:   {"deepseek-v4-pro", "deepseek-flash"},
		ProviderOpenCodeGo: {"kimi-k3.1-pro", "glm-5.4", "qwen4-max", "deepseek-v4-pro", "mimo-v2.6-pro", "gpt-6-luna", "gemini-4-argon"},
		ProviderOpenRouter: {"~anthropic/claude-sonnet-latest", "~anthropic/claude-opus-latest", "~openai/gpt-sol-latest", "~google/gemini-pro-latest", "~deepseek/deepseek-pro-latest", "~moonshotai/kimi-latest", "~z-ai/glm-latest"},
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

// ModelSuggestions lists likely models for an agent on Claude Code or one
// of hermitator's own pi providers.
func ModelSuggestions(harness, provider string) []string {
	switch harness {
	case store.HarnessPi:
		return PiModels[ProviderOrDefault(provider)]
	case store.HarnessAgy:
		return AgyModels
	}
	return ClaudeModels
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

// ProviderAPIs are the APIs a user's provider can speak.
var ProviderAPIs = []struct{ ID, Name string }{
	{store.APIResponses, "Responses"},
	{store.APICompletions, "Chat Completions"},
}

// Provider is a pi provider an agent can choose: one of hermitator's or
// one its owner added.
type Provider struct {
	ID, Name, Short, DefaultModel string
	Models                        []string
	// Custom is set for the owner's own providers.
	Custom bool
}

// OwnProvider describes one of a user's providers as a choice.
func OwnProvider(p *store.Provider) Provider {
	out := Provider{ID: CustomProvider(p.Name), Name: p.Name, Short: p.Name, Models: p.Models, Custom: true}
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
	if !slices.ContainsFunc(ProviderAPIs, func(a struct{ ID, Name string }) bool { return a.ID == p.API }) {
		return fmt.Errorf("choose the API the provider speaks")
	}
	u, err := url.Parse(strings.TrimSpace(p.BaseURL))
	if err != nil || u.Scheme != "https" || !ValidHost(u.Hostname()) || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("the base URL is the https address the API lives under, like https://api.example.com/v1")
	}
	// People paste the endpoint from the provider's docs; pi adds that part.
	path := strings.TrimRight(u.Path, "/")
	for _, endpoint := range []string{"/responses", "/chat/completions"} {
		path = strings.TrimSuffix(path, endpoint)
	}
	u.Path, u.RawPath = path, ""
	p.BaseURL = u.String()
	models := strings.FieldsFunc(strings.Join(p.Models, " "), func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' })
	p.Models = nil
	for _, id := range models {
		if !slices.Contains(p.Models, id) {
			p.Models = append(p.Models, id)
		}
	}
	if len(p.Models) == 0 || len(p.Models) > 50 || slices.ContainsFunc(p.Models, func(id string) bool { return len(id) > 200 }) {
		return fmt.Errorf("list the IDs of the models it serves, one per line, like qwen3.8-27b")
	}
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
