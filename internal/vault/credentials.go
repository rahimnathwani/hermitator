package vault

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/turn"
)

// Credentials are what a turn gets from its owner's secrets.
type Credentials struct {
	Env   map[string]string
	Files []turn.File
	// Names are the user's own secrets, which the agent is told about.
	Names []string
	// GitHub is the account git and gh act as, if a token is set.
	GitHub string
	// Redact holds every secret value, kept out of what is sent or shown.
	Redact []string
	// Placeholders says the sandbox holds placeholders, not credentials.
	Placeholders bool
	// Model is what to run when the agent names none, for a provider
	// the harness has no default for.
	Model string
}

// For gathers what an agent's harness needs to talk to its model,
// or explains (in a chat-ready sentence) what is missing.
func (v *Vault) For(ctx context.Context, a *store.Agent) (Credentials, string) {
	c := Credentials{Env: map[string]string{}}
	settings := strings.TrimRight(v.publicURL, "/") + "/settings"
	switch a.Harness {
	case store.HarnessClaude:
		tok := v.Secret(ctx, a.UserID, store.SecretClaudeToken)
		if tok == "" {
			return c, "This agent runs Claude Code, but no Claude token is set up. Sign in with Claude at " + settings + "#claude, which works from your phone."
		}
		c.Env["CLAUDE_CODE_OAUTH_TOKEN"] = tok
	case store.HarnessAgy:
		tok := v.Secret(ctx, a.UserID, store.SecretAgyToken)
		if tok == "" {
			return c, "This agent runs Antigravity, but no Google account is signed in for it. Sign in at " + settings + "#antigravity"
		}
		c.Files = append(c.Files, turn.File{Path: turn.AgyTokenPath, Content: tok, Sync: true})
	case store.HarnessPi:
		auth := v.Secret(ctx, a.UserID, store.SecretPiAuth)
		if auth != "" {
			c.Files = append(c.Files, turn.File{Path: turn.PiAuthPath, Content: auth, Sync: true})
		}
		deepseek := v.Secret(ctx, a.UserID, store.SecretDeepSeekKey)
		openrouter := v.Secret(ctx, a.UserID, store.SecretOpenRouterKey)
		opencodeGo := v.Secret(ctx, a.UserID, store.SecretOpenCodeGoKey)
		if deepseek != "" {
			c.Env["DEEPSEEK_API_KEY"] = deepseek
		}
		if openrouter != "" {
			c.Env["OPENROUTER_API_KEY"] = openrouter
		}
		if opencodeGo != "" {
			c.Env["OPENCODE_API_KEY"] = opencodeGo
		}
		own := v.ownProviders(ctx, a.UserID, &c)
		if name, ok := catalog.CustomName(a.PiProvider); ok {
			i := slices.IndexFunc(own, func(p *store.Provider) bool { return p.Name == name })
			if i < 0 {
				return c, fmt.Sprintf("This agent uses pi with your provider %s, but it has been removed or has no API key. Add it again at %s, or choose another provider at %s/agents/%s/settings",
					name, settings, strings.TrimRight(v.publicURL, "/"), a.ID)
			}
			c.Model = catalog.OwnProvider(own[i]).DefaultModel
		}
		switch catalog.ProviderOrDefault(a.PiProvider) {
		case catalog.ProviderCodex:
			if !hasProvider(auth, catalog.ProviderCodex) {
				return c, "This agent uses pi with a ChatGPT subscription, but ChatGPT is not connected. Connect it at " + settings
			}
		case catalog.ProviderDeepSeek:
			if deepseek == "" {
				return c, "This agent uses pi with DeepSeek, but no DeepSeek API key is set. Add one at " + settings
			}
		case catalog.ProviderOpenRouter:
			if openrouter == "" {
				return c, "This agent uses pi with OpenRouter, but no OpenRouter API key is set. Add one at " + settings
			}
		case catalog.ProviderOpenCodeGo:
			if opencodeGo == "" {
				return c, "This agent uses pi with OpenCode Go, but no OpenCode Go API key is set. Add one at " + settings
			}
		case catalog.ProviderCoralBricks:
			if c.Env[CoralBricksKeyEnv] == "" {
				return c, "This agent uses pi with Coral Bricks, but no Coral Bricks API key is set. Add one at " + settings + "#coralbricks"
			}
		}
	}
	v.Extra(ctx, a, &c)
	return c, ""
}

// Extra adds the user's own secrets, GitHub and their commit
// identity to a turn, and lists every value to redact.
func (v *Vault) Extra(ctx context.Context, a *store.Agent, c *Credentials) {
	times, _ := v.store.SecretTimes(ctx, a.UserID)
	for name := range times {
		key, ok := strings.CutPrefix(name, store.SecretEnvPrefix)
		if !ok {
			continue
		}
		if val := v.Secret(ctx, a.UserID, name); val != "" {
			c.Env[key] = val
			c.Names = append(c.Names, key)
		}
	}
	sort.Strings(c.Names)
	if tok := v.Secret(ctx, a.UserID, store.SecretGitHubToken); tok != "" {
		c.Env["GH_TOKEN"], c.Env["GITHUB_TOKEN"] = tok, tok
		// git over https asks this helper, which answers from the
		// environment: the token is never written to the sandbox's disk.
		c.Env["GIT_CONFIG_COUNT"] = "1"
		c.Env["GIT_CONFIG_KEY_0"] = "credential.https://github.com.helper"
		c.Env["GIT_CONFIG_VALUE_0"] = `!f() { test "$1" = get && echo username=x-access-token && echo "password=$GH_TOKEN"; }; f`
		c.GitHub = "GitHub"
		if u, err := v.store.User(ctx, a.UserID); err == nil && u.GitHubLogin != "" {
			c.GitHub = "@" + u.GitHubLogin
		}
	}
	if u, err := v.store.User(ctx, a.UserID); err == nil && u.GitName != "" && u.GitEmail != "" {
		for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
			c.Env[k] = u.GitName
		}
		for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
			c.Env[k] = u.GitEmail
		}
	}
	for k, v := range c.Env {
		if !strings.HasPrefix(k, "GIT_") {
			c.Redact = append(c.Redact, v)
		}
	}
	for _, f := range c.Files {
		// pi's models.json names its keys rather than holding them, and its
		// long strings are URLs and model IDs the agent may well mention.
		if f.Path == turn.PiModelsPath {
			continue
		}
		c.Redact = append(c.Redact, secretStrings(f.Content)...)
	}
}

