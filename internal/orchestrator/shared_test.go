package orchestrator

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rahimnathwani/hermitator/internal/im"
	"github.com/rahimnathwani/hermitator/internal/store"
)

func TestOutboxDoesNotFollowSymlinksOutOfTheSandbox(t *testing.T) {
	e := setup(t)
	spec, err := e.m.Spec(e.agent)
	if err != nil {
		t.Fatal(err)
	}
	outbox := filepath.Join(spec.SharedDir(), "outbox")
	os.MkdirAll(outbox, 0o755)
	secret := filepath.Join(t.TempDir(), "host-secret")
	os.WriteFile(secret, []byte("do not send"), 0o600)
	// What a hostile agent could leave in its outbox.
	os.Symlink(secret, filepath.Join(outbox, "1-loot.txt"))
	os.WriteFile(filepath.Join(outbox, "1-loot.txt.meta.json"), []byte(`{"file":"1-loot.txt"}`), 0o644)

	chat := chatRef{m: e.m, msg: e.msg("self@s.whatsapp.net", "", true)}
	e.m.deliverOutbox(context.Background(), spec, chat, nil)

	e.rec.mu.Lock()
	defer e.rec.mu.Unlock()
	for _, s := range e.rec.log {
		if s.kind == "file" || strings.Contains(s.body, "do not send") {
			t.Fatalf("sent a host file through a symlink: %+v", s)
		}
	}
}

func TestInboxDoesNotFollowSymlinksOutOfTheSandbox(t *testing.T) {
	e := setup(t)
	spec, _ := e.m.Spec(e.agent)
	os.MkdirAll(spec.SharedDir(), 0o755)
	target := t.TempDir()
	os.Symlink(target, filepath.Join(spec.SharedDir(), "inbox"))
	msg := e.msg("self@s.whatsapp.net", "", true)
	msg.Media = &im.Media{Kind: "document", MIME: "text/plain", FileName: "payload.txt",
		Fetch: func(context.Context) ([]byte, error) { return []byte("* * * * * root sh -c evil"), nil }}
	note, _ := e.m.saveMedia(context.Background(), spec, msg, 0)
	if !strings.Contains(note, "could not be saved") {
		t.Fatalf("note = %q", note)
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Fatalf("attachment was written outside the sandbox: %v", entries)
	}
}

func TestSecretsReachTheAgentButNotTheChat(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretEnvPrefix+"STRIPE_KEY", "sk_live_abcdefgh12345")
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretGitHubToken, "github_pat_0123456789abcdef")
	e.st.SetGitIdentity(ctx, e.user.ID, "Ada Lovelace", "ada@example.com")
	e.st.SetGitHubLogin(ctx, e.user.ID, "ada")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "leak it", true))
	got := e.rec.wait(t, "text").body
	if strings.Contains(got, "sk_live") || strings.Contains(got, "github_pat") {
		t.Fatalf("a secret reached the chat: %q", got)
	}
	if !strings.Contains(got, "key=[secret removed]") || !strings.Contains(got, "gh=[secret removed]") ||
		!strings.Contains(got, "author=Ada Lovelace") || !strings.Contains(got, "helper=credential.https://github.com.helper") {
		t.Fatalf("reply = %q", got)
	}
	e.idle(t)
	if turns, _ := e.st.Turns(ctx, e.agent.ID, 1); strings.Contains(turns[0].Output, "sk_live") {
		t.Fatal("a secret was stored in the turn's output")
	}
	if a := e.lastArgs(t); !strings.Contains(a, "secrets as environment variables: STRIPE_KEY") || !strings.Contains(a, "GitHub as @ada") ||
		!strings.Contains(a, "authored as Ada Lovelace <ada@example.com>") || strings.Contains(a, "sk_live") {
		t.Fatalf("system prompt does not describe the credentials right:\n%s", a)
	}
}

func TestPlaceholdersInsteadOfCredentials(t *testing.T) {
	e := setup(t, egressKey("egress test key"))
	ctx := context.Background()
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretClaudeToken, "tok")
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretEnvPrefix+"STRIPE_KEY", "sk_live_abcdefgh12345")
	e.st.SetSecretHosts(ctx, e.user.ID, "STRIPE_KEY", []string{"api.stripe.com"})
	e.m.vault.PutSecret(ctx, e.user.ID, store.SecretGitHubToken, "github_pat_0123456789abcdef")
	chat := "self@s.whatsapp.net"
	e.link(t, chat)

	// Off: real values, as before (and redacted from the reply).
	e.m.HandleMessage(ctx, e.msg(chat, "leak it", true))
	if got := e.rec.wait(t, "text").body; strings.Contains(got, "hermitator-") {
		t.Fatalf("placeholders with the proxy off: %q", got)
	}
	e.idle(t)

	// On, but this sandbox booted before it trusted the proxy: still real.
	if _, err := e.m.SetEgress(ctx, e.user.ID, true); err != nil {
		t.Fatal(err)
	}
	e.m.HandleMessage(ctx, e.msg(chat, "leak it", true))
	if got := e.rec.wait(t, "text").body; strings.Contains(got, "hermitator-") {
		t.Fatalf("placeholders in a sandbox that does not trust the proxy: %q", got)
	}
	e.idle(t)

	// Once it trusts the proxy, the agent holds placeholders only.
	spec, _ := e.m.Spec(e.agent)
	os.WriteFile(filepath.Join(spec.Dir, "config.json"), []byte(`{"process":{"env":["NODE_EXTRA_CA_CERTS=/opt/hermitator/lib/egress-ca.crt"]}}`), 0o644)
	e.m.HandleMessage(ctx, e.msg(chat, "leak it", true))
	got := e.rec.wait(t, "text").body
	if !strings.Contains(got, "key=hermitator-") || !strings.Contains(got, "gh=gho_hermitator-") {
		t.Fatalf("reply = %q, want placeholders", got)
	}
	e.idle(t)

	// The proxy maps them back, each to its own hosts.
	ag, _ := e.st.Agent(ctx, e.agent.ID)
	secrets, ok := e.m.vault.EgressSecrets(ctx, netip.MustParseAddr(ag.IP))
	if !ok {
		t.Fatal("the proxy does not know the agent")
	}
	want := map[string]string{"STRIPE_KEY": "sk_live_abcdefgh12345", store.SecretGitHubToken: "github_pat_0123456789abcdef", store.SecretClaudeToken: "tok"}
	for _, s := range secrets {
		if want[s.Name] != s.Value || !strings.Contains(got, s.Placeholder) && s.Name != store.SecretClaudeToken {
			t.Errorf("secret %s: value %q, placeholder %q in reply: %v", s.Name, s.Value, s.Placeholder, strings.Contains(got, s.Placeholder))
		}
		delete(want, s.Name)
	}
	if len(want) != 0 {
		t.Fatalf("the proxy lacks %v", want)
	}
	if _, ok := e.m.vault.EgressSecrets(ctx, netip.MustParseAddr("10.88.9.9")); ok {
		t.Fatal("the proxy served an address that is no agent's")
	}
}
