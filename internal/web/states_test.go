package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rahimnathwani/hermitator/internal/login"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// ask sends a request with headers and returns the response, body unread.
func (c *client) ask(method, path string, headers ...string) *http.Response {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.f.srv.URL+path, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// A failure used to show with a green tick and vanish after five seconds,
// exactly like a success.
func TestFailuresDoNotLookLikeSuccess(t *testing.T) {
	f := setup(t)
	alice := f.login(t, "alice@example.com")
	alice.post("/settings/numbers", url.Values{"phone": {"12"}})
	if _, body := alice.get("/settings"); !strings.Contains(body, `class="toast toast-error" role="alert" data-toast`) || !strings.Contains(body, "Enter the full number") {
		t.Fatal("a refused number does not show as an error")
	}
	alice.post("/settings/numbers", url.Values{"phone": {"+44 7700 900123"}})
	_, body := alice.get("/settings")
	if !strings.Contains(body, `<div class="toast" role="status" data-toast>`) || !strings.Contains(body, "<span>Added &#43;447700900123.</span>") {
		t.Fatal("a success does not show as one")
	}
	// Once shown, it is gone.
	if _, body := alice.get("/settings"); strings.Contains(body, "Added &#43;") {
		t.Fatal("the message came back")
	}
}

// A row refreshing itself has nowhere to show a message, so it must leave
// it for the next page.
func TestPartsOfAPageLeaveTheMessage(t *testing.T) {
	f := setup(t)
	alice := f.login(t, "alice@example.com")
	alice.post("/settings/numbers", url.Values{"phone": {"+44 7700 900123"}})
	alice.ask(http.MethodGet, "/settings", "HX-Request", "true")
	if _, body := alice.get("/settings"); !strings.Contains(body, "Added &#43;447700900123.") {
		t.Fatal("a partial refresh swallowed the message")
	}
}

// The dashboard's rows refresh every five seconds. When the session ended
// they followed the redirect and put the login page inside the row.
func TestExpiredSessionLoadsTheLoginPage(t *testing.T) {
	f := setup(t)
	c := f.client(t)
	for _, tc := range []struct {
		method, path string
		headers      []string
		next         string
	}{
		{http.MethodGet, "/agents/x/card", []string{"HX-Request", "true", "HX-Current-URL", "http://test/"}, "/"},
		{http.MethodPost, "/agents/x/wake", []string{"HX-Request", "true", "HX-Boosted", "true", "HX-Current-URL", "http://test/agents/x"}, "/agents/x"},
		{http.MethodGet, "/settings", []string{"HX-Request", "true", "HX-Boosted", "true", "HX-Current-URL", "http://test/"}, "/settings"},
	} {
		resp := c.ask(tc.method, tc.path, tc.headers...)
		if want := "/login?next=" + url.QueryEscape(tc.next); resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("HX-Redirect") != want {
			t.Errorf("%s %s: %d, HX-Redirect %q, want %q", tc.method, tc.path, resp.StatusCode, resp.Header.Get("HX-Redirect"), want)
		}
	}
	// Without htmx it is still a plain redirect.
	if resp := c.ask(http.MethodGet, "/settings"); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("plain request: %d", resp.StatusCode)
	}
}

func TestMissingPagesAreStillPages(t *testing.T) {
	f := setup(t)
	alice, admin := f.login(t, "alice@example.com"), f.login(t, "admin@example.com")
	for _, tc := range []struct {
		c    *client
		path string
		code int
		says string
	}{
		{alice, "/nope", http.StatusNotFound, "There is no page at this address."},
		{f.client(t), "/nope", http.StatusNotFound, "There is no page at this address."},
		{alice, "/agents/nope", http.StatusNotFound, "No such agent."},
		{alice, "/admin/users", http.StatusForbidden, "Only admins"},
		{admin, "/settings", http.StatusForbidden, "choose Act as"},
	} {
		code, body := tc.c.get(tc.path)
		if code != tc.code || !strings.Contains(body, tc.says) || !strings.Contains(body, "</html>") {
			t.Errorf("%s: %d, or not a page saying %q", tc.path, code, tc.says)
		}
	}
	if code, body := alice.post("/agents/nope/wake", nil); code != http.StatusNotFound || !strings.Contains(body, "</html>") {
		t.Errorf("acting on a deleted agent: %d", code)
	}
}