// secretStrings picks the long string values out of a JSON credentials
// file: tokens, not field names or short settings.
func secretStrings(doc string) []string {
	var v any
	if json.Unmarshal([]byte(doc), &v) != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for _, e := range x {
				walk(e)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		case string:
			if len(x) >= 20 {
				out = append(out, x)
			}
		}
	}
	walk(v)
	return out
}

// Redactor replaces secret values in text with a marker.
type Redactor []string

// NewRedactor redacts values long enough not to hit ordinary words.
func NewRedactor(values []string) Redactor {
	var r Redactor
	for _, v := range values {
		if len(v) >= 8 { // shorter ones would hit ordinary words
			r = append(r, v)
		}
	}
	// Longest first, so a secret that contains another is caught whole.
	sort.Slice(r, func(i, j int) bool { return len(r[i]) > len(r[j]) })
	return r
}

// Apply replaces every secret in s.
func (r Redactor) Apply(s string) string {
	for _, v := range r {
		s = strings.ReplaceAll(s, v, "[secret removed]")
	}
	return s
}

func hasProvider(authJSON, provider string) bool {
	var auth map[string]json.RawMessage
	if json.Unmarshal([]byte(authJSON), &auth) != nil {
		return false
	}
	_, ok := auth[provider]
	return ok
}

// SyncFile stores credential files the harness rewrote during a turn
// (pi and Antigravity refresh their OAuth tokens in place).
func (v *Vault) SyncFile(ctx context.Context, userID string, ev turn.Event) {
	if ev.Path == turn.AgyTokenPath && json.Valid([]byte(ev.Content)) {
		if err := v.PutSecret(ctx, userID, store.SecretAgyToken, ev.Content); err != nil {
			v.log.Error("store refreshed Antigravity credentials", "user", userID, "err", err)
		}
		return
	}
	if ev.Path != turn.PiAuthPath || !json.Valid([]byte(ev.Content)) {
		return
	}
	if err := v.PutSecret(ctx, userID, store.SecretPiAuth, v.RestorePiAuth(ctx, userID, ev.Content)); err != nil {
		v.log.Error("store refreshed pi credentials", "user", userID, "err", err)
	}
}

// MergePiCredential stores one provider's entry in a user's pi
// credentials, keeping the others.
func (v *Vault) MergePiCredential(ctx context.Context, userID, provider string, cred json.RawMessage) error {
	auth := map[string]json.RawMessage{}
	if current := v.Secret(ctx, userID, store.SecretPiAuth); current != "" {
		if err := json.Unmarshal([]byte(current), &auth); err != nil {
			return fmt.Errorf("stored pi credentials are corrupt: %w", err)
		}
	}
	auth[provider] = cred
	b, err := json.MarshalIndent(auth, "", "  ")
	if err != nil {
		return err
	}
	return v.PutSecret(ctx, userID, store.SecretPiAuth, string(b))
}

// HasPiProvider reports whether a user's pi credentials include provider.
func (v *Vault) HasPiProvider(ctx context.Context, userID, provider string) bool {
	return hasProvider(v.Secret(ctx, userID, store.SecretPiAuth), provider)
}

// DisconnectPiProvider removes one provider from a user's pi credentials.
func (v *Vault) DisconnectPiProvider(ctx context.Context, userID, provider string) error {
	current := v.Secret(ctx, userID, store.SecretPiAuth)
	if current == "" {
		return nil
	}
	auth := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(current), &auth); err != nil {
		return v.PutSecret(ctx, userID, store.SecretPiAuth, "")
	}
	delete(auth, provider)
	if len(auth) == 0 {
		return v.PutSecret(ctx, userID, store.SecretPiAuth, "")
	}
	b, _ := json.MarshalIndent(auth, "", "  ")
	return v.PutSecret(ctx, userID, store.SecretPiAuth, string(b))
}

// Everyone redacts every user's stored secrets, for text that may
// mention anyone's, such as the server's log.
func (v *Vault) Everyone(ctx context.Context) Redactor {
	users, _ := v.store.Users(ctx)
	var values []string
	for _, u := range users {
		times, _ := v.store.SecretTimes(ctx, u.ID)
		for name := range times {
			val := v.Secret(ctx, u.ID, name)
			if val == "" {
				continue
			}
			values = append(values, val)
			values = append(values, secretStrings(val)...)
		}
	}
	return NewRedactor(values)
}

// tokenPattern catches credentials by their shape, for any the store does
// not hold: an agent's own key that ended up in an error message, say.
var tokenPattern = regexp.MustCompile(`\b(sk-ant-[A-Za-z0-9_-]{8,}|sk-[A-Za-z0-9_-]{20,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[abprs]-[A-Za-z0-9-]{10,})`)

// RedactTokens removes anything shaped like a well-known credential.
func RedactTokens(s string) string { return tokenPattern.ReplaceAllString(s, "[secret removed]") }
