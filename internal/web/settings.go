package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rahimnathwani/hermitator/internal/catalog"
	"github.com/rahimnathwani/hermitator/internal/login"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// secretFields are the credentials users paste in.
var secretFields = map[string]string{
	"claude":      store.SecretClaudeToken,
	"agy":         store.SecretAgyToken, // removed here, set only by signing in
	"deepseek":    store.SecretDeepSeekKey,
	"openrouter":  store.SecretOpenRouterKey,
	"opencode-go": store.SecretOpenCodeGoKey,
	"coralbricks": store.SecretCoralBricksKey,
}

// keySetting is a provider whose credential is an API key to paste in.
type keySetting struct {
	ID, Name, About, Placeholder string
	Saved                        time.Time
	// Uses are the agents that need it.
	Uses []string
	// Extras is its box for models pi does not list, if it has one.
	Extras *extraView
}

func keySettings(times map[string]time.Time, uses map[string][]string, extras map[string]extraView) []keySetting {
	keys := []keySetting{
		{ID: catalog.ProviderDeepSeek, Name: "DeepSeek", Placeholder: "sk-…", About: "An API key from platform.deepseek.com, for pi agents."},
		{ID: catalog.ProviderOpenRouter, Name: "OpenRouter", Placeholder: "sk-or-…", About: "An API key from openrouter.ai, for pi agents. One key reaches many vendors' models."},
		{ID: catalog.ProviderOpenCodeGo, Name: "OpenCode Go", Placeholder: "sk-…", About: "An API key from your opencode.ai account, for pi agents on its OpenCode Go subscription: open models such as Kimi, GLM, Qwen and DeepSeek for a flat monthly fee."},
		{ID: catalog.ProviderCoralBricks, Name: "Coral Bricks", Placeholder: "cb_…", About: "An API key from coralbricks.ai, for pi agents: DeepSeek, Qwen and Amazon Ergo models with a million-token context, priced per token."},
	}
	for i := range keys {
		k := &keys[i]
		k.Saved, k.Uses = times[secretFields[k.ID]], uses[k.ID]
		// Coral Bricks' own list is read live, so there is nothing to add.
		if x, ok := extras[k.ID]; ok && k.ID != catalog.ProviderCoralBricks {
			k.Extras = &x
		}
	}
	return keys
}

// expiry is roughly when a Claude token stops working.
type expiry struct {
	On   string
	Left string
	// Soon is within the month hermitator warns about; Past is over.
	Soon, Past bool
}

func claudeExpiry(saved, now time.Time, loc *time.Location) *expiry {
	if saved.IsZero() {
		return nil
	}
	on := saved.Add(login.ClaudeTokenLife)
	left := on.Sub(now)
	return &expiry{On: on.In(loc).Format("2 January 2006"), Left: humanDuration(left), Soon: left < 30*24*time.Hour, Past: left <= 0}
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	times, _ := s.Store.SecretTimes(ctx, v.User.ID)
	agents, _ := s.Store.Agents(ctx, v.User.ID)
	numbers, _ := s.Store.OwnerNumbers(ctx, v.User.ID)
	// Which agents each credential serves, so removing one can name them.
	uses := map[string][]string{}
	for _, a := range agents {
		key := a.Harness
		if a.Harness == store.HarnessPi {
			key = providerOrCodex(a.PiProvider)
		}
		uses[key] = append(uses[key], a.Name)
	}
	secretHosts, _ := s.Store.SecretHosts(ctx, v.User.ID)
	// ?provider=NAME fills the provider form in to edit that one.
	editProvider := &store.Provider{API: store.APIResponses}
	if p, err := s.Store.Provider(ctx, v.User.ID, r.URL.Query().Get("provider")); err == nil {
		editProvider = p
	}
	extras := s.extraViews(ctx, v.User.ID)
	loc := v.User.Location()
	now := time.Now().In(loc)
	spentDay, _ := s.Store.SpentSince(ctx, v.User.ID, time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc))
	spentMonth, _ := s.Store.SpentSince(ctx, v.User.ID, time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc))
	s.render(w, r, v, "settings.html", "Settings", "settings", map[string]any{
		"Uses":        uses,
		"GitHub":      times[store.SecretGitHubToken],
		"GitHubLogin": v.User.GitHubLogin,
		"GitName":     v.User.GitName,
		"GitEmail":    v.User.GitEmail,
		"Secrets":     envSecrets(times, secretHosts),
		"Egress":      v.User.Egress,
		"EgressHere":  s.Agents.Egress(),
		"Timezone":    v.User.Timezone,
		"Now":         now.Format("Mon 15:04"),
		"DailyCap":    v.User.DailyCap,
		"MonthlyCap":  v.User.MonthlyCap,
		"SpentDay":    spentDay,
		"SpentMonth":  spentMonth,
		"Numbers":     numbers,
		"Claude":      times[store.SecretClaudeToken],
		"Agy":         times[store.SecretAgyToken],
		"ClaudeEnds":  claudeExpiry(times[store.SecretClaudeToken], now, loc),
		"Keys":        keySettings(times, uses, extras),
		"Codex":       s.Vault.HasPiProvider(ctx, v.User.ID, catalog.ProviderCodex),
		"CodexSince":  times[store.SecretPiAuth],
		"HasAgents":   len(agents) > 0,
		"Providers":   s.providerViews(ctx, v.User.ID, times),
		"Edit":        editProvider,
		"EditModels":  catalog.ModelLines(editProvider),
		"Extras":      extras,
		"APIs":        catalog.ProviderAPIs,
	})
}

