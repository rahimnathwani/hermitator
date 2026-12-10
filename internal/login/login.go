// Package login signs users in to the services their agents use: Claude
// and Antigravity through their own CLIs, ChatGPT through pi's device-code
// flow. Each runs in one of the user's sandboxes, borrowed through Lender,
// and the credential it produces goes into the vault. It also warns owners
// before a Claude token expires.
package login

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/guestfiles"
	"github.com/rahimnathwani/hermitator/internal/ids"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/spool"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/vault"
)

// Loan is a user's sandbox, awake and held so until Release is called.
type Loan struct {
	Spec    *sandbox.Spec
	AgentID string
	// Shared and Tools are where the guest sees /shared and the tools
	// bundle (sandbox.Runtime.GuestShared and GuestTools).
	Shared, Tools string
	Release       func()
}

// Lender lends a sandbox for a sign-in.
type Lender interface {
	// Lend picks the user's sandbox to sign in from, wakes it and holds
	// it awake. It returns ErrNoAgent when the user has none.
	Lend(ctx context.Context, userID string) (Loan, error)
}

// Service runs sign-ins. Each outlives the request that started it, for
// up to claudeLoginLife, and ends with the context given to New.
type Service struct {
	ctx    context.Context
	vault  *vault.Vault
	store  *store.Store
	lender Lender
	// notify sends a user a message directly, and reports whether there
	// was anywhere to send it.
	notify    func(ctx context.Context, userID, text string) bool
	publicURL string
	log       *slog.Logger

	wg      sync.WaitGroup
	mu      sync.Mutex
	pending map[string]pending // logins waiting for their code, by ID
}

// Config is what a Service needs.
type Config struct {
	Vault  *vault.Vault
	Store  *store.Store
	Lender Lender
	Notify func(ctx context.Context, userID, text string) bool
	// PublicURL is the panel's address, for links in warnings.
	PublicURL string
	Log       *slog.Logger
}

// New returns a Service whose sign-ins end when ctx does.
func New(ctx context.Context, c Config) *Service {
	return &Service{ctx: ctx, vault: c.Vault, store: c.Store, lender: c.Lender, notify: c.Notify,
		publicURL: c.PublicURL, log: c.Log, pending: map[string]pending{}}
}

// Wait returns once every sign-in has ended; cancel New's context first.
func (s *Service) Wait() { s.wg.Wait() }

func days(n int) string {
	if n == 1 {
		return "1 day"
	}
	return strconv.Itoa(n) + " days"
}

// A Claude token from the panel: `claude setup-token` runs in one of the
// user's sandboxes (internal/guestfiles/claude-login.py drives it), the
// panel shows the sign-in link it prints, and the code the sign-in page
// gives back is pasted into the panel and handed to it as a file in
// /shared. The token it prints is stored like a pasted one. As with the
// ChatGPT login, the token passes through the sandbox on its way, so the
// agent could see it; it is the user's own agent, which gets the token on
// every turn anyway.

// claudeLoginDir is where, under /shared, codes for logins wait.
const claudeLoginDir = "login"

type pending struct {
	userID string
	spec   *sandbox.Spec
	// result gets the login's outcome, "done" or "error", for the
	// LoginCode that is waiting on it.
	result chan Event
}

// ErrNoLogin is returned for a code sent to a login that is not waiting.
var ErrNoLogin = errors.New("that sign-in has ended; start again")

// ErrCodeFormat is returned for a code that cannot be right; the login
// still waits for one that might be.
var ErrCodeFormat = errors.New("paste the code exactly as the sign-in page shows it")

// Claude starts `claude setup-token` in one of the user's sandboxes.
// The first event carries the sign-in URL and the login's ID, to send the
// code to with Code. The channel closes when the login ends.
//
// ctx covers only starting it. The login then outlives the caller, for up
// to claudeLoginLife: on a phone the user leaves the panel to sign in, and
// the browser may drop the panel's connection meanwhile.
func (s *Service) Claude(ctx context.Context, userID string) (<-chan Event, error) {
	return s.cli(ctx, userID, cliLogin{name: "claude", script: "claude-login.py", save: func(ctx context.Context, tok string) (string, error) {
		tok = strings.TrimSpace(tok)
		if !strings.HasPrefix(tok, "sk-ant-") {
			return "", errors.New("setup-token printed something that is not a Claude token")
		}
		if err := s.vault.PutSecret(ctx, userID, store.SecretClaudeToken, tok); err != nil {
			return "", err
		}
		s.vault.ForgetSecrets(userID)
		s.store.ClearNotice(ctx, userID, ClaudeExpiryNotice)
		return "Claude is connected.", nil
	}})
}

