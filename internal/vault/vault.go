// Package vault keeps users' secrets and builds from them what a turn
// needs: the environment and files that let a harness reach its model,
// the values to redact from what agents say, and the placeholders the
// egress proxy swaps for real credentials. It decrypts with the master
// key's box and stores through the store; it never touches a sandbox.
package vault

import (
	"context"
	"log/slog"

	"github.com/rahimnathwani/hermitator/internal/secrets"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// Vault is safe for concurrent use.
type Vault struct {
	store *store.Store
	box   *secrets.Box
	log   *slog.Logger
	// egressKey derives credential placeholders; empty when the egress
	// proxy does not run on this host.
	egressKey []byte
	// publicURL is the web UI's address, for the settings links in
	// explanations of what is missing.
	publicURL string

	egress egressCache
	codex  codexState
	coral  coralCache
}

// New returns a vault. egressKey is empty when the egress proxy is off.
func New(st *store.Store, box *secrets.Box, egressKey []byte, publicURL string, log *slog.Logger) *Vault {
	return &Vault{store: st, box: box, log: log, egressKey: egressKey, publicURL: publicURL}
}

// Proxied says whether the egress proxy runs on this host.
func (v *Vault) Proxied() bool { return len(v.egressKey) > 0 }

// Secret returns a user's decrypted secret, or "" if it is unset.
func (v *Vault) Secret(ctx context.Context, userID, name string) string {
	ct, err := v.store.Secret(ctx, userID, name)
	if err != nil {
		return ""
	}
	pt, err := v.box.Open(userID, name, ct)
	if err != nil {
		v.log.Error("secret failed to decrypt; was the master key changed?", "user", userID, "secret", name)
		return ""
	}
	return string(pt)
}

// PutSecret encrypts and stores a user's secret. An empty value deletes it.
func (v *Vault) PutSecret(ctx context.Context, userID, name, value string) error {
	if value == "" {
		return v.store.DeleteSecret(ctx, userID, name)
	}
	return v.store.PutSecret(ctx, userID, name, v.box.Seal(userID, name, []byte(value)))
}
