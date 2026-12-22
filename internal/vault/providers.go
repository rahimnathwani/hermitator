package vault

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/turn"
)

// Users' own providers reach pi through its models.json. Each is an entry
// there named "custom-NAME", so it cannot collide with a provider pi has
// built in, and its apiKey names an environment variable: the file holds
// nothing secret, and the key travels in the turn's environment like
// DeepSeek's does.

// Providers lists the pi providers a user can choose, theirs last.
// known gives the models pi lists for one of hermitator's providers in the
// image the choice is for (see catalog.PiChoices).
func (v *Vault) Providers(ctx context.Context, userID string, known func(provider string) []string) []catalog.Provider {
	extra, _ := v.store.AllExtraModels(ctx, userID)
	var out []catalog.Provider
	for _, p := range catalog.PiProviders {
		var mine []string
		if e := extra[p.ID]; e != nil {
			mine = e.Models
		}
		p.Models, p.All = catalog.PiChoices(p.ID, known(p.ID), mine)
		out = append(out, p)
	}
	own, _ := v.store.Providers(ctx, userID)
	for _, p := range own {
		out = append(out, catalog.OwnProvider(p))
	}
	return out
}

// Ready says which of Claude Code, Antigravity and the pi providers a
// user has a login or key for, keyed by harness or pi provider ID.
func (v *Vault) Ready(ctx context.Context, userID string) map[string]bool {
	times, _ := v.store.SecretTimes(ctx, userID)
	has := func(name string) bool { _, ok := times[name]; return ok }
	ready := map[string]bool{
		store.HarnessClaude:         has(store.SecretClaudeToken),
		store.HarnessAgy:            has(store.SecretAgyToken),
		catalog.ProviderCodex:       v.HasPiProvider(ctx, userID, catalog.ProviderCodex),
		catalog.ProviderDeepSeek:    has(store.SecretDeepSeekKey),
		catalog.ProviderOpenRouter:  has(store.SecretOpenRouterKey),
		catalog.ProviderOpenCodeGo:  has(store.SecretOpenCodeGoKey),
		catalog.ProviderCoralBricks: has(store.SecretCoralBricksKey),
	}
	for name := range times {
		if own, ok := strings.CutPrefix(name, store.SecretProviderPrefix); ok {
			ready[catalog.CustomProvider(own)] = true
		}
	}
	return ready
}

// SaveExtraModels replaces the models a user added to one of hermitator's
// pi providers, from a Models box; an empty one removes them.
func (v *Vault) SaveExtraModels(ctx context.Context, userID, provider, text string) error {
	if provider == catalog.ProviderCoralBricks || !slices.ContainsFunc(catalog.PiProviders, func(p catalog.Provider) bool { return p.ID == provider }) {
		return fmt.Errorf("no such provider")
	}
	models, apis, err := catalog.ParseModels(text, "")
	if err != nil {
		return err
	}
	return v.store.PutExtraModels(ctx, &store.ExtraModels{UserID: userID, Provider: provider, Models: models, ModelAPIs: apis})
}

// SaveProvider adds or replaces one of a user's providers. An empty key
// keeps the one saved before; a new provider needs one.
func (v *Vault) SaveProvider(ctx context.Context, p *store.Provider, key string) error {
	if err := catalog.CleanProvider(p); err != nil {
		return err
	}
	secret := store.SecretProviderPrefix + p.Name
	if key == "" && v.Secret(ctx, p.UserID, secret) == "" {
		return fmt.Errorf("paste the provider's API key")
	}
	if strings.ContainsAny(key, " \t\r\n") {
		return fmt.Errorf("that does not look like an API key: it contains whitespace")
	}
	if old, err := v.store.Provider(ctx, p.UserID, p.Name); err == nil {
		p.CreatedAt = old.CreatedAt
	}
	if err := v.store.PutProvider(ctx, p); err != nil {
		return err
	}
	if key != "" {
		if err := v.PutSecret(ctx, p.UserID, secret, key); err != nil {
			return err
		}
	}
	v.ForgetSecrets(p.UserID)
	return nil
}

// DeleteProvider removes one of a user's providers and its key.
func (v *Vault) DeleteProvider(ctx context.Context, userID, name string) error {
	if err := v.store.DeleteProvider(ctx, userID, name); err != nil {
		return err
	}
	v.ForgetSecrets(userID)
	return nil
}

// ownProviders adds the user's providers that have a key to a pi turn's
// credentials: the keys to its environment, and their entries to pi's
// models.json, with the models they added to hermitator's providers. The
// file goes with every pi turn, so removing the last of either reaches
// the sandbox too.
func (v *Vault) ownProviders(ctx context.Context, userID string, c *Credentials) []*store.Provider {
	all, _ := v.store.Providers(ctx, userID)
	var keyed []*store.Provider
	for _, p := range all {
		if key := v.Secret(ctx, userID, store.SecretProviderPrefix+p.Name); key != "" {
			c.Env[catalog.ProviderKeyEnv(p.Name)] = key
			keyed = append(keyed, p)
		}
	}
	extra, _ := v.store.AllExtraModels(ctx, userID)
	// Coral Bricks' pi extension registers its models and reads the key
	// from the environment; the harness loads it for turns on it.
	if key := v.Secret(ctx, userID, store.SecretCoralBricksKey); key != "" {
		c.Env[CoralBricksKeyEnv] = key
		c.Files = append(c.Files, turn.File{Path: CoralBricksSettingsPath, Content: coralBricksSettings})
	}
	c.Files = append(c.Files, piModelsFile(keyed, extra))
	return keyed
}

// piModelsFile describes providers the way pi's models.json does. The
// guest merges it into the file already there, so providers the agent
// added itself are kept.
//
// A model added to one of hermitator's providers goes under pi's own name
// for it, with no base URL: pi takes it, and anything else unset, from a
// model it lists there on the same API.
func piModelsFile(providers []*store.Provider, extra map[string]*store.ExtraModels) turn.File {
	type model = piModel
	type provider struct {
		BaseURL string  `json:"baseUrl,omitempty"`
		API     string  `json:"api,omitempty"`
		APIKey  string  `json:"apiKey,omitempty"`
		Models  []model `json:"models"`
	}
	doc := struct {
		Providers map[string]provider `json:"providers"`
	}{map[string]provider{}}
	for _, p := range providers {
		e := provider{BaseURL: p.BaseURL, API: p.API, APIKey: "$" + catalog.ProviderKeyEnv(p.Name)}
		for _, id := range p.Models {
			md := model{ID: id, Reasoning: p.Reasoning, ContextWindow: p.ContextWindow}
			if api := p.ModelAPI(id); api != p.API {
				md.API = api
			}
			if base := catalog.ModelBaseURL(p, id); base != p.BaseURL {
				md.BaseURL = base
			}
			if p.Images {
				md.Input = []string{"text", "image"}
			}
			e.Models = append(e.Models, md)
		}
		doc.Providers[catalog.CustomProvider(p.Name)] = e
	}
	for id, x := range extra {
		if id == catalog.ProviderCoralBricks {
			continue // its extension lists them
		}
		var e provider
		for _, m := range x.Models {
			// Models new enough that pi does not list them nearly all think;
			// unset, pi would ignore the Thinking setting for them.
			e.Models = append(e.Models, model{ID: m, API: x.ModelAPIs[m], Reasoning: true})
		}
		doc.Providers[id] = e
	}
	b, _ := json.MarshalIndent(doc, "", "  ")
	return turn.File{Path: turn.PiModelsPath, Content: string(b)}
}

// providerHost is the host a provider's key may be sent to.
func providerHost(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