// Agy signs in to Google for Antigravity: `agy acp --login` runs in
// one of the user's sandboxes (internal/guestfiles/agy-login.py drives
// it) like Claude's setup-token, and the token file it writes is stored.
// The token is Google's OAuth token for the account; agy refreshes it,
// and each turn's refresh comes back through the vault's SyncFile.
func (s *Service) Agy(ctx context.Context, userID string) (<-chan Event, error) {
	return s.cli(ctx, userID, cliLogin{name: "agy", script: "agy-login.py", save: func(ctx context.Context, tok string) (string, error) {
		var doc struct {
			Token struct {
				RefreshToken string `json:"refresh_token"`
			} `json:"token"`
		}
		if json.Unmarshal([]byte(tok), &doc) != nil || doc.Token.RefreshToken == "" {
			return "", errors.New("agy saved something that is not a Google sign-in")
		}
		if err := s.vault.PutSecret(ctx, userID, store.SecretAgyToken, strings.TrimSpace(tok)); err != nil {
			return "", err
		}
		s.vault.ForgetSecrets(userID)
		return "Antigravity is connected.", nil
	}})
}

// cliLogin is a sign-in run by a harness's own command in a sandbox, with
// a helper from guestfiles driving it.
type cliLogin struct {
	// name is the harness's, for job IDs and the log.
	name, script string
	// save stores what the helper reported as the token, and says so in
	// a sentence for the panel.
	save func(ctx context.Context, token string) (string, error)
}

// cli starts a sign-in helper in one of the user's sandboxes. Its
// helper prints JSON lines: the sign-in URL, then the token or an error.
func (s *Service) cli(ctx context.Context, userID string, k cliLogin) (<-chan Event, error) {
	loan, err := s.lender.Lend(ctx, userID)
	if err != nil {
		return nil, err
	}
	spec, release := loan.Spec, loan.Release
	script, err := guestfiles.FS.ReadFile(k.script)
	if err != nil {
		release()
		return nil, err
	}
	login := ids.New()
	jobID := k.name + "-login-" + login
	codeFile := path.Join(loan.Shared, claudeLoginDir, login)
	client := spec.Spool()
	// The helper goes in on stdin rather than from the sandbox's tools
	// bundle: a sandbox keeps the bundle it booted with, so one that booted
	// before the helper existed would not have it. The helper reads the
	// code from codeFile and never reads stdin itself.
	job := spool.Job{
		ID:    jobID,
		Argv:  []string{"python3", "-", codeFile},
		Stdin: script,
	}
	// The directory must exist before the code is written, and an agent may
	// have put something else there.
	spec.RemoveShared(path.Join(claudeLoginDir, login))
	if err := client.Submit(job); err != nil {
		release()
		return nil, err
	}
	s.mu.Lock()
	result := make(chan Event, 1)
	s.pending[login] = pending{userID: userID, spec: spec, result: result}
	s.mu.Unlock()

	ch := make(chan Event, 8)
	// Counted in wg, so Wait sees it out; it ends with s.ctx too.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(ch)
		defer release()
		// Once the helper has an answer, no further code is taken.
		forget := func() {
			s.mu.Lock()
			delete(s.pending, login)
			s.mu.Unlock()
		}
		defer func() {
			forget()
			spec.RemoveShared(path.Join(claudeLoginDir, login), path.Join(claudeLoginDir, login+".part"))
		}()
		lctx, cancel := context.WithTimeout(s.ctx, claudeLoginLife)
		defer cancel()
		var finished bool
		// Nobody may be reading ch any more; it holds more events than a
		// login sends, so this never blocks.
		send := func(ev Event) {
			// The outcome goes to the log too: the panel that showed it
			// may be gone, and it is the only record of why a login
			// failed. Error messages carry screen text with any token
			// already replaced by the helper; "done" carries none.
			switch ev.Type {
			case "done":
				s.log.Info(k.name+" login", "agent", loan.AgentID, "login", login, "outcome", "token saved")
			case "error":
				s.log.Warn(k.name+" login", "agent", loan.AgentID, "login", login, "outcome", vault.RedactTokens(ev.Message))
			}
			if ev.Type == "done" || ev.Type == "error" {
				select {
				case result <- ev:
				default:
				}
			}
			select {
			case ch <- ev:
			default:
			}
		}
		_, err := client.Follow(lctx, jobID, func(line []byte) {
			var ev struct {
				Type    string `json:"type"`
				URL     string `json:"url"`
				Token   string `json:"token"`
				Message string `json:"message"`
			}
			if json.Unmarshal(line, &ev) != nil {
				return
			}
			switch ev.Type {
			case "url":
				send(Event{Type: "url", VerificationURI: ev.URL, Login: login})
			case "error":
				finished = true
				forget()
				send(Event{Type: "error", Message: ev.Message})
			case "token":
				finished = true
				forget()
				done, err := k.save(lctx, ev.Token)
				if err != nil {
					send(Event{Type: "error", Message: err.Error()})
					return
				}
				send(Event{Type: "done", Message: done})
			}
		})
		// Read before Cancel or Remove, which delete the job's stderr.
		detail := strings.TrimSpace(client.Stderr(jobID, 300))
		if err != nil {
			client.Cancel(jobID, 15*time.Second)
		} else {
			client.Remove(jobID)
		}
		if !finished {
			msg := "the sign-in did not finish"
			if detail != "" {
				msg += ": " + detail
			}
			send(Event{Type: "error", Message: msg})
		}
	}()
	return ch, nil
}