// status reads the first live status a page gets.
func (c *client) status(id string) liveStatus {
	c.t.Helper()
	sc := bufio.NewScanner(c.ask(http.MethodGet, "/agents/"+id+"/events").Body)
	named := false
	for sc.Scan() {
		if sc.Text() == "event: status" {
			named = true
		} else if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok && named {
			var st liveStatus
			if err := json.Unmarshal([]byte(d), &st); err != nil {
				c.t.Fatal(err)
			}
			return st
		}
	}
	c.t.Fatal("the stream ended without a status")
	return liveStatus{}
}

// slowClaude stands in for Claude Code, on a turn that does not finish.
func slowClaude(t *testing.T) string {
	bin := filepath.Join(t.TempDir(), "claude")
	os.WriteFile(bin, []byte("#!/bin/sh\nread -r line\necho '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"s\"}'\nexec sleep 60\n"), 0o755)
	return bin
}

// Opening the page in the middle of a turn said "Awake", hid Stop turn,
// and claimed nothing had happened yet.
func TestPageOpenedInTheMiddleOfATurn(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	t.Setenv("HERMITATOR_CLAUDE_BIN", slowClaude(t))
	alice := f.login(t, "alice@example.com")
	id := alice.createAgent("bot")
	if st := alice.status(id); st.Busy || st.Label != "asleep" {
		t.Fatalf("before: %+v", st)
	}
	f.server.Vault.PutSecret(ctx, f.users["alice@example.com"].ID, store.SecretClaudeToken, "sk-ant-x")
	alice.post("/agents/"+id+"/prompt", url.Values{"text": {"count the stars"}})
	t.Cleanup(func() {
		// Until the turn has ended it still writes to the agent's folder,
		// which is about to be deleted.
		f.server.Agents.Abort(id)
		for end := time.Now().Add(20 * time.Second); f.server.Agents.Status(id).Busy && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
	})
	deadline := time.Now().Add(30 * time.Second)
	for {
		if turns, _ := f.store.Turns(ctx, id, 1); len(turns) == 1 && f.server.Agents.Status(id).Busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the turn never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st := alice.status(id); !st.Busy || st.Label != "working" {
		t.Fatalf("mid-turn: %+v", st)
	}
	_, body := alice.get("/agents/" + id)
	if !strings.Contains(body, "before you opened this page") || strings.Contains(body, "Nothing yet. When a message") {
		t.Fatal("the log does not say a turn is under way")
	}
	if !strings.Contains(body, `/stop" data-when="working">`) || !strings.Contains(body, `data-when="awake asleep" hidden>`) {
		t.Fatal("mid-turn the page should offer Stop turn, and not Sleep or Restart")
	}
}

func TestWakeAndSleepFollowTheState(t *testing.T) {
	f := setup(t)
	alice := f.login(t, "alice@example.com")
	id := alice.createAgent("bot")
	const wakeHidden, sleepHidden = `data-when="asleep" hidden>`, `data-when="awake" hidden>`
	if _, body := alice.get("/agents/" + id); strings.Contains(body, wakeHidden) || !strings.Contains(body, sleepHidden) {
		t.Fatal("asleep, it should offer Wake alone")
	}
	if err := f.server.Agents.Wake(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, body := alice.get("/agents/" + id); !strings.Contains(body, wakeHidden) || strings.Contains(body, sleepHidden) {
		t.Fatal("awake, it should offer Sleep alone")
	}
}

// An agent that cannot answer says so, and where to fix it, before anyone
// messages it.
func TestAgentsThatCannotAnswerSaySo(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	alice := f.login(t, "alice@example.com")
	uid := f.users["alice@example.com"].ID
	id := alice.createAgent("bot")
	pages := func(want bool, texts ...string) {
		t.Helper()
		_, dash := alice.get("/")
		_, page := alice.get("/agents/" + id)
		for _, text := range texts {
			if strings.Contains(dash, text) != want && strings.Contains(page, text) != want {
				t.Fatalf("%q shown = %v, want %v", text, !want, want)
			}
		}
	}
	pages(true, "No Claude token", "Add a Claude token")
	if _, body := alice.get("/settings"); !strings.Contains(body, `Claude Code <span class="badge danger">Needed</span>`) {
		t.Fatal("Settings does not say the token is needed")
	}
	alice.post("/settings/secret", url.Values{"field": {"claude"}, "value": {"sk-ant-x"}})
	pages(false, "No Claude token", "Add a Claude token")

	acct := &store.Account{UserID: uid, JID: "1:1@s.whatsapp.net", Phone: "15550001111", Status: store.AccountLoggedOut}
	f.store.CreateAccount(ctx, acct)
	if _, body := alice.get("/agents/" + id); strings.Contains(body, "is logged out of WhatsApp") {
		t.Fatal("blames a number this agent does not use")
	} else if strings.Contains(body, "send it to <strong class=\"copy\">+15550001111") {
		t.Fatal("says to send a code to a number that is logged out")
	} else if !strings.Contains(body, `title="A number needs attention"`) {
		t.Fatal("the menu does not mark WhatsApp")
	}
	f.store.PutRoute(ctx, &store.Route{AccountID: acct.ID, ChatJID: "team@g.us", ChatName: "team", AgentID: id})
	pages(true, "WhatsApp logged out", "is logged out of WhatsApp")

	f.store.SetCaps(ctx, uid, 1, 0)
	turn := &store.Turn{ID: "t1", AgentID: id, Status: store.TurnRunning, StartedAt: time.Now()}
	f.store.CreateTurn(ctx, turn)
	turn.Status, turn.CostUSD, turn.FinishedAt = store.TurnOK, 2, time.Now()
	f.store.FinishTurn(ctx, turn)
	pages(true, "spending limit is reached: $2.00 of $1.00")
}

// The guide disappeared once an agent, a number and a chat existed, even
// with no model for the agent to think with.
func TestGuideStaysUntilEverythingIsDone(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	alice := f.login(t, "alice@example.com")
	uid := f.users["alice@example.com"].ID
	id := alice.createAgent("bot")
	// An agent made in WhatsApp answers without a linked chat.
	f.store.CreateAccount(ctx, &store.Account{UserID: uid, PushName: "Muse", Status: store.AccountConnected, FallbackAgentID: id, Transport: store.TransportAgentAPI})
	if _, body := alice.get("/"); !strings.Contains(body, "Get set up") || !strings.Contains(body, "3 of 4 done") {
		t.Fatal("the guide should still ask for a model")
	}
	alice.post("/settings/secret", url.Values{"field": {"claude"}, "value": {"sk-ant-x"}})
	if _, body := alice.get("/"); strings.Contains(body, "Get set up") {
		t.Fatal("everything is done, but the guide is still there")
	}
}

// Pressing Replace with the box empty deleted the key, without asking.
func TestAnEmptyBoxDoesNotDeleteAKey(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	alice := f.login(t, "alice@example.com")
	uid := f.users["alice@example.com"].ID
	alice.post("/settings/secret", url.Values{"field": {"deepseek"}, "value": {"sk-test"}})
	alice.post("/settings/secret", url.Values{"field": {"deepseek"}, "value": {""}})
	if f.server.Vault.Secret(ctx, uid, store.SecretDeepSeekKey) != "sk-test" {
		t.Fatal("an empty box deleted the key")
	}
	alice.post("/settings/secret", url.Values{"field": {"deepseek"}, "remove": {"1"}})
	if f.server.Vault.Secret(ctx, uid, store.SecretDeepSeekKey) != "" {
		t.Fatal("the remove button no longer works")
	}
}

func TestAdminsCanChangeTheirPassword(t *testing.T) {
	f := setup(t)
	admin := f.login(t, "admin@example.com")
	if _, body := admin.get("/admin/users"); !strings.Contains(body, `action="/account/password"`) {
		t.Fatal("admins have no password form")
	}
	code, loc := admin.post("/account/password", url.Values{"current": {password}, "new": {"another long password"}, "confirm": {"another long password"}})
	if code != http.StatusSeeOther || loc != "/admin/users" {
		t.Fatalf("after changing it: %d %s", code, loc)
	}
}

func TestLinkingAChatReloadsThePage(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	alice := f.login(t, "alice@example.com")
	id := alice.createAgent("bot")
	if resp := alice.ask(http.MethodGet, "/agents/"+id+"/linked", "HX-Request", "true"); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("before: %d", resp.StatusCode)
	}
	acct := &store.Account{UserID: f.users["alice@example.com"].ID, JID: "1:1@s.whatsapp.net", Phone: "15550001111", Status: store.AccountConnected}
	f.store.CreateAccount(ctx, acct)
	f.store.PutRoute(ctx, &store.Route{AccountID: acct.ID, ChatJID: "team@g.us", ChatName: "team", AgentID: id})
	if resp := alice.ask(http.MethodGet, "/agents/"+id+"/linked", "HX-Request", "true"); resp.Header.Get("HX-Refresh") != "true" {
		t.Fatal("the page is not told to reload")
	}
	if _, body := alice.get("/agents/" + id + "/chats"); !strings.Contains(body, "bot now answers in team.") {
		t.Fatal("the reloaded page does not say what was linked")
	}
}

func TestDescribeCron(t *testing.T) {
	for spec, want := range map[string]string{
		"0 9 * * 1-5":  "every weekday at 09:00",
		"30 18 * * *":  "every day at 18:30",
		"*/10 * * * *": "every 10 minutes",
		"5 * * * *":    "every hour at :05",
		"0 8 * * 1,4":  "every Monday, Thursday at 08:00",
		"0 8 * * 7":    "every Sunday at 08:00",
		"30 8 1 * *":   "monthly on the 1st at 08:30",
		"0 0 12 * *":   "monthly on the 12th at 00:00",
		// Not put into words, rather than put wrongly.
		"*/45 * * * *":   "cron */45 * * * *",
		"0 9 1 * 1":      "cron 0 9 1 * 1",
		"0 9-17 * * *":   "cron 0 9-17 * * *",
		"0 9 * 1 *":      "cron 0 9 * 1 *",
		"0 9 * * mon":    "cron 0 9 * * mon",
		"@daily":         "cron @daily",
		"*/10 9 * * 1-5": "cron */10 9 * * 1-5",
	} {
		if got := describeCron(spec); got != want {
			t.Errorf("describeCron(%q) = %q, want %q", spec, got, want)
		}
	}
}

func TestClaudeExpiry(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		left       time.Duration
		soon, past bool
	}{{200 * 24 * time.Hour, false, false}, {10 * 24 * time.Hour, true, false}, {-time.Hour, true, true}} {
		e := claudeExpiry(now.Add(tc.left-login.ClaudeTokenLife), now, time.UTC)
		if e.Soon != tc.soon || e.Past != tc.past {
			t.Errorf("%v left: %+v", tc.left, e)
		}
	}
	if claudeExpiry(time.Time{}, now, time.UTC) != nil {
		t.Error("no token has no expiry")
	}
}

func TestStateWords(t *testing.T) {
	for _, tc := range []struct {
		state string
		busy  bool
		want  string
	}{{sandbox.Running, true, "working"}, {sandbox.Running, false, "awake"}, {sandbox.Checkpointed, false, "asleep"}, {sandbox.Stopped, false, "asleep"}, {"", false, "asleep"}} {
		if got := stateLabel(tc.state, tc.busy); got != tc.want {
			t.Errorf("stateLabel(%q, %v) = %q", tc.state, tc.busy, got)
		}
	}
	if stateDetail(sandbox.Checkpointed, false) == stateDetail(sandbox.Stopped, false) {
		t.Error("the detail does not tell the two kinds of sleep apart")
	}
}
