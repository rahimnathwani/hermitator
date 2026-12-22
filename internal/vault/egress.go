package vault

import (
	"context"
	"net/netip"
	"sync"
	"time"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/egress"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/turn"
)

// Keeping credentials out of sandboxes. With the egress proxy on for a
// user, their agents hold placeholders; the proxy swaps in the real
// values on the way to each credential's own hosts, so an agent that is
// tricked into sending its environment somewhere sends nothing of use.

// builtinCredential is a credential hermitator knows the hosts of.
type builtinCredential struct {
	secret string   // store name
	env    []string // variables it reaches the sandbox as
	prefix string   // keeps the placeholder looking like the real thing
	hosts  []string
}

var builtinCredentials = []builtinCredential{
	{store.SecretClaudeToken, []string{"CLAUDE_CODE_OAUTH_TOKEN"}, "sk-ant-oat01-", []string{"api.anthropic.com"}},
	{store.SecretDeepSeekKey, []string{"DEEPSEEK_API_KEY"}, "sk-", []string{"api.deepseek.com"}},
	{store.SecretOpenRouterKey, []string{"OPENROUTER_API_KEY"}, "sk-or-v1-", []string{"openrouter.ai"}},
	{store.SecretOpenCodeGoKey, []string{"OPENCODE_API_KEY"}, "sk-", []string{"opencode.ai"}},
	{store.SecretCoralBricksKey, []string{CoralBricksKeyEnv}, "cb_", []string{catalog.CoralBricksHost}},
	{store.SecretGitHubToken, []string{"GH_TOKEN", "GITHUB_TOKEN"}, "gho_", []string{"github.com", "api.github.com", "uploads.github.com", "codeload.github.com"}},
}

// UsePlaceholders swaps the turn's credentials for placeholders when the
// owner keeps them out of the sandbox and the sandbox trusts the proxy.
func (v *Vault) UsePlaceholders(ctx context.Context, ag *store.Agent, trusts bool, c *Credentials) {
	if !v.Proxied() || !trusts {
		return
	}
	u, err := v.store.User(ctx, ag.UserID)
	if err != nil || !u.Egress {
		return
	}
	if err := v.refreshCodex(ctx, u.ID); err != nil {
		v.log.Warn("ChatGPT token refresh", "user", u.ID, "err", err)
	}
	for _, s := range v.egressSecrets(ctx, u) {
		for k, v := range c.Env {
			if v == s.Value {
				c.Env[k] = s.Placeholder
			}
		}
	}
	for i, f := range c.Files {
		if f.Path == turn.PiAuthPath {
			c.Files[i].Content = v.SandboxPiAuth(u.ID, f.Content)
		}
	}
	c.Placeholders = true
}

type egressCache struct {
	mu      sync.Mutex
	entries map[string]egressEntry
}

type egressEntry struct {
	at      time.Time
	secrets []egress.Secret
}

// EgressSecrets is the proxy's Resolver: the secrets of the agent at an
// address, or none for an agent whose owner has the proxy off.
func (v *Vault) EgressSecrets(ctx context.Context, from netip.Addr) ([]egress.Secret, bool) {
	ag, err := v.store.AgentByIP(ctx, from.String())
	if err != nil {
		return nil, false
	}
	u, err := v.store.User(ctx, ag.UserID)
	if err != nil {
		return nil, false
	}
	if !u.Egress {
		return nil, true
	}
	v.refreshCodex(ctx, u.ID)
	return v.egressSecrets(ctx, u), true
}

func (v *Vault) egressSecrets(ctx context.Context, u *store.User) []egress.Secret {
	v.egress.mu.Lock()
	defer v.egress.mu.Unlock()
	if e, ok := v.egress.entries[u.ID]; ok && time.Since(e.at) < 30*time.Second {
		return e.secrets
	}
	var out []egress.Secret
	for _, b := range builtinCredentials {
		if val := v.Secret(ctx, u.ID, b.secret); val != "" {
			out = append(out, egress.Secret{Name: b.secret, Value: val, Hosts: b.hosts,
				Placeholder: egress.Placeholder(v.egressKey, u.ID, b.secret, b.prefix)})
		}
	}
	out = append(out, v.codexSecrets(ctx, u.ID)...)
	own, _ := v.store.Providers(ctx, u.ID)
	for _, p := range own {
		name := store.SecretProviderPrefix + p.Name
		if val := v.Secret(ctx, u.ID, name); val != "" && providerHost(p.BaseURL) != "" {
			out = append(out, egress.Secret{Name: name, Value: val, Hosts: []string{providerHost(p.BaseURL)},
				Placeholder: egress.Placeholder(v.egressKey, u.ID, name, "")})
		}
	}
	hosts, _ := v.store.SecretHosts(ctx, u.ID)
	for name, hs := range hosts {
		if val := v.Secret(ctx, u.ID, store.SecretEnvPrefix+name); val != "" && len(hs) > 0 {
			out = append(out, egress.Secret{Name: name, Value: val, Hosts: hs,
				Placeholder: egress.Placeholder(v.egressKey, u.ID, store.SecretEnvPrefix+name, "")})
		}
	}
	if v.egress.entries == nil {
		v.egress.entries = map[string]egressEntry{}
	}
	v.egress.entries[u.ID] = egressEntry{time.Now(), out}
	return out
}

// ForgetSecrets drops the proxy's cached secrets for a user, after a
// credential changes.
func (v *Vault) ForgetSecrets(userID string) {
	v.egress.mu.Lock()
	delete(v.egress.entries, userID)
	v.egress.mu.Unlock()
}