// claudeLoginLife is how long a login waits, all told; the helper gives up
// waiting for a code a little sooner.
const claudeLoginLife = 20 * time.Minute

// claudeCodeWait is how long Code waits for setup-token to
// answer a code; the helper gives up after a minute.
var claudeCodeWait = 90 * time.Second

// Code hands the code from Claude's sign-in page to a waiting
// login of the user's, and waits for the outcome: nil once the token is
// saved, or why it was not.
func (s *Service) Code(ctx context.Context, userID, login, code string) error {
	code = strings.TrimSpace(code)
	if code == "" || len(code) > 1024 || strings.ContainsAny(code, "\r\n") {
		return ErrCodeFormat
	}
	s.mu.Lock()
	p, ok := s.pending[login]
	s.mu.Unlock()
	if !ok || p.userID != userID {
		return ErrNoLogin
	}
	if err := s.sendCode(p, login, code); err != nil {
		return err
	}
	select {
	case ev := <-p.result:
		if ev.Type == "done" {
			return nil
		}
		return errors.New(ev.Message)
	case <-time.After(claudeCodeWait):
		return errors.New("the sign-in did not answer; start again")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) sendCode(p pending, login, code string) error {
	// Written whole and renamed into place: the helper takes the file the
	// moment it appears.
	name := path.Join(claudeLoginDir, login)
	if err := p.spec.WriteShared(name+".part", []byte(code)); err != nil {
		return err
	}
	root, err := p.spec.Shared()
	if err != nil {
		return err
	}
	defer root.Close()
	return root.Rename(name+".part", name)
}

// ClaudeExpiryNotice prefixes the kinds of notice that warn a Claude token
// is about to stop working; saving a new token clears them.
const ClaudeExpiryNotice = "claude-expiry"

// claudeTokenLife is how long a token from `claude setup-token` lasts. A
// pasted token may have been made before it was saved, so warnings say
// "around".
const claudeTokenLife = 365 * 24 * time.Hour

// claudeWarnings are how long before expiry the owner is told, shortest
// first; 0 is the notice that it has probably expired.
var claudeWarnings = []time.Duration{0, 3 * 24 * time.Hour, 30 * 24 * time.Hour}

// WatchExpiry warns owners whose Claude token is about to expire, once
// an hour, until the service's context ends.
func (s *Service) WatchExpiry() {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	first := time.After(time.Minute)
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-first:
		case <-t.C:
		}
		s.WarnExpiry(s.ctx, time.Now())
	}
}

