package web

import (
	"net/http"
	"time"

	"github.com/rahimnathwani/hermitator/internal/orchestrator"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// stateLabel is an agent's state in a word. A checkpointed and a stopped
// sandbox are both asleep to someone deciding whether to send a message;
// stateDetail has the difference.
func stateLabel(state string, busy bool) string {
	switch {
	case busy:
		return "working"
	case state == sandbox.Running:
		return "awake"
	}
	return "asleep"
}

// stateDetail says what a state means for the next message.
func stateDetail(state string, busy bool) string {
	switch {
	case busy:
		return "On a message now. Another in the same chat joins it or waits its turn."
	case state == sandbox.Running:
		return "Ready, and idle. It goes to sleep on its own."
	case state == sandbox.Checkpointed:
		return "Uses no memory. The next message wakes it, with its background processes as they were."
	}
	return "Uses no memory. The next message boots it, with every file it made."
}

// liveStatus is what an open page shows about an agent, sent when the page
// connects and after every change, so a page opened or reconnected in the
// middle of a turn is right too.
type liveStatus struct {
	Label  string `json:"label"`
	Detail string `json:"detail"`
	Busy   bool   `json:"busy"`
	Queued int    `json:"queued"`
}

func (s *Server) liveStatus(a *store.Agent) liveStatus {
	st := s.Agents.Status(a.ID)
	state := st.State
	if state == "" {
		state = a.State
	}
	return liveStatus{Label: stateLabel(state, st.Busy), Detail: stateDetail(state, st.Busy), Busy: st.Busy, Queued: st.Queued}
}

// settle is how long after an event the status is read: a turn's end is
// announced just before the agent stops counting it as running.
const settle = 250 * time.Millisecond

// agentEvents streams an agent's live activity to its page.
func (s *Server) agentEvents(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	events, stop := s.Agents.Subscribe(a.ID)
	defer stop()
	st, err := newStream(w)
	if err != nil {
		return
	}
	last := s.liveStatus(a)
	st.send("status", last)
	refresh := func() {
		if now := s.liveStatus(a); now != last {
			last = now
			st.send("status", now)
		}
	}
	tick := time.NewTicker(pingInterval)
	defer tick.Stop()
	var settled <-chan time.Time
	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-events:
			if ev.Kind == "state" {
				a.State = ev.State
			} else {
				st.send(ev.Kind, ev)
			}
			if ev.Kind != "event" {
				settled = time.After(settle)
			}
		case <-settled:
			settled = nil
			refresh()
		case <-tick.C:
			st.ping()
			refresh()
		}
	}
}

// agentLinked is polled by a page showing a /link code: once a chat is
// linked, the page reloads and says which.
func (s *Server) agentLinked(w http.ResponseWriter, r *http.Request, v *viewer) {
	a, err := s.agentFor(r, v)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	routes, _ := s.Store.RoutesForAgent(r.Context(), a.ID)
	if len(routes) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.setFlash(w, "Linked. "+a.Name+" now answers in "+chatName(routes[0])+".")
	w.Header().Set("HX-Refresh", "true")
}

func chatName(rt *store.Route) string {
	if rt.ChatName != "" {
		return rt.ChatName
	}
	return "that chat"
}

// runningTurn is the turn an agent is in the middle of, for a page opened
// after it began.
func runningTurn(st orchestrator.Status, turns []*store.Turn) *store.Turn {
	if !st.Busy {
		return nil
	}
	for _, t := range turns {
		if t.Status == store.TurnRunning {
			return t
		}
	}
	return nil
}
