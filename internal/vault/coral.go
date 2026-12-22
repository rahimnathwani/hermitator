package vault

import (
	"context"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// CoralBricksKeyEnv is the variable Coral Bricks' key reaches the sandbox as.
const CoralBricksKeyEnv = "CORALBRICKS_API_KEY"

// CoralBricksSettingsPath is where Coral Bricks' pi extension keeps its
// settings. hermitator pins its API surface to Chat Completions: on the
// Responses API the gateway turns an image in a tool result into its
// base64 text, which the model cannot see and which is billed a token
// per byte or so, so one screenshot can overflow the context window.
const CoralBricksSettingsPath = "~/.pi/agent/extensions/coralbricks.json"

const coralBricksSettings = `{"api": "chat-completions", "park": false}` + "\n"

// piModel is a model entry in pi's models.json.
type piModel struct {
	ID            string   `json:"id"`
	API           string   `json:"api,omitempty"`
	BaseURL       string   `json:"baseUrl,omitempty"`
	Reasoning     bool     `json:"reasoning,omitempty"`
	Input         []string `json:"input,omitempty"`
	ContextWindow int      `json:"contextWindow,omitempty"`
}

// AdoptCoralBricks moves users' own providers that point at Coral Bricks
// onto the built-in one, which knows its limits and prices: the key goes
// over (unless one is saved there already), agents follow with their
// models, and the old provider and its key are removed.
func (v *Vault) AdoptCoralBricks(ctx context.Context) error {
	users, err := v.store.Users(ctx)
	if err != nil {
		return err
	}
	for _, u := range users {
		own, _ := v.store.Providers(ctx, u.ID)
		for _, p := range own {
			if providerHost(p.BaseURL) != catalog.CoralBricksHost {
				continue
			}
			key := v.Secret(ctx, u.ID, store.SecretProviderPrefix+p.Name)
			if key != "" && v.Secret(ctx, u.ID, store.SecretCoralBricksKey) == "" {
				if err := v.PutSecret(ctx, u.ID, store.SecretCoralBricksKey, key); err != nil {
					return err
				}
			}
			if v.Secret(ctx, u.ID, store.SecretCoralBricksKey) == "" {
				continue // no key to move: leave it for its owner
			}
			agents, _ := v.store.Agents(ctx, u.ID)
			for _, a := range agents {
				if a.PiProvider != catalog.CustomProvider(p.Name) {
					continue
				}
				a.PiProvider = catalog.ProviderCoralBricks
				if err := v.store.UpdateAgentSettings(ctx, a); err != nil {
					return err
				}
				v.log.Info("moved agent to Coral Bricks", "agent", a.ID, "from", p.Name, "model", a.Model)
			}
			if err := v.DeleteProvider(ctx, u.ID, p.Name); err != nil {
				return err
			}
			v.log.Info("adopted a Coral Bricks provider", "user", u.ID, "provider", p.Name)
		}
	}
	return nil
}