func (s *Server) saveSecret(w http.ResponseWriter, r *http.Request, v *viewer) {
	field := formValue(r, "field")
	name, ok := secretFields[field]
	if !ok {
		http.Error(w, "unknown secret", http.StatusBadRequest)
		return
	}
	value := strings.TrimSpace(r.FormValue("value"))
	if r.FormValue("remove") != "" {
		value = ""
	} else if value == "" {
		// Removing asks first; an empty box must not do it by accident.
		s.refuse(w, r, "/settings", "Paste the key first. Nothing was changed.")
		return
	}
	if value != "" && strings.ContainsAny(value, " \t\r\n") {
		s.refuse(w, r, "/settings", "That does not look like a token: it contains whitespace.")
		return
	}
	if field == "agy" && value != "" {
		s.refuse(w, r, "/settings", "Antigravity connects by signing in with Google.")
		return
	}
	if field == "claude" && value != "" && !strings.HasPrefix(value, "sk-ant-") {
		s.refuse(w, r, "/settings", "Claude tokens from `claude setup-token` start with sk-ant-.")
		return
	}
	if err := s.Vault.PutSecret(r.Context(), v.User.ID, name, value); err != nil {
		s.refuse(w, r, "/settings", "Could not save: "+err.Error())
		return
	}
	s.Vault.ForgetSecrets(v.User.ID)
	if name == store.SecretClaudeToken {
		s.Store.ClearNotice(r.Context(), v.User.ID, login.ClaudeExpiryNotice)
	}
	if value == "" {
		s.audit(r, v, "secret.delete", name)
		s.back(w, r, "/settings", "Removed.")
		return
	}
	s.audit(r, v, "secret.set", name)
	s.back(w, r, "/settings", "Saved. Agents use it from their next turn.")
}

// codexLogin runs the ChatGPT device-code login and streams its progress.
// Leaving the page cancels it.
func (s *Server) codexLogin(w http.ResponseWriter, r *http.Request, v *viewer) {
	events, err := s.Logins.Codex(r.Context(), v.User.ID)
	st, serr := newStream(w)
	if serr != nil {
		return
	}
	if err != nil {
		msg := err.Error()
		if errors.Is(err, login.ErrNoAgent) {
			msg = "The login runs inside one of your agents' sandboxes. Create an agent first."
		}
		st.send("error", login.Event{Type: "error", Message: msg})
		return
	}
	tick := time.NewTicker(pingInterval)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			st.send(ev.Type, ev)
			if ev.Type == "done" {
				s.audit(r, v, "secret.set", store.SecretPiAuth+" openai-codex")
			}
		case <-tick.C:
			st.ping()
		}
	}
}

// claudeLogin runs `claude setup-token` in a sandbox and streams its
// progress: the sign-in link first, then done or an error. The code from
// the sign-in page comes back through claudeCode. Leaving the page
// cancels it.
func (s *Server) claudeLogin(w http.ResponseWriter, r *http.Request, v *viewer) {
	s.cliLogin(w, r, v, s.Logins.Claude)
}

// agyLogin is claudeLogin for Antigravity's `agy acp --login`.
func (s *Server) agyLogin(w http.ResponseWriter, r *http.Request, v *viewer) {
	s.cliLogin(w, r, v, s.Logins.Agy)
}

