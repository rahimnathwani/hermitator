package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rahimnathwani/hermitator/internal/orchestrator"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/store"
)

var agentName = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} ._-]{0,39}$`)

// agentView is an agent with its live status.
type agentView struct {
	*store.Agent
	Status orchestrator.Status
	Routes []routeView
	// ConsoleTokens is the size of the web console's own conversation.
	ConsoleTokens int
	// Answers are the WhatsApp accounts it answers without a linked chat.
	Answers []string
	// Problems keep it from answering.
	Problems []problem
}

func (a agentView) Busy() bool { return a.Status.Busy }

// State prefers the live state over the stored one.
func (a agentView) State() string {
	if a.Status.State != "" {
		return a.Status.State
	}
	return a.Agent.State
}

type routeView struct {
	*store.Route
	Account string
	Held    int
	// Tokens is the size of the chat's conversation.
	Tokens int
}

func (s *Server) agentFor(r *http.Request, v *viewer) (*store.Agent, error) {
	a, err := s.Store.Agent(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	if a.UserID != v.User.ID {
		return nil, store.ErrNotFound
	}
	return a, nil
}

func (s *Server) view(ctx context.Context, a *store.Agent, accounts []*store.Account, ready map[string]bool) agentView {
	av := agentView{Agent: a, Status: s.Agents.Status(a.ID)}
	tokens := map[store.ThreadKey]int{}
	threads, _ := s.Store.Threads(ctx, a.ID)
	for _, th := range threads {
		tokens[th.ThreadKey] = th.ContextTokens
	}
	av.ConsoleTokens = tokens[store.ThreadKey{AgentID: a.ID}]
	names := map[string]string{}
	for _, acct := range accounts {
		names[acct.ID] = accountName(acct)
		if acct.FallbackAgentID == a.ID {
			av.Answers = append(av.Answers, accountName(acct))
		}
	}
	routes, _ := s.Store.RoutesForAgent(ctx, a.ID)
	for _, rt := range routes {
		av.Routes = append(av.Routes, routeView{Route: rt, Account: names[rt.AccountID], Held: s.Store.HeldCount(ctx, rt.AccountID, rt.ChatJID),
			Tokens: tokens[store.ThreadKey{AgentID: a.ID, AccountID: rt.AccountID, ChatJID: rt.ChatJID}]})
	}
	av.Problems = s.problems(ctx, a, ready, routes, accounts)
	return av
}

// inUse says why an agent cannot sleep, restart or upgrade just now.
func inUse(a *store.Agent) string {
	return a.Name + " is in use: by a turn, an open Terminal or Browser tab, or a sign-in. Try again when that is done."
}

// gone answers for an agent that does not exist, or is someone else's.
func (s *Server) gone(w http.ResponseWriter, r *http.Request, v *viewer) {
	s.fail(w, r, v, http.StatusNotFound, "No such agent. It may have been deleted.")
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	agents, _ := s.Store.Agents(ctx, v.User.ID)
	accounts, _ := s.Store.Accounts(ctx, v.User.ID)
	ready := s.ready(ctx, v.User.ID)
	var views []agentView
	linked := false
	limit := ""
	for _, a := range agents {
		av := s.view(ctx, a, accounts, ready)
		// An agent that answers a number directly needs no linked chat.
		linked = linked || len(av.Routes) > 0 || len(av.Answers) > 0
		views = append(views, av)
	}
	if len(agents) > 0 {
		limit = s.Agents.OverLimit(ctx, agents[0])
	}
	hasModel := false
	for _, ok := range ready {
		hasModel = hasModel || ok
	}
	var outdated []string
	newest := ""
	for _, a := range agents {
		if img := s.Agents.NewerImage(a); img != "" {
			outdated, newest = append(outdated, a.Name), img
		}
	}
	// A number that is logged out gets no codes, so with only such numbers
	// the step before "Link a chat" is not done.
	hasAccount := linked
	for _, a := range accounts {
		hasAccount = hasAccount || a.Status != store.AccountLoggedOut
	}
	done := 0
	for _, ok := range []bool{len(agents) > 0, hasModel, hasAccount, linked} {
		if ok {
			done++
		}
	}
	s.render(w, r, v, "dashboard.html", "Agents", "agents", map[string]any{
		"Done":        done,
		"Outdated":    outdated,
		"NewestImage": newest,
		"Agents":      views,
		"Limit":       limit,
		"CanCreate":   len(agents) < v.User.MaxAgents,
		"MaxAgents":   v.User.MaxAgents,
		"HasAccount":  hasAccount,
		"HasModel":    hasModel,
		"HasAgent":    len(agents) > 0,
		"HasLink":     linked,
		"ShowGuide":   done < 4,
	})
}

func (s *Server) newAgentPage(w http.ResponseWriter, r *http.Request, v *viewer) {
	s.newAgentForm(w, r, v, http.StatusOK, &store.Agent{Harness: store.HarnessClaude}, "")
}

// newAgentForm shows the form, filled in with what was typed and why it
// was refused when there is a reason.
func (s *Server) newAgentForm(w http.ResponseWriter, r *http.Request, v *viewer, code int, a *store.Agent, refused string) {
	agents, _ := s.Store.Agents(r.Context(), v.User.ID)
	s.renderCode(w, r, v, code, "new-agent.html", "New agent", "agents", map[string]any{
		"Refused":   refused,
		"Name":      a.Name,
		"Repo":      formValue(r, "repo"),
		"JustClone": formValue(r, "setup") == "off",
		"Image":     formValue(r, "image"),
		"Images":    s.Images.Families(),
		"Fields":    newAgentFields(a, s.Vault.Providers(r.Context(), v.User.ID, s.piKnown("")), s.ready(r.Context(), v.User.ID)),
		"CanCreate": len(agents) < v.User.MaxAgents,
		"MaxAgents": v.User.MaxAgents,
		"GitHub":    s.Vault.Secret(r.Context(), v.User.ID, store.SecretGitHubToken) != "",
	})
}

func knownHarness(h string) bool {
	return h == store.HarnessClaude || h == store.HarnessPi || h == store.HarnessAgy
}

func (s *Server) createAgent(w http.ResponseWriter, r *http.Request, v *viewer) {
	name, harness := formValue(r, "name"), formValue(r, "harness")
	a := &store.Agent{Name: name, Harness: harness}
	// The form comes back as it was filled in; its address stays the
	// form's own, so reloading does not post it again.
	refuse := func(why string) {
		w.Header().Set("HX-Replace-Url", "/agents/new")
		s.newAgentForm(w, r, v, http.StatusUnprocessableEntity, a, why)
	}
	if !knownHarness(harness) {
		a.Harness = store.HarnessClaude
		refuse("Pick a harness.")
		return
	}
	if harness == store.HarnessPi {
		a.PiProvider = formValue(r, "provider")
	}
	a.Model, a.Effort = formModel(r, harness, a.PiProvider), formEffort(r, harness)
	if !agentName.MatchString(name) {
		refuse("Agent names are up to 40 letters, digits, spaces, dots, dashes or underscores, and start with a letter or digit.")
		return
	}
	image := formValue(r, "image")
	if image == "" {
		image = newAgentFamily
	}
	var cloneURL, dir string
	if repo := formValue(r, "repo"); repo != "" {
		var err error
		if cloneURL, dir, err = orchestrator.ParseRepo(repo); err != nil {
			refuse("Repository: " + err.Error() + ".")
			return
		}
	}
	err := s.Agents.CreateAgent(r.Context(), v.User, a, image)
	switch {
	case errors.Is(err, orchestrator.ErrQuota):
		refuse("You already have as many agents as your account allows.")
		return
	case errors.Is(err, store.ErrConflict):
		refuse("You already have an agent with that name.")
		return
	case err != nil:
		refuse("Could not create the agent: " + err.Error())
		return
	}
	s.audit(r, v, "agent.create", "agent="+a.ID+" name="+a.Name)
	if cloneURL != "" {
		setup := formValue(r, "setup") == "on"
		s.Agents.StartFromRepo(a.ID, cloneURL, dir, setup)
		s.audit(r, v, "agent.clone", "agent="+a.ID+" repo="+cloneURL)
		msg := "Cloning " + cloneURL + " into /workspace/" + dir + "."
		if setup {
			msg += " Then " + a.Name + " sets it up and reports back below; that takes a few minutes."
		}
		s.setFlash(w, msg)
	}
	http.Redirect(w, r, "/agents/"+a.ID, http.StatusSeeOther)
}

// The agent page has tabs; each is its own URL so it can be linked and
// reloaded, and saving a form returns to the tab it came from.
func (s *Server) agentPage(w http.ResponseWriter, r *http.Request, v *viewer) {
	s.agentTab(w, r, v, "overview", "agent.html", "")
}

func (s *Server) agentChatsPage(w http.ResponseWriter, r *http.Request, v *viewer) {
	s.agentTab(w, r, v, "chats", "agent-chats.html", "Chats")
}

func (s *Server) agentSettingsPage(w http.ResponseWriter, r *http.Request, v *viewer) {
	s.agentTab(w, r, v, "settings", "agent-settings.html", "Settings")
}

func (s *Server) agentTab(w http.ResponseWriter, r *http.Request, v *viewer, tab, page, title string) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.fail(w, r, v, http.StatusNotFound, "No such agent.")
		return
	}
	if title == "" {
		title = a.Name
	} else {
		title = a.Name + " " + strings.ToLower(title)
	}
	s.render(w, r, v, page, title, "agents", s.agentData(r, a, tab))
}

// agentData is what every tab of the agent page shows or may show.
func (s *Server) agentData(r *http.Request, a *store.Agent, tab string) map[string]any {
	ctx := r.Context()
	code, expires, _ := s.Agents.LinkCode(ctx, a.ID, false)
	accounts, _ := s.Store.Accounts(ctx, a.UserID)
	// A /link code can go to a number that is still linked; a WhatsApp
	// agent answers through the agent chosen for it instead.
	var linkable []*store.Account
	for _, acct := range accounts {
		if !acct.AgentAPI() && acct.Status != store.AccountLoggedOut {
			linkable = append(linkable, acct)
		}
	}
	d := map[string]any{
		"Tab":         tab,
		"Agent":       s.view(ctx, a, accounts, s.ready(ctx, a.UserID)),
		"Limit":       s.Agents.OverLimit(ctx, a),
		"LinkVia":     linkable,
		"LinkCode":    code,
		"LinkExpires": expires,
		"Accounts":    accounts,
		"NewerImage":  s.Agents.NewerImage(a),
		"OwnCopies":   s.Agents.OwnCopies(a),
	}
	switch tab {
	case "overview":
		turns, _ := s.Store.Turns(ctx, a.ID, 30)
		d["Turns"], d["Running"] = turns, runningTurn(s.Agents.Status(a.ID), turns)
		d["Tasks"] = s.taskViews(ctx, a)
	case "settings":
		d["Fields"] = newAgentFields(a, s.Vault.Providers(ctx, a.UserID, s.piKnown(a.Image)), s.ready(ctx, a.UserID))
		d["Memory"] = memoryChoice(a.MemoryMB)
		if s.Agents.Previews() {
			ps, _ := s.Store.Previews(ctx, a.ID)
			links := []previewView{}
			for _, p := range ps {
				links = append(links, previewView{Port: p.Port, URL: s.Agents.PreviewURL(p), Since: p.CreatedAt})
			}
			d["Previews"] = links
		}
	}
	return d
}

func (s *Server) agentCard(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	accounts, _ := s.Store.Accounts(r.Context(), a.UserID)
	s.partial(w, "agent-row", s.view(r.Context(), a, accounts, s.ready(r.Context(), a.UserID)))
}

func (s *Server) updateAgent(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	name := formValue(r, "name")
	if !agentName.MatchString(name) {
		s.refuse(w, r, "/agents/"+a.ID, "Agent names are up to 40 letters, digits, spaces, dots, dashes or underscores.")
		return
	}
	harness := formValue(r, "harness")
	if !knownHarness(harness) {
		harness = a.Harness
	}
	idle, _ := strconv.Atoi(formValue(r, "idle_minutes"))
	idle = min(max(idle, 1), 24*60)
	memory, _ := strconv.Atoi(formValue(r, "memory_mb"))
	memory = min(max(memory, 512), 65536)
	a.Name, a.Harness = name, harness
	if r.Form.Has("vocabulary") {
		a.Vocabulary = strings.Join(strings.Fields(clipRunes(formValue(r, "vocabulary"), 500)), " ")
	}
	a.PiProvider = formValue(r, "provider")
	a.Model, a.Effort = formModel(r, harness, a.PiProvider), formEffort(r, harness)
	a.IdleTimeout = time.Duration(idle) * time.Minute
	a.MemoryMB = memory
	switch err := s.Agents.UpdateAgent(r.Context(), a); {
	case errors.Is(err, orchestrator.ErrBusy):
		s.refuse(w, r, "/agents/"+a.ID, "The agent is in the middle of a turn; switch harness when it is done.")
	case errors.Is(err, store.ErrConflict):
		s.refuse(w, r, "/agents/"+a.ID, "You already have an agent with that name.")
	case err != nil:
		s.refuse(w, r, "/agents/"+a.ID, "Could not save: "+err.Error())
	default:
		s.audit(r, v, "agent.update", "agent="+a.ID)
		s.back(w, r, "/agents/"+a.ID, "Saved.")
	}
}

func (s *Server) upgradeImage(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	latest, err := s.Agents.UpgradeImage(r.Context(), a.ID)
	switch {
	case errors.Is(err, orchestrator.ErrBusy):
		s.refuse(w, r, "/agents/"+a.ID, inUse(a))
	case errors.Is(err, orchestrator.ErrUpToDate):
		s.back(w, r, "/agents/"+a.ID, "Already on the newest image.")
	case err != nil:
		s.refuse(w, r, "/agents/"+a.ID, "Could not upgrade: "+err.Error())
	default:
		s.audit(r, v, "agent.image", "agent="+a.ID+" image="+latest)
		s.back(w, r, "/agents/"+a.ID, "Now on "+latest+". It boots from the new image with the next message.")
	}
}

// upgradeAll moves every agent with a newer image onto it, skipping the
// busy ones rather than waiting for them.
func (s *Server) upgradeAll(w http.ResponseWriter, r *http.Request, v *viewer) {
	agents, _ := s.Store.Agents(r.Context(), v.User.ID)
	var done, busy, failed []string
	for _, a := range agents {
		latest, err := s.Agents.UpgradeImage(r.Context(), a.ID)
		switch {
		case errors.Is(err, orchestrator.ErrUpToDate):
		case errors.Is(err, orchestrator.ErrBusy):
			busy = append(busy, a.Name)
		case err != nil:
			failed = append(failed, a.Name)
		default:
			done = append(done, a.Name)
			s.audit(r, v, "agent.image", "agent="+a.ID+" image="+latest)
		}
	}
	msg := "Nothing to upgrade."
	if len(done) > 0 {
		msg = "Upgraded " + strings.Join(done, ", ") + "; each boots from the new image with its next message."
	}
	if len(busy) > 0 {
		msg += " Busy, so not upgraded: " + strings.Join(busy, ", ") + "."
	}
	if len(failed) > 0 {
		msg += " Could not upgrade: " + strings.Join(failed, ", ") + "."
		s.refuse(w, r, "/", msg)
		return
	}
	s.back(w, r, "/", msg)
}

func (s *Server) useImageHarnesses(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	switch err := s.Agents.UseImageHarnesses(r.Context(), a.ID); {
	case errors.Is(err, orchestrator.ErrBusy):
		s.refuse(w, r, "/agents/"+a.ID+"/settings", inUse(a))
	case err != nil:
		s.refuse(w, r, "/agents/"+a.ID+"/settings", "Could not remove its own copy: "+err.Error())
	default:
		s.audit(r, v, "agent.harness_reset", "agent="+a.ID)
		s.back(w, r, "/agents/"+a.ID+"/settings", "Removed. It runs the image's version from its next message.")
	}
}

// taskView is a scheduled task as the agent page shows it.
type taskView struct {
	*store.Task
	When string // "every weekday at 09:00" or "once"
	Next string
}

func (s *Server) taskViews(ctx context.Context, a *store.Agent) []taskView {
	tasks, _ := s.Store.Tasks(ctx, a.ID)
	loc := s.Agents.Location(ctx, a)
	var out []taskView
	for _, t := range tasks {
		v := taskView{Task: t, When: "once", Next: t.NextRun.In(loc).Format("Mon 2 Jan 15:04 MST")}
		if t.Cron != "" {
			v.When = describeCron(t.Cron)
		}
		out = append(out, v)
	}
	return out
}

func (s *Server) taskAction(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	ctx := r.Context()
	t, err := s.Store.Task(ctx, r.PathValue("tid"))
	if err != nil || t.AgentID != a.ID {
		s.gone(w, r, v)
		return
	}
	switch r.PathValue("action") {
	case "pause":
		s.Agents.PauseTask(ctx, a, t, true)
		s.back(w, r, "/agents/"+a.ID, "Paused "+t.Name+".")
	case "resume":
		next, _ := s.Agents.PauseTask(ctx, a, t, false)
		s.back(w, r, "/agents/"+a.ID, "Resumed "+t.Name+"; next "+next.In(s.Agents.Location(ctx, a)).Format("Mon 2 Jan 15:04")+".")
	case "delete":
		s.Agents.DeleteTask(ctx, a, t)
		s.audit(r, v, "task.delete", "agent="+a.ID+" task="+t.ID)
		s.back(w, r, "/agents/"+a.ID, "Deleted "+t.Name+".")
	default:
		http.NotFound(w, r)
	}
}

// workAtRisk lists, for the delete dialog, work in the agent's git
// repositories that deleting it would lose.
func (s *Server) workAtRisk(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	repos, err := s.Agents.WorkAtRisk(r.Context(), a.ID)
	data := map[string]any{"Repos": repos}
	if err != nil {
		data["Err"] = err.Error()
	}
	s.partial(w, "risk", data)
}

func (s *Server) wakeAgent(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	start := time.Now()
	if err := s.Agents.Wake(r.Context(), a.ID); err != nil {
		s.refuse(w, r, "/agents/"+a.ID, "Could not wake the agent: "+err.Error())
		return
	}
	s.back(w, r, "/agents/"+a.ID, a.Name+" woke in "+humanDuration(time.Since(start))+".")
}

func (s *Server) sleepAgent(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	state, err := s.Agents.Sleep(r.Context(), a.ID)
	switch {
	case errors.Is(err, orchestrator.ErrBusy):
		s.refuse(w, r, "/agents/"+a.ID, inUse(a))
	case err != nil:
		s.refuse(w, r, "/agents/"+a.ID, "Could not put the agent to sleep: "+err.Error())
	case state == sandbox.Checkpointed:
		s.back(w, r, "/agents/"+a.ID, a.Name+" is asleep. Its background processes are saved, and carry on when it wakes.")
	default:
		s.back(w, r, "/agents/"+a.ID, a.Name+" is asleep.")
	}
}

func (s *Server) restartAgent(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	was, err := s.Agents.Restart(r.Context(), a.ID)
	switch {
	case errors.Is(err, orchestrator.ErrBusy):
		s.refuse(w, r, "/agents/"+a.ID, inUse(a))
	case err != nil:
		s.refuse(w, r, "/agents/"+a.ID, "Could not restart: "+err.Error())
	default:
		s.audit(r, v, "agent.restart", "agent="+a.ID+" was="+was)
		s.back(w, r, "/agents/"+a.ID, a.Name+" is stopped. It boots fresh with the next message.")
	}
}

func (s *Server) stopTurn(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	if s.Agents.Abort(a.ID) {
		s.back(w, r, "/agents/"+a.ID, "Stopping what is running.")
	} else {
		s.back(w, r, "/agents/"+a.ID, "Nothing was running.")
	}
}

func (s *Server) newSession(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	k, ok := s.threadKey(r, a)
	if !ok {
		http.Error(w, "no such chat", http.StatusBadRequest)
		return
	}
	if err := s.Agents.NewSession(r.Context(), k); err != nil {
		s.refuse(w, r, "/agents/"+a.ID+"/chats", "The agent is in the middle of a turn.")
		return
	}
	s.back(w, r, "/agents/"+a.ID+"/chats", "The next message there starts a fresh conversation.")
}

// threadKey reads the conversation a form picked: "" for the web
// console's own, or ACCOUNT/CHAT for one of the agent's chats.
func (s *Server) threadKey(r *http.Request, a *store.Agent) (store.ThreadKey, bool) {
	k := store.ThreadKey{AgentID: a.ID}
	v := formValue(r, "thread")
	if v == "" {
		return k, true
	}
	account, chat, ok := strings.Cut(v, "/")
	if !ok {
		return k, false
	}
	route, err := s.Store.Route(r.Context(), account, chat)
	if err != nil || route.AgentID != a.ID {
		return k, false
	}
	k.AccountID, k.ChatJID = account, chat
	return k, true
}

func (s *Server) newLinkCode(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	if _, _, err := s.Agents.LinkCode(r.Context(), a.ID, true); err != nil {
		s.refuse(w, r, "/agents/"+a.ID, "Could not make a code: "+err.Error())
		return
	}
	s.back(w, r, "/agents/"+a.ID, "")
}

func (s *Server) prompt(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	text := formValue(r, "text")
	if text == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	k, ok := s.threadKey(r, a)
	if !ok {
		http.Error(w, "no such chat", http.StatusBadRequest)
		return
	}
	s.Agents.Prompt(k, text)
	s.audit(r, v, "agent.prompt", "agent="+a.ID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteAgent(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	if formValue(r, "confirm") != a.Name {
		s.refuse(w, r, "/agents/"+a.ID, "Type the agent's name to confirm deleting it.")
		return
	}
	if err := s.Agents.DeleteAgent(r.Context(), a.ID); err != nil {
		s.refuse(w, r, "/agents/"+a.ID, "Could not delete: "+err.Error())
		return
	}
	s.audit(r, v, "agent.delete", "agent="+a.ID+" name="+a.Name)
	s.setFlash(w, "Deleted "+a.Name+" and everything in its sandbox.")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) deleteRoute(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	ctx := r.Context()
	route, err := s.Store.Route(ctx, formValue(r, "account"), formValue(r, "chat"))
	if err != nil || route.AgentID != a.ID {
		s.gone(w, r, v)
		return
	}
	s.Store.DeleteRoute(ctx, route.AccountID, route.ChatJID)
	s.audit(r, v, "route.unlink", "agent="+a.ID+" chat="+route.ChatJID)
	s.back(w, r, "/agents/"+a.ID, a.Name+" no longer answers in "+chatName(route)+".")
}

type previewView struct {
	Port  int
	URL   string
	Since time.Time
}

func (s *Server) deletePreviews(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	n, err := s.Store.DeletePreviews(r.Context(), a.ID)
	if err != nil {
		s.fail(w, r, v, http.StatusInternalServerError, "Could not turn the links off.")
		return
	}
	s.audit(r, v, "preview.delete", fmt.Sprintf("agent=%s ports=%d", a.ID, n))
	s.back(w, r, "/agents/"+a.ID+"/settings", "Preview links turned off.")
}

func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func (s *Server) routeTriggers(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		s.gone(w, r, v)
		return
	}
	ctx := r.Context()
	route, err := s.Store.Route(ctx, formValue(r, "account"), formValue(r, "chat"))
	if err != nil || route.AgentID != a.ID {
		s.gone(w, r, v)
		return
	}
	owner, others := formValue(r, "owner"), formValue(r, "others")
	if !store.ValidTrigger(owner) || !store.ValidTrigger(others) {
		http.Error(w, "unknown setting", http.StatusBadRequest)
		return
	}
	if err := s.Store.SetRouteTriggers(ctx, route.AccountID, route.ChatJID, owner, others); err != nil {
		s.refuse(w, r, "/agents/"+a.ID, "Could not save: "+err.Error())
		return
	}
	if h := formValue(r, "history"); h != "" && (h == "on") != route.History {
		if err := s.Store.SetRouteHistory(ctx, route.AccountID, route.ChatJID, h == "on"); err != nil {
			s.refuse(w, r, "/agents/"+a.ID, "Could not save: "+err.Error())
			return
		}
		s.audit(r, v, "route.history", fmt.Sprintf("agent=%s chat=%s on=%v", a.ID, route.ChatJID, h == "on"))
	}
	s.audit(r, v, "route.triggers", "agent="+a.ID+" chat="+route.ChatJID+" owner="+owner+" others="+others)
	s.back(w, r, "/agents/"+a.ID, "Saved.")
}
