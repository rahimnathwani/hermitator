package vault

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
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
func (v *Vault) Providers(ctx context.Context, userID string) []catalog.Provider {
	var out []catalog.Provider
	for _, p := range catalog.PiProviders {
		p.Models = catalog.PiModels[p.ID]
		out = append(out, p)
	}
	own, _ := v.store.Providers(ctx, userID)
	for _, p := range own {
		out = append(out, catalog.OwnProvider(p))
	}
	return out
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
// models.json.
func (v *Vault) ownProviders(ctx context.Context, userID string, c *Credentials) []*store.Provider {
	all, _ := v.store.Providers(ctx, userID)
	var keyed []*store.Provider
	for _, p := range all {
		if key := v.Secret(ctx, userID, store.SecretProviderPrefix+p.Name); key != "" {
			c.Env[catalog.ProviderKeyEnv(p.Name)] = key
			keyed = append(keyed, p)
		}
	}
	if len(keyed) > 0 {
		c.Files = append(c.Files, piModelsFile(keyed))
	}
	return keyed
}

// piModelsFile describes providers the way pi's models.json does. The
// guest merges it into the file already there, so providers the agent
// added itself are kept.
func piModelsFile(providers []*store.Provider) turn.File {
	type model struct {
		ID            string   `json:"id"`
		API           string   `json:"api,omitempty"`
		BaseURL       string   `json:"baseUrl,omitempty"`
		Reasoning     bool     `json:"reasoning,omitempty"`
		Input         []string `json:"input,omitempty"`
		ContextWindow int      `json:"contextWindow,omitempty"`
	}
	type provider struct {
		BaseURL string  `json:"baseUrl"`
		API     string  `json:"api"`
		APIKey  string  `json:"apiKey"`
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
