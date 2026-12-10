package orchestrator

import (
	"context"
	"net/netip"

	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/store"
)

// egressRouter is a runtime that can send an agent's HTTPS through the
// egress proxy.
type egressRouter interface {
	SetEgress(ctx context.Context, ip netip.Addr, on bool) error
}

// Egress says whether the egress proxy runs on this host.
func (m *Manager) Egress() bool { return m.vault.Proxied() }

// SetEgress turns the egress proxy on or off for a user's agents. Agents
// that booted before the proxy existed do not trust it yet; idle ones are
// stopped so their next message boots them afresh (files are kept), and
// until then their turns carry real credentials as before. It reports how
// many agents still wait for that.
func (m *Manager) SetEgress(ctx context.Context, userID string, on bool) (waiting int, err error) {
	if !m.Egress() && on {
		return 0, ErrNoEgress
	}
	if err := m.store.SetEgress(ctx, userID, on); err != nil {
		return 0, err
	}
	m.vault.ForgetSecrets(userID)
	agents, _ := m.store.Agents(ctx, userID)
	for _, ag := range agents {
		m.routeEgress(ctx, ag, on)
		if !on {
			continue
		}
		spec, err := m.Spec(ag)
		if err != nil || spec.TrustsEgress() {
			continue
		}
		err = m.actor(ag.ID).call(func(a *actor) error {
			if a.busy() || a.holds > 0 {
				return ErrBusy
			}
			if a.state == sandbox.Running {
				m.scrubCredentials(ctx, spec)
			}
			if err := m.rt.Stop(ctx, spec); err != nil {
				return err
			}
			a.setState(sandbox.Stopped)
			return nil
		})
		if err != nil {
			waiting++
		}
	}
	return waiting, nil
}

func (m *Manager) routeEgress(ctx context.Context, ag *store.Agent, on bool) {
	r, ok := m.rt.(egressRouter)
	if !ok || ag.IP == "" {
		return
	}
	if ip, err := netip.ParseAddr(ag.IP); err == nil {
		if err := r.SetEgress(ctx, ip, on); err != nil {
			m.log.Warn("egress route", "agent", ag.ID, "err", err)
		}
	}
}