func (s *Server) cliLogin(w http.ResponseWriter, r *http.Request, v *viewer, start func(context.Context, string) (<-chan login.Event, error)) {
	events, err := start(r.Context(), v.User.ID)
	st, serr := newStream(w)
	if serr != nil {
		return
	}
	if err != nil {
		msg := err.Error()
		if errors.Is(err, login.ErrNoAgent) {
			msg = "The sign-in runs inside one of your agents' sandboxes. Create an agent first."
		}
		st.send("error", login.Event{Type: "error", Message: msg})
		return
	}
	tick := time.NewTicker(pingInterval)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			st.send(ev.Type, ev)
		case <-tick.C:
			st.ping()
		}
	}
}

// claudeCode passes the code from Claude's sign-in page to a waiting
// claudeLogin and answers with the outcome. The outcome comes here, not on
// the stream, because a phone may have dropped the stream while the user
// was on the sign-in page. 400 means try another code; 409 means the login
// is over and must be started again.
func (s *Server) claudeCode(w http.ResponseWriter, r *http.Request, v *viewer) {
	err := s.Logins.Code(r.Context(), v.User.ID, formValue(r, "login"), r.FormValue("code"))
	switch {
	case errors.Is(err, login.ErrCodeFormat):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case err != nil:
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		s.audit(r, v, "secret.set", store.SecretClaudeToken+" via setup-token")
		w.WriteHeader(http.StatusNoContent)
	}
}

// agyCode is claudeCode for Antigravity's sign-in.
func (s *Server) agyCode(w http.ResponseWriter, r *http.Request, v *viewer) {
	err := s.Logins.Code(r.Context(), v.User.ID, formValue(r, "login"), r.FormValue("code"))
	switch {
	case errors.Is(err, login.ErrCodeFormat):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case err != nil:
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		s.audit(r, v, "secret.set", store.SecretAgyToken+" via agy acp --login")
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) codexDisconnect(w http.ResponseWriter, r *http.Request, v *viewer) {
	if err := s.Vault.DisconnectPiProvider(r.Context(), v.User.ID, catalog.ProviderCodex); err != nil {
		s.refuse(w, r, "/settings", "Could not disconnect: "+err.Error())
		return
	}
	s.audit(r, v, "secret.delete", store.SecretPiAuth+" openai-codex")
	s.back(w, r, "/settings", "ChatGPT disconnected.")
}

func (s *Server) addNumber(w http.ResponseWriter, r *http.Request, v *viewer) {
	phone := store.NormalizePhone(formValue(r, "phone"))
	if len(phone) < 8 || len(phone) > 15 {
		s.refuse(w, r, "/settings", "Enter the full number with its country code, like +44 7700 900123.")
		return
	}
	if err := s.Store.AddOwnerNumber(r.Context(), v.User.ID, phone); err != nil {
		s.refuse(w, r, "/settings", "Could not save: "+err.Error())
		return
	}
	s.audit(r, v, "number.add", "+"+phone)
	s.back(w, r, "/settings", "Added +"+phone+".")
}

func (s *Server) deleteNumber(w http.ResponseWriter, r *http.Request, v *viewer) {
	phone := store.NormalizePhone(formValue(r, "phone"))
	if err := s.Store.DeleteOwnerNumber(r.Context(), v.User.ID, phone); err != nil {
		s.refuse(w, r, "/settings", "No such number.")
		return
	}
	s.audit(r, v, "number.delete", "+"+phone)
	s.back(w, r, "/settings", "Removed +"+phone+".")
}

// saveLimits sets the time zone schedules use and the spending caps.
func (s *Server) saveLimits(w http.ResponseWriter, r *http.Request, v *viewer) {
	tz := formValue(r, "timezone")
	if tz != "" {
		loc, err := time.LoadLocation(tz)
		if err != nil || tz == "Local" {
			s.refuse(w, r, "/settings", tz+" is not a time zone name; use one like Europe/London.")
			return
		}
		tz = loc.String()
	}
	caps := [2]float64{}
	for i, field := range []string{"daily_cap", "monthly_cap"} {
		if raw := formValue(r, field); raw != "" {
			f, err := strconv.ParseFloat(strings.TrimPrefix(raw, "$"), 64)
			if err != nil || f < 0 || f > 1e6 {
				s.refuse(w, r, "/settings", "Spending limits are amounts in dollars, such as 5 or 2.50; leave one empty for no limit.")
				return
			}
			caps[i] = f
		}
	}
	ctx := r.Context()
	s.Store.SetTimezone(ctx, v.User.ID, tz)
	s.Store.SetCaps(ctx, v.User.ID, caps[0], caps[1])
	s.audit(r, v, "settings.limits", fmt.Sprintf("tz=%s daily=%.2f monthly=%.2f", tz, caps[0], caps[1]))
	s.back(w, r, "/settings", "Saved.")
}
