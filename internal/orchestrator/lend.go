package orchestrator

import (
	"context"

	"github.com/rahimnathwani/hermitator/internal/login"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// Lend lends a sign-in one of the user's sandboxes (login.Lender): one
// already awake, else the most recently used, held awake until the loan
// is released.
func (m *Manager) Lend(ctx context.Context, userID string) (login.Loan, error) {
	ag, err := m.loginAgent(ctx, userID)
	if err != nil {
		return login.Loan{}, err
	}
	spec, err := m.Spec(ag)
	if err != nil {
		return login.Loan{}, err
	}
	release, err := m.Hold(ctx, ag.ID)
	if err != nil {
		return login.Loan{}, err
	}
	return login.Loan{Spec: spec, AgentID: ag.ID, Shared: m.rt.GuestShared(spec), Tools: m.rt.GuestTools(spec), Release: release}, nil
}

// loginAgent picks the sandbox a login runs in: one already awake, else
// the most recently used.
func (m *Manager) loginAgent(ctx context.Context, userID string) (*store.Agent, error) {
	agents, err := m.store.Agents(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(agents) == 0 {
		return nil, login.ErrNoAgent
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
