package catalog

// Coral Bricks (coralbricks.ai) serves open models over OpenAI's and
// Anthropic's APIs. pi has no entry for it, so hermitator writes one into
// models.json, with what pi cannot guess for a model it does not know:
// the context window (1M tokens on every model; pi assumes 128k), the
// output limit (pi assumes 16k, which a thinking model can spend before
// writing a word) and prices, without which turns count as $0 against
// spending limits.

// ProviderCoralBricks is Coral Bricks' provider ID in pi's models.json.
const ProviderCoralBricks = "coralbricks"

// CoralBricksBaseURL is where its OpenAI-compatible API lives.
const CoralBricksBaseURL = "https://inference.coralbricks.ai/v1"

// CoralBricksHost is the host its key may be sent to.
const CoralBricksHost = "inference.coralbricks.ai"

// CoralBricksContext is every model's context window, and CoralBricksOutput
// the output limit pi is given: the gateway's own default when a request
// sets none.
const (
	CoralBricksContext = 1_048_576
	CoralBricksOutput  = 131_072
)

// CoralModel is one of Coral Bricks' chat models, priced in US dollars
// per million tokens.
type CoralModel struct {
	ID                       string
	Input, CacheRead, Output float64
	// Reasoning is whether it takes a reasoning effort. The live list
	// (GET /v1/models) says so when it can be read; this is the fallback.
	Reasoning bool
}

// CoralBricksModels are its chat models and list prices, as published
// on 2026-12-22 (coralbricks.ai/api/public/models). A model missing here
// still runs, at $0.
var CoralBricksModels = []CoralModel{
	{"deepseek-v4.1-flash", 0.19, 0.008, 0.6, true},
	{"deepseek-v4.1-flash-fast", 0.45, 0.009, 1.8, true},
	{"deepseek-v4.1-flash-value", 0.005, 0.00225, 0.22, true},
	{"deepseek-v4.1-flash-abliterated", 0.29, 0.029, 0.99, true},
	{"deepseek-v4.1-flash-abliterated-fast", 0.6, 0.06, 1.99, true},
	{"deepseek-v4.1-flash-abliterated-value", 0.1, 0.013, 0.4, true},
	{"qwen4-35b-a3b", 0.054, 0.0027, 0.324, true},
	{"qwen4-35b-a3b-fast", 0.105, 0.005, 0.63, true},
	{"qwen4-35b-a3b-value", 0.03, 0.0015, 0.18, true},
	{"qwen4-35b-a3b-abliterated", 0.04, 0.005, 0.15, true},
	{"qwen4-35b-a3b-abliterated-fast", 0.07, 0.00875, 0.2625, true},
	{"qwen4-35b-a3b-abliterated-value", 0.03, 0.00375, 0.1125, true},
	{"amazon-ergo-1.0", 0.8, 0.024, 2.4, false},
	{"amazon-ergo-1.0-value", 0.3, 0.009, 0.9, false},
}

// CoralBricksModel looks a model up in CoralBricksModels.
func CoralBricksModel(id string) (CoralModel, bool) {
	for _, m := range CoralBricksModels {
		if m.ID == id {
			return m, true
		}
	}
	return CoralModel{}, false
}

func coralBricksIDs() []string {
	ids := make([]string, len(CoralBricksModels))
	for i, m := range CoralBricksModels {
		ids[i] = m.ID
	}
	return ids
}
