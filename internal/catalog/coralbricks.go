package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Coral Bricks (coralbricks.ai) serves open models over OpenAI's and
// Anthropic's APIs. pi has no entry for it; Coral Bricks' own pi
// extension, which hermitator ships to every sandbox, adds one with the
// live model list, limits and prices.

// ProviderCoralBricks is Coral Bricks' provider ID in pi.
const ProviderCoralBricks = "coralbricks"

// CoralBricksHost is the host its key may be sent to.
const CoralBricksHost = "inference.coralbricks.ai"

// CoralBricksModelsURL lists the models Coral Bricks serves. It needs no
// key, so the host can read it without touching anyone's secrets.
const CoralBricksModelsURL = "https://" + CoralBricksHost + "/v1/models"

// coralBricksFallback are the chat models as Coral Bricks listed them on
// 2026-12-22, for until the live list has been read.
var coralBricksFallback = []string{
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

// coralBricksLive is the last list read from CoralBricksModelsURL. The
// extension in each sandbox reads the list itself; this copy is only so
// /model can number new models and not warn about them. It is refreshed
// in the background, so a chat command or a page never waits on Coral
// Bricks.
var coralBricksLive struct {
	mu  sync.Mutex
	ids []string
}

// CoralBricksModels are the chat models Coral Bricks serves: the live
// list once it has been read, else the one hermitator shipped with.
func CoralBricksModels() []string {
	coralBricksLive.mu.Lock()
	defer coralBricksLive.mu.Unlock()
	if coralBricksLive.ids != nil {
		return slices.Clone(coralBricksLive.ids)
	}
	return slices.Clone(coralBricksFallback)
}

// WatchCoralBricks reads Coral Bricks' model list now and then hourly
// until ctx ends. A failed read keeps the list it had and tries again in
// five minutes.
func WatchCoralBricks(ctx context.Context, log *slog.Logger) {
	client := &http.Client{Timeout: 15 * time.Second}
	for {
		wait := time.Hour
		ids, err := FetchCoralBricksModels(ctx, client, CoralBricksModelsURL)
		if err != nil {
			log.Warn("Coral Bricks model list", "err", err)
			wait = 5 * time.Minute
		} else {
			setCoralBricksModels(ids)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// modelIDRE is what a model ID read from a provider may look like: it
// reaches pi's command line and chat messages.
var modelIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,99}$`)

func setCoralBricksModels(ids []string) {
	coralBricksLive.mu.Lock()
	coralBricksLive.ids = ids
	coralBricksLive.mu.Unlock()
}

// FetchCoralBricksModels reads the chat models from a Coral Bricks model
// list, sorted. Without a key the list names them "coralbricks/ID"; pi
// and its extension know them as ID. An empty list is an error, so a
// glitch cannot leave /model with nothing to offer.
func FetchCoralBricksModels(ctx context.Context, client *http.Client, url string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	var body struct {
		Data []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"data"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 4<<20)).Decode(&body); err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err)
	}
	var ids []string
	for _, m := range body.Data {
		id := strings.TrimPrefix(m.ID, ProviderCoralBricks+"/")
		if m.Type != "" && m.Type != "chat" || !modelIDRE.MatchString(id) || slices.Contains(ids, id) {
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("GET %s: no chat models", url)
	}
	slices.Sort(ids)
	return ids, nil
}
