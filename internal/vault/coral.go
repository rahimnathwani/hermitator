package vault

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// CoralBricksKeyEnv is the variable Coral Bricks' key reaches the sandbox as.
const CoralBricksKeyEnv = "CORALBRICKS_API_KEY"

// coralLive is what Coral Bricks' GET /v1/models says of one model.
type coralLive struct {
	ID         string `json:"id"`
	Context    int    `json:"context_length"`
	Images     *bool  `json:"supports_image_input"`
	Reasoning  *bool  `json:"supports_reasoning"`
	ReasonInfo *struct {
		Efforts []string `json:"supported_efforts"`
	} `json:"reasoning"`
}

// coralCache keeps each key's model list for an hour: it says which
// models take images, which no published table does, and it changes
// rarely. A failed fetch is kept for a minute, so turns do not each wait
// on a gateway that is down.
type coralCache struct {
	mu      sync.Mutex
	entries map[string]coralEntry
	// url is the list's address; tests point it elsewhere.
	url string
}

type coralEntry struct {
	at     time.Time
	models []coralLive
	ok     bool
}

var coralClient = &http.Client{Timeout: 10 * time.Second}

// coralModels is Coral Bricks' live model list for a key, or false when
// it could not be read.
func (v *Vault) coralModels(ctx context.Context, key string) ([]coralLive, bool) {
	c := &v.coral
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[key]; ok && (time.Since(e.at) < time.Hour && e.ok || time.Since(e.at) < time.Minute) {
		return e.models, e.ok
	}
	models, err := fetchCoralModels(ctx, cmp.Or(c.url, catalog.CoralBricksBaseURL+"/models"), key)
	if err != nil {
		v.log.Warn("Coral Bricks model list", "err", err)
	} else {
		var images []string
		for _, m := range models {
			if m.Images != nil && *m.Images {
				images = append(images, m.ID)
			}
		}
		v.log.Info("Coral Bricks model list", "models", len(models), "take_images", strings.Join(images, " "))
	}
	if c.entries == nil {
		c.entries = map[string]coralEntry{}
	}
	c.entries[key] = coralEntry{time.Now(), models, err == nil}
	return models, err == nil
}

func fetchCoralModels(ctx context.Context, url, key string) ([]coralLive, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := coralClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /v1/models: %s", resp.Status)
	}
	var body struct {
		Data []coralLive `json:"data"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 4<<20)).Decode(&body); err != nil {
		return nil, fmt.Errorf("GET /v1/models: %w", err)
	}
	return body.Data, nil
}

// piModel is a model entry in pi's models.json.
type piModel struct {
	ID               string            `json:"id"`
	API              string            `json:"api,omitempty"`
	BaseURL          string            `json:"baseUrl,omitempty"`
	Reasoning        bool              `json:"reasoning,omitempty"`
	Input            []string          `json:"input,omitempty"`
	ContextWindow    int               `json:"contextWindow,omitempty"`
	MaxTokens        int               `json:"maxTokens,omitempty"`
	Cost             *piCost           `json:"cost,omitempty"`
	ThinkingLevelMap map[string]string `json:"thinkingLevelMap,omitempty"`
}

type piCost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
}

// coralThinking maps pi's thinking levels onto the efforts a model
// takes, rounding up, so xhigh and max are offered when it has them.
// Coral Bricks names DeepSeek's low, high and max.
func coralThinking(efforts []string) map[string]string {
	if len(efforts) == 0 {
		return nil
	}
	order := []string{"minimal", "low", "medium", "high", "xhigh", "max"}
	out := map[string]string{}
	for i, level := range order {
		for _, want := range order[i:] {
			if slices.Contains(efforts, want) {
				out[level] = want
				break
			}
		}
	}
	return out
}

// coralBricksModels are the models pi is told Coral Bricks serves: the
// live list when it can be read, with what it says of images, context and
// reasoning, priced from the catalogue; otherwise the catalogue alone,
// text only, since nothing then says which take images.
func (v *Vault) coralBricksModels(ctx context.Context, key string) []piModel {
	live, ok := v.coralModels(ctx, key)
	if !ok || len(live) == 0 {
		live = nil
		for _, m := range catalog.CoralBricksModels {
			live = append(live, coralLive{ID: m.ID})
		}
	}
	var out []piModel
	for _, l := range live {
		known, priced := catalog.CoralBricksModel(l.ID)
		md := piModel{ID: l.ID, Input: []string{"text"}, ContextWindow: catalog.CoralBricksContext, MaxTokens: catalog.CoralBricksOutput,
			Reasoning: known.Reasoning}
		if !priced && !ok {
			continue
		}
		if !priced {
			md.Reasoning = true // most of what it serves thinks
		}
		if l.Context > 0 {
			md.ContextWindow = l.Context
			md.MaxTokens = min(md.MaxTokens, l.Context/2)
		}
		if l.Images != nil && *l.Images {
			md.Input = []string{"text", "image"}
		}
		if l.Reasoning != nil {
			md.Reasoning = *l.Reasoning
		}
		if md.Reasoning {
			if l.ReasonInfo != nil && len(l.ReasonInfo.Efforts) > 0 {
				md.ThinkingLevelMap = coralThinking(l.ReasonInfo.Efforts)
			} else if strings.HasPrefix(l.ID, "deepseek-") {
				md.ThinkingLevelMap = coralThinking([]string{"low", "high", "max"})
			}
		}
		if priced {
			md.Cost = &piCost{Input: known.Input, Output: known.Output, CacheRead: known.CacheRead}
		}
		out = append(out, md)
	}
	return out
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
