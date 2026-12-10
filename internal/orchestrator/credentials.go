package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os/exec"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/rahimnathwani/hermitator/internal/catalog"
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

// LoginEvent reports progress of a ChatGPT (Codex) or Claude login.
type LoginEvent struct {
	Type            string `json:"type"` // device_code, url, info, done, error
	UserCode        string `json:"user_code,omitempty"`
	VerificationURI string `json:"verification_uri,omitempty"`
	Message         string `json:"message,omitempty"`
	// Login names a login that waits for a code, for LoginCode.
	Login string `json:"login,omitempty"`
}

// ErrNoAgent is returned when a user needs an agent for something.
var ErrNoAgent = errors.New("create an agent first")

// loginAgent picks the sandbox a login runs in: one already awake, else
// the most recently used.
func (m *Manager) loginAgent(ctx context.Context, userID string) (*store.Agent, error) {
	agents, err := m.store.Agents(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(agents) == 0 {
		return nil, ErrNoAgent
	}
	ag := agents[0]
	for _, a := range agents[1:] {
		awake, agAwake := a.State == sandbox.Running, ag.State == sandbox.Running
		if (awake && !agAwake) || (awake == agAwake && a.LastActive.After(ag.LastActive)) {
			ag = a
		}
	}
	return ag, nil
}

// CodexLogin runs pi's device-code login for ChatGPT inside one of the
// user's sandboxes and stores the resulting credential. The returned
// channel closes when the login ends.
func (m *Manager) CodexLogin(ctx context.Context, userID string) (<-chan LoginEvent, error) {
	ag, err := m.loginAgent(ctx, userID)
	if err != nil {
		return nil, err
	}
	spec, err := m.Spec(ag)
	if err != nil {
		return nil, err
	}
	release, err := m.Hold(ctx, ag.ID)
	if err != nil {
		return nil, err
	}

	jobID := "login-" + ids.New()
	client := spec.Spool()
	sum := sha256.Sum256([]byte("hermitator-device:" + userID))
	deviceID := hex.EncodeToString(sum[:16])
	job := spool.Job{
		ID:   jobID,
		Argv: []string{"node", path.Join(m.rt.GuestTools(spec), "lib", "pi-login.mjs"), catalog.ProviderCodex},
		Env:  []string{"HERMITATOR_DEVICE_ID=" + deviceID},
	}
	if err := client.Submit(job); err != nil {
		release()
		return nil, err
	}

	ch := make(chan LoginEvent, 8)
	go func() {
		defer close(ch)
		defer release()
		lctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
		defer cancel()
		var finished bool
		send := func(ev LoginEvent) {
			select {
			case ch <- ev:
			case <-lctx.Done():
			}
		}
		_, err := client.Follow(lctx, jobID, func(line []byte) {
			var ev struct {
				Type            string          `json:"type"`
				UserCode        string          `json:"user_code"`
				VerificationURI string          `json:"verification_uri"`
				Message         string          `json:"message"`
				Credential      json.RawMessage `json:"credential"`
			}
			if json.Unmarshal(line, &ev) != nil {
				return
			}
			switch ev.Type {
			case "device_code":
				send(LoginEvent{Type: "device_code", UserCode: ev.UserCode, VerificationURI: ev.VerificationURI})
			case "info":
				send(LoginEvent{Type: "info", Message: ev.Message})
			case "error":
				finished = true
				send(LoginEvent{Type: "error", Message: ev.Message})
			case "credential":
				finished = true
				if err := m.vault.MergePiCredential(lctx, userID, catalog.ProviderCodex, ev.Credential); err != nil {
					send(LoginEvent{Type: "error", Message: err.Error()})
					return
				}
				send(LoginEvent{Type: "done", Message: "ChatGPT is connected."})
			}
		})
		if err != nil {
			// The browser left or the code expired; stop the login.
			client.Cancel(jobID, 15*time.Second)
		} else {
			client.Remove(jobID)
		}
		if !finished {
			msg := "the login did not finish"
			if detail := strings.TrimSpace(client.Stderr(jobID, 300)); detail != "" {
				msg += ": " + detail
			}
			send(LoginEvent{Type: "error", Message: msg})
		}
	}()
	return ch, nil
}