func (s *Service) WarnExpiry(ctx context.Context, now time.Time) {
	users, _ := s.store.Users(ctx)
	for _, u := range users {
		if u.IsAdmin() || u.Suspended {
			continue
		}
		times, _ := s.store.SecretTimes(ctx, u.ID)
		saved, ok := times[store.SecretClaudeToken]
		if !ok || saved.IsZero() {
			continue
		}
		expires := saved.Add(claudeTokenLife)
		left := expires.Sub(now)
		// The tightest warning that applies; sending it covers the looser
		// ones too, so a token found late is warned about once.
		i := slices.IndexFunc(claudeWarnings, func(w time.Duration) bool { return left <= w })
		if i < 0 {
			continue
		}
		kind := fmt.Sprintf("%s-%dd", ClaudeExpiryNotice, int(claudeWarnings[i].Hours()/24))
		if s.store.NoticeSent(ctx, u.ID, kind) {
			continue
		}
		settings := strings.TrimRight(s.publicURL, "/") + "/settings#claude"
		var text string
		if left <= 0 {
			text = fmt.Sprintf("⚠️ Your Claude token was saved in hermitator on %s. Tokens from claude setup-token last a year, so it has probably stopped working, and your Claude Code agents with it. Sign in again from Settings, which takes a minute from your phone: %s",
				saved.In(u.Location()).Format("2 January 2006"), settings)
		} else {
			text = fmt.Sprintf("⏳ Your Claude token was saved in hermitator on %s. Tokens from claude setup-token last a year, so it stops working around %s, in %s. Sign in again from Settings before then, which takes a minute from your phone: %s",
				saved.In(u.Location()).Format("2 January 2006"), expires.In(u.Location()).Format("2 January 2006"), days(int(left.Hours()/24)+1), settings)
		}
		if !s.notify(ctx, u.ID, text) {
			continue
		}
		for _, w := range claudeWarnings[i:] {
			s.store.MarkNotice(ctx, u.ID, fmt.Sprintf("%s-%dd", ClaudeExpiryNotice, int(w.Hours()/24)))
		}
	}
}

// Event reports progress of a ChatGPT (Codex) or Claude login.
type Event struct {
	Type            string `json:"type"` // device_code, url, info, done, error
	UserCode        string `json:"user_code,omitempty"`
	VerificationURI string `json:"verification_uri,omitempty"`
	Message         string `json:"message,omitempty"`
	// Login names a login that waits for a code, for Code.
	Login string `json:"login,omitempty"`
}

// ErrNoAgent is returned when a user needs an agent for something.
var ErrNoAgent = errors.New("create an agent first")

// Codex runs pi's device-code login for ChatGPT inside one of the
// user's sandboxes and stores the resulting credential. The returned
// channel closes when the login ends.
func (s *Service) Codex(ctx context.Context, userID string) (<-chan Event, error) {
	loan, err := s.lender.Lend(ctx, userID)
	if err != nil {
		return nil, err
	}
	spec, release := loan.Spec, loan.Release

	jobID := "login-" + ids.New()
	client := spec.Spool()
	sum := sha256.Sum256([]byte("hermitator-device:" + userID))
	deviceID := hex.EncodeToString(sum[:16])
	job := spool.Job{
		ID:   jobID,
		Argv: []string{"node", path.Join(loan.Tools, "lib", "pi-login.mjs"), catalog.ProviderCodex},
		Env:  []string{"HERMITATOR_DEVICE_ID=" + deviceID},
	}
	if err := client.Submit(job); err != nil {
		release()
		return nil, err
	}

	ch := make(chan Event, 8)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(ch)
		defer release()
		lctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
		defer cancel()
		var finished bool
		send := func(ev Event) {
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
				send(Event{Type: "device_code", UserCode: ev.UserCode, VerificationURI: ev.VerificationURI})
			case "info":
				send(Event{Type: "info", Message: ev.Message})
			case "error":
				finished = true
				send(Event{Type: "error", Message: ev.Message})
			case "credential":
				finished = true
				if err := s.vault.MergePiCredential(lctx, userID, catalog.ProviderCodex, ev.Credential); err != nil {
					send(Event{Type: "error", Message: err.Error()})
					return
				}
				send(Event{Type: "done", Message: "ChatGPT is connected."})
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
			send(Event{Type: "error", Message: msg})
		}
	}()
	return ch, nil
}
