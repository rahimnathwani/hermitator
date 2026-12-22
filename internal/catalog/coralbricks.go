package catalog

// Coral Bricks (coralbricks.ai) serves open models over OpenAI's and
// Anthropic's APIs. pi has no entry for it; Coral Bricks' own pi
// extension, which hermitator ships to every sandbox, adds one with the
// live model list, limits and prices.

// ProviderCoralBricks is Coral Bricks' provider ID in pi.
const ProviderCoralBricks = "coralbricks"

// CoralBricksHost is the host its key may be sent to.
const CoralBricksHost = "inference.coralbricks.ai"

// CoralBricksModels are the chat models /model offers by number, as Coral
// Bricks listed them on 2026-12-22. Any model the gateway serves can be
// picked by name: the extension takes its list from the gateway.
var CoralBricksModels = []string{
	"deepseek-v4.1-flash",
	"deepseek-v4.1-flash-fast",
	"deepseek-v4.1-flash-value",
	"deepseek-v4.1-flash-abliterated",
	"deepseek-v4.1-flash-abliterated-fast",
	"deepseek-v4.1-flash-abliterated-value",
	"qwen4-35b-a3b",
	"qwen4-35b-a3b-fast",
	"qwen4-35b-a3b-value",
	"qwen4-35b-a3b-abliterated",
	"qwen4-35b-a3b-abliterated-fast",
	"qwen4-35b-a3b-abliterated-value",
	"amazon-ergo-1.0",
	"amazon-ergo-1.0-value",
}
