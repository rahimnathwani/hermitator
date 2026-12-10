package vault

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/rahimnathwani/hermitator/internal/secrets"
	"github.com/rahimnathwani/hermitator/internal/store"
)

type env struct {
	v    *Vault
	st   *store.Store
	user *store.User
}

func setup(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, _ := secrets.New(make([]byte, secrets.KeySize))
	user := &store.User{Email: "a@example.com", PasswordHash: "x", Role: store.RoleUser}
	if err := st.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	return &env{v: New(st, box, nil, "https://hermitator.example.com", slog.New(slog.DiscardHandler)), st: st, user: user}
}
