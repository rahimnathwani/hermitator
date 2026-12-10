package orchestrator

import (
	"context"
	"encoding/json"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/rahimnathwani/hermitator/internal/ids"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/spool"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// scrubCredentials removes credential files from a sandbox before it is
// suspended, so plaintext tokens do not sit in its upper layer or in a
// checkpoint image.
func (m *Manager) scrubCredentials(ctx context.Context, spec *sandbox.Spec) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	client := spec.Spool()
	_, exit, err := client.Run(ctx, spool.Job{ID: "scrub-" + ids.New(), Argv: []string{"sh", "-c", `rm -f "$HOME/.pi/agent/auth.json" "$HOME/.gemini/antigravity-cli/antigravity-oauth-token"`}})
	if err != nil || !exit.OK() {
		m.log.Warn("scrub credentials", "agent", spec.ID, "err", err, "exit", exit.String())
	}
}

// Terminal wakes an agent and returns an interactive shell inside it, with
// the owner's credentials available. done must be called when the
// terminal closes.
func (m *Manager) Terminal(ctx context.Context, agentID string) (cmd *exec.Cmd, done func(), err error) {
	ag, err := m.store.Agent(ctx, agentID)
	if err != nil {
		return nil, nil, err
	}
	spec, err := m.Spec(ag)
	if err != nil {
		return nil, nil, err
	}
	release, err := m.Hold(ctx, agentID)
	if err != nil {
		return nil, nil, err
	}
	// The same credentials a turn gets, placeholders included.
	creds, problem := m.vault.For(ctx, ag)
	if problem != "" {
		m.vault.Extra(ctx, ag, &creds)
	}
	m.vault.UsePlaceholders(ctx, ag, spec.TrustsEgress(), &creds)
	env := []string{"IS_SANDBOX=1", "TERM=xterm-256color", "COLORTERM=truecolor", "TZ=" + m.location(ctx, ag).String()}
	for k, v := range creds.Env {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)
	if auth := m.vault.Secret(ctx, ag.UserID, store.SecretPiAuth); auth != "" {
		if creds.Placeholders {
			auth = m.vault.SandboxPiAuth(ag.UserID, auth)
		}
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		spec.Spool().Run(wctx, spool.Job{ID: "creds-" + ids.New(), Stdin: []byte(auth),
			Argv: []string{"sh", "-c", `mkdir -p "$HOME/.pi/agent" && umask 077 && cat > "$HOME/.pi/agent/auth.json"`}})
		cancel()
	}
	// Antigravity's token too, unless it is meant to stay out of the
	// sandbox; it is read back below in case agy refreshed it.
	agyToken := m.vault.Secret(ctx, ag.UserID, store.SecretAgyToken)
	if agyToken != "" && !creds.Placeholders {
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		spec.Spool().Run(wctx, spool.Job{ID: "creds-" + ids.New(), Stdin: []byte(agyToken),
			Argv: []string{"sh", "-c", `mkdir -p "$HOME/.gemini/antigravity-cli" && umask 077 && cat > "$HOME/.gemini/antigravity-cli/antigravity-oauth-token"`}})
		cancel()
	}
	cmd, err = m.rt.Shell(ctx, spec, env)
	if err != nil {
		release()
		return nil, nil, err
	}
	done = func() {
		// Pick up anything changed from the terminal, such as a pi /login.
		rctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
		defer cancel()
		out, exit, err := spec.Spool().Run(rctx, spool.Job{ID: "creds-" + ids.New(),
			Argv: []string{"sh", "-c", `cat "$HOME/.pi/agent/auth.json" 2>/dev/null`}})
		if err == nil && exit.OK() && json.Valid(out) && len(strings.TrimSpace(string(out))) > 2 {
			back := strings.TrimSpace(m.vault.RestorePiAuth(rctx, ag.UserID, string(out)))
			if current := m.vault.Secret(rctx, ag.UserID, store.SecretPiAuth); strings.TrimSpace(current) != back {
				m.vault.PutSecret(rctx, ag.UserID, store.SecretPiAuth, back)
			}
		}
		if agyToken != "" && !creds.Placeholders {
			out, exit, err := spec.Spool().Run(rctx, spool.Job{ID: "creds-" + ids.New(),
				Argv: []string{"sh", "-c", `cat "$HOME/.gemini/antigravity-cli/antigravity-oauth-token" 2>/dev/null`}})
			if back := strings.TrimSpace(string(out)); err == nil && exit.OK() && json.Valid(out) && back != strings.TrimSpace(agyToken) {
				m.vault.PutSecret(rctx, ag.UserID, store.SecretAgyToken, back)
			}
		}
		release()
	}
	return cmd, done, nil
}
