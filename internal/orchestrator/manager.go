package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/rahimnathwani/hermitator/internal/hostcmd"
	"github.com/rahimnathwani/hermitator/internal/im"
	"github.com/rahimnathwani/hermitator/internal/sandbox"
	"github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/vault"
)

// Config holds the orchestrator's settings.
type Config struct {
	// AgentsDir holds one directory per agent.
	AgentsDir string
	Images    *sandbox.Images
	// Tools is the guest bundle new boots mount.
	Tools  string
	Subnet netip.Prefix
	// Debounce is how long to wait for follow-up messages (a caption
	// typed after a photo, say) before starting a turn.
	Debounce time.Duration
	// ReapInterval is how often idle sandboxes are looked for.
	ReapInterval time.Duration
	// MaxTurn bounds a single turn.
	MaxTurn time.Duration
	// Parallel is how many turns one agent may run at once, each in a
	// conversation of its own (see actor.parallel): 0 is 3, 1 is one at a
	// time.
	Parallel int
	// RetryNoticeDelay is how long to wait between attempts to tell chats
	// that a restart interrupted their turn.
	RetryNoticeDelay time.Duration
	// ShellTimeout bounds a /sh command.
	ShellTimeout time.Duration
	// StallAfter is how long a turn may go without any sign of progress
	// before the chat is told, once.
	StallAfter time.Duration
	// ProgressAfter is how long a turn runs before the chat gets a
	// progress note, and ProgressEvery how often the note is brought up
	// to date.
	ProgressAfter time.Duration
	ProgressEvery time.Duration
	// ResendInterval is how often texts that failed to send are retried.
	ResendInterval time.Duration
	// PublicURL is the web UI's address, used in replies.
	PublicURL string
	// CompactAbove overrides the conversation size, in tokens, compacted
	// before an agent sleeps.
	CompactAbove int
	// PreviewDomain is where preview links live; empty turns them off.
	PreviewDomain string
	// PreviewKey derives preview links' secrets.
	PreviewKey []byte
	// PreviewLoopback sends preview requests to 127.0.0.1, for the
	// unsafe-local runtime, where agents' servers run on the host.
	PreviewLoopback bool
	// StateDir holds the few files the manager keeps across restarts of
	// its own, such as who asked for one; empty keeps none.
	StateDir string
	// AgentDiskLimit is how much disk, in bytes, an agent's own files may
	// take before it is stopped and its turns wait (disk.go): 0 is 50 GiB,
	// negative no limit.
	AgentDiskLimit int64
	// DiskReserve is the free space, in bytes, under which every agent is
	// stopped and turns wait: 0 is the smaller of a tenth of the disk and
	// 20 GiB, negative never.
	DiskReserve int64
	// DiskInterval is how often the disk guard looks; negative never.
	DiskInterval time.Duration
	// DiskFree and DiskUsed measure the agents' disk and one agent's use
	// of it; tests replace them.
	DiskFree func(dir string) (free, total int64, err error)
	DiskUsed func(spec *sandbox.Spec) (int64, error)
}

// Manager is the orchestrator.
type Manager struct {
	cfg   Config
	store *store.Store
	vault *vault.Vault
	rt    sandbox.Runtime
	log   *slog.Logger
	hub   hub

	msgr    im.Messenger
	replies sentReplies
	// tagging holds the chats whose member tag is being set right now.
	tagging sync.Map
	// bg counts background deliveries in flight, and loops the goroutines
	// that run until the context ends (actors, the reaper, the scheduler,
	// the resender), for Wait. stopped, under mu, is set by Wait, after
	// which no actor starts a loop.
	bg      sync.WaitGroup
	loops   sync.WaitGroup
	stopped bool
	stt     Transcriber
	tts     Speaker
	host    *hostcmd.Commands
	disk    diskGuard

	ctx    context.Context
	mu     sync.Mutex
	actors map[string]*actor
	links  linkGuard
	// checking holds the tasks whose checks are running.
	checking map[string]bool
}

// New creates a Manager. Call Start before handing it messages.
func New(cfg Config, st *store.Store, v *vault.Vault, rt sandbox.Runtime, log *slog.Logger) *Manager {
	if cfg.Debounce == 0 {
		cfg.Debounce = 1500 * time.Millisecond
	}
	if cfg.ReapInterval == 0 {
		cfg.ReapInterval = 15 * time.Second
	}
	if cfg.MaxTurn == 0 {
		cfg.MaxTurn = 2 * time.Hour
	}
	if cfg.Parallel == 0 {
		cfg.Parallel = 3
	}
	if cfg.RetryNoticeDelay == 0 {
		cfg.RetryNoticeDelay = 15 * time.Second
	}
	if cfg.ShellTimeout == 0 {
		cfg.ShellTimeout = 2 * time.Minute
	}
	if cfg.StallAfter == 0 {
		cfg.StallAfter = 10 * time.Minute
	}
	if cfg.ProgressAfter == 0 {
		cfg.ProgressAfter = time.Minute
	}
	if cfg.ProgressEvery == 0 {
		cfg.ProgressEvery = 30 * time.Second
	}
	if cfg.ResendInterval == 0 {
		cfg.ResendInterval = 10 * time.Second
	}
	if cfg.DiskInterval == 0 {
		cfg.DiskInterval = 2 * time.Minute
	}
	if cfg.DiskFree == nil {
		cfg.DiskFree = statfsFree
	}
	if cfg.DiskUsed == nil {
		cfg.DiskUsed = (*sandbox.Spec).DiskUsage
	}
	m := &Manager{cfg: cfg, store: st, vault: v, rt: rt, log: log, actors: map[string]*actor{}, checking: map[string]bool{}, msgr: nopMessenger{}}
	m.host = &hostcmd.Commands{Store: st, Vault: v, Agents: hostAgents{m}, Images: cfg.Images, StateDir: cfg.StateDir, Log: log}
	return m
}

// SetMessenger connects the manager to the chat gateway.
func (m *Manager) SetMessenger(msgr im.Messenger) { m.msgr = msgr }

// SetTranscriber enables voice note transcription.
func (m *Manager) SetTranscriber(t Transcriber) { m.stt = t }

// SetSpeaker lets agents answer in voice.
func (m *Manager) SetSpeaker(s Speaker) { m.tts = s }

func (m *Manager) canSpeak() bool { return m.tts != nil && m.tts.Available() }

// Start reconciles stored agent state with the runtime and starts the
// reaper. Sandboxes that were running before a restart keep running and
// are put to sleep once they have been idle for their timeout.
func (m *Manager) Start(ctx context.Context) error {
	m.ctx = ctx
	cut, err := m.store.InterruptRunningTurns(ctx)
	if err != nil {
		return err
	}
	if len(cut) > 0 {
		m.log.Warn("marked turns interrupted by restart", "count", len(cut))
		go m.tellInterrupted(cut)
	}
	m.goLoop(m.scheduler)
	m.goLoop(m.resender)
	m.tellRestarted()
	agents, err := m.store.Agents(ctx, "")
	if err != nil {
		return err
	}
	var dirs []string
	for _, a := range agents {
		m.renumber(ctx, a)
		spec, err := m.Spec(a)
		if err != nil {
			m.log.Warn("agent has no usable spec", "agent", a.ID, "err", err)
			continue
		}
		dirs = append(dirs, spec.Dir)
		st, err := m.rt.State(ctx, spec)
		if err != nil {
			m.log.Warn("state", "agent", a.ID, "err", err)
			continue
		}
		if st != a.State {
			m.store.SetAgentState(ctx, a.ID, st)
		}
		if st == sandbox.Running {
			m.actor(a.ID)
		}
		cleanSpool(spec)
	}
	if m.cfg.Tools != "" {
		sandbox.PruneTools(filepath.Dir(m.cfg.Tools), m.cfg.Tools, dirs)
	}
	m.goLoop(func() { m.reapLoop(ctx) })
	m.goLoop(func() { m.diskLoop(ctx) })
	return nil
}

// goBackground runs f on its own goroutine, counted for Wait, unless Wait
// has begun: an Add to bg while Wait waits on it is a race, and the work
// would outlive the manager anyway. It reports whether f was started.
func (m *Manager) goBackground(f func()) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return false
	}
	m.bg.Add(1)
	go func() {
		defer m.bg.Done()
		f()
	}()
	return true
}

// goLoop runs f, which returns when the manager's context ends, on its own
// goroutine, for Wait to wait for.
func (m *Manager) goLoop(f func()) {
	m.loops.Add(1)
	go func() {
		defer m.loops.Done()
		f()
	}()
}

// renumber moves an agent whose address is outside the configured subnet,
// as happens when HERMITATOR_SUBNET changes. A sandbox that is running or
// checkpointed holds its old address in memory, so it is stopped first.
func (m *Manager) renumber(ctx context.Context, a *store.Agent) {
	if ip, err := netip.ParseAddr(a.IP); err == nil && m.cfg.Subnet.Contains(ip) {
		return
	}
	if spec, err := m.Spec(a); err == nil {
		if st, _ := m.rt.State(ctx, spec); st != sandbox.Stopped {
			m.log.Warn("stopping agent to move it to the new subnet; running processes are lost", "agent", a.ID, "state", st)
			m.rt.Stop(ctx, spec)
		}
	}
	ip, err := m.store.ReassignAgentIP(ctx, a.ID, m.cfg.Subnet)
	if err != nil {
		m.log.Error("renumber agent", "agent", a.ID, "err", err)
		return
	}
	m.log.Info("agent moved to the configured subnet", "agent", a.ID, "from", a.IP, "to", ip)
	a.IP = ip
	if u, err := m.store.User(ctx, a.UserID); err == nil && u.Egress {
		m.routeEgress(ctx, a, true)
	}
}

// cleanSpool removes finished jobs a previous process never collected.
func cleanSpool(spec *sandbox.Spec) {
	spec.Spool().Sweep()
}

func (m *Manager) reapLoop(ctx context.Context) {
	t := time.NewTicker(m.cfg.ReapInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.mu.Lock()
			actors := make([]*actor, 0, len(m.actors))
			for _, a := range m.actors {
				actors = append(actors, a)
			}
			m.mu.Unlock()
			for _, a := range actors {
				a.do(func(a *actor) { a.reap() })
			}
		}
	}
}

// actor returns the actor for an agent, starting it if needed.
func (m *Manager) actor(agentID string) *actor {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a := m.actors[agentID]; a != nil {
		return a
	}
	ctx, cancel := context.WithCancel(m.ctx)
	a := &actor{m: m, id: agentID, inbox: make(chan func(*actor), 256), cancel: cancel, lastActive: time.Now()}
	if ag, err := m.store.Agent(ctx, agentID); err == nil {
		a.state = ag.State
		if a.state != sandbox.Running {
			// Asleep, it was last active when it last did something: a
			// check that wakes it for a moment must not count as activity.
			a.lastActive = ag.LastActive
		}
	}
	m.actors[agentID] = a
	if !m.stopped {
		m.goLoop(func() { a.loop(ctx) })
	}
	return a
}

func (m *Manager) dropActor(agentID string) {
	m.mu.Lock()
	a := m.actors[agentID]
	delete(m.actors, agentID)
	m.mu.Unlock()
	if a != nil {
		a.cancel()
	}
}

// Subscribe streams UI events for an agent.
func (m *Manager) Subscribe(agentID string) (<-chan UIEvent, func()) {
	return m.hub.subscribe(agentID)
}

// Spec builds the sandbox description for an agent.
func (m *Manager) Spec(a *store.Agent) (*sandbox.Spec, error) {
	img, err := m.cfg.Images.Resolve(a.Image)
	if err != nil {
		return nil, err
	}
	ip, err := netip.ParseAddr(a.IP)
	if err != nil {
		return nil, fmt.Errorf("agent %s has a bad address %q", a.ID, a.IP)
	}
	return &sandbox.Spec{
		ID:       a.ID,
		Dir:      filepath.Join(m.cfg.AgentsDir, a.ID),
		Image:    img,
		IP:       ip,
		MemoryMB: a.MemoryMB,
		Tools:    m.cfg.Tools,
	}, nil
}

// ErrNoEgress is returned when the egress proxy does not run here.
var ErrNoEgress = errors.New("the egress proxy is not running on this host")

// ErrQuota is returned when a user already has as many agents as allowed.
var ErrQuota = errors.New("agent limit reached")

// CreateAgent pins the current version of the requested image family and
// stores the agent. The sandbox is created on first wake.
func (m *Manager) CreateAgent(ctx context.Context, owner *store.User, a *store.Agent, family string) error {
	n, err := m.store.CountAgents(ctx, owner.ID)
	if err != nil {
		return err
	}
	if n >= owner.MaxAgents {
		return ErrQuota
	}
	img, err := m.cfg.Images.Current(family)
	if err != nil {
		return err
	}
	a.UserID = owner.ID
	a.Image = img
	if err := m.store.CreateAgent(ctx, a, m.cfg.Subnet); err != nil {
		return err
	}
	if owner.Egress {
		m.routeEgress(ctx, a, true)
	}
	return nil
}

// DeleteAgent tears down an agent's sandbox and all of its files.
func (m *Manager) DeleteAgent(ctx context.Context, agentID string) error {
	a, err := m.store.Agent(ctx, agentID)
	if err != nil {
		return err
	}
	m.actor(agentID).call(func(a *actor) error {
		a.abort()
		return nil
	})
	m.dropActor(agentID)
	// Its address may go to another agent, which must not inherit its route.
	m.routeEgress(ctx, a, false)
	if spec, err := m.Spec(a); err == nil {
		if err := m.rt.Destroy(ctx, spec); err != nil {
			return err
		}
	} else {
		os.RemoveAll(filepath.Join(m.cfg.AgentsDir, agentID))
	}
	return m.store.DeleteAgent(ctx, agentID)
}

// Status is a snapshot of an agent's activity.
type Status struct {
	State      string
	Busy       bool
	Queued     int
	Holds      int
	LastActive time.Time
	// Since is when the longest-running turn started, and Doing its
	// latest step.
	Since time.Time
	Doing string
	// Turns are all the running turns, longest-running first.
	Turns []TurnStatus
}

// TurnStatus is one running turn.
type TurnStatus struct {
	Thread store.ThreadKey
	Since  time.Time
	Doing  string
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// In is the turn running in conversation k, if there is one.
func (s Status) In(k store.ThreadKey) (TurnStatus, bool) {
	for _, t := range s.Turns {
		if t.Thread == k {
			return t, true
		}
	}
	return TurnStatus{}, false
}

// Status reports what an agent is doing.
func (m *Manager) Status(agentID string) Status {
	var st Status
	m.mu.Lock()
	a := m.actors[agentID]
	m.mu.Unlock()
	if a == nil {
		return st
	}
	a.call(func(a *actor) error {
		st = Status{State: a.state, Busy: a.busy(), Queued: len(a.pending), Holds: a.holds, LastActive: a.lastActive}
		for _, t := range a.turns {
			ts := TurnStatus{Thread: t.key, Since: t.started}
			if p := t.progress.Load(); p != nil {
				ts.Doing = p.doing
			}
			st.Turns = append(st.Turns, ts)
		}
		// A compaction has no start time; real turns say more.
		slices.SortFunc(st.Turns, func(x, y TurnStatus) int {
			if x.Since.IsZero() != y.Since.IsZero() {
				return cmp.Compare(boolInt(x.Since.IsZero()), boolInt(y.Since.IsZero()))
			}
			return x.Since.Compare(y.Since)
		})
		if len(st.Turns) > 0 {
			st.Since, st.Doing = st.Turns[0].Since, st.Turns[0].Doing
		}
		return nil
	})
	return st
}

// Prompt queues a message typed in the web UI, continuing the
// conversation k: the console's own, or one of the agent's chats'.
func (m *Manager) Prompt(k store.ThreadKey, text string) {
	msg := im.Message{Text: text, FromMe: true, Owner: true, Time: time.Now(), SenderName: "web",
		ThreadAccount: k.AccountID, ThreadChat: k.ChatJID}
	m.actor(k.AgentID).do(func(a *actor) { a.enqueue(msg) })
}

// Wake boots or restores an agent's sandbox without running a turn.
func (m *Manager) Wake(ctx context.Context, agentID string) error {
	release, err := m.Hold(ctx, agentID)
	if err != nil {
		return err
	}
	release()
	return nil
}

// Sleep suspends an agent now.
func (m *Manager) Sleep(ctx context.Context, agentID string) (string, error) {
	var state string
	err := m.actor(agentID).call(func(a *actor) error {
		var err error
		state, err = a.suspend(ctx)
		return err
	})
	return state, err
}

// AbortIn stops the turn running in conversation k. It reports whether
// one was, and how many others are running in other conversations.
func (m *Manager) AbortIn(k store.ThreadKey) (aborted bool, others int) {
	m.actor(k.AgentID).call(func(a *actor) error {
		if t := a.turns[k]; t != nil {
			t.kill(m)
			aborted = true
		}
		others = len(a.turns)
		if aborted {
			others--
		}
		return nil
	})
	return aborted, others
}

// Abort stops all of an agent's running turns. It reports whether any
// was running.
func (m *Manager) Abort(agentID string) bool {
	var aborted bool
	m.actor(agentID).call(func(a *actor) error {
		aborted = a.abort()
		return nil
	})
	return aborted
}

// StopAll aborts an agent's running turns and withdraws every message
// waiting for one, as after an outage, when they would each start a turn.
// It reports whether a turn was running and how many it withdrew. A
// scheduled run withdrawn this way runs again at its next time.
func (m *Manager) StopAll(agentID string) (aborted bool, withdrawn int) {
	var dropped []im.Message
	m.actor(agentID).call(func(a *actor) error {
		aborted = a.abort()
		dropped, a.pending = a.pending, nil
		return nil
	})
	for _, msg := range dropped {
		m.answered(msg)
		chatRef{m: m, msg: msg}.react("⏹")
	}
	return aborted, len(dropped)
}

// ErrBusy is returned when an agent, or the conversation in question, is
// in the middle of a turn.
var ErrBusy = errors.New("the agent is in the middle of a turn")

// NewSession makes a chat's next turn start a fresh conversation.
func (m *Manager) NewSession(ctx context.Context, k store.ThreadKey) error {
	return m.actor(k.AgentID).call(func(a *actor) error {
		if a.turns[k] != nil {
			return ErrBusy
		}
		a.forgetThread(k)
		return m.store.SetThreadSession(ctx, k, "")
	})
}

// Hold wakes an agent and keeps it awake until release is called. The web
// terminal and the Codex login hold their agent while they are open.
func (m *Manager) Hold(ctx context.Context, agentID string) (release func(), err error) {
	return m.holdAwake(ctx, agentID, true)
}

// holdAwake is Hold; with touch false, releasing it leaves the agent as idle
// as it was, so a check that woke it lets it sleep again at once.
func (m *Manager) holdAwake(ctx context.Context, agentID string, touch bool) (release func(), err error) {
	ag, err := m.store.Agent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	spec, err := m.Spec(ag)
	if err != nil {
		return nil, err
	}
	a := m.actor(agentID)
	a.call(func(a *actor) error { a.holds++; return nil })
	release = sync.OnceFunc(func() {
		a.do(func(a *actor) {
			a.holds--
			if touch {
				a.lastActive = time.Now()
			}
		})
	})
	if _, err := m.rt.Wake(ctx, spec); err != nil {
		release()
		return nil, err
	}
	a.do(func(a *actor) { a.setState(sandbox.Running) })
	return release, nil
}

type nopMessenger struct{}

func (nopMessenger) SendText(context.Context, string, string, string) (string, error) {
	return "", nil
}
func (nopMessenger) SendReply(context.Context, string, string, string, im.Quote) (string, error) {
	return "", nil
}
func (nopMessenger) SendNote(context.Context, string, string, string) (string, error) {
	return "", nil
}
func (nopMessenger) Edit(context.Context, string, string, string, string) error { return nil }
func (nopMessenger) SendFile(context.Context, string, string, string, []byte, string) error {
	return nil
}
func (nopMessenger) SendPoll(context.Context, string, string, string, []string) error { return nil }
func (nopMessenger) React(context.Context, string, string, string, string, string) error {
	return nil
}
func (nopMessenger) Typing(context.Context, string, string, bool) error { return nil }
func (nopMessenger) MarkRead(context.Context, string, string, string, string) error {
	return nil
}
func (nopMessenger) CreateGroup(context.Context, string, string, []string) (im.NewGroup, error) {
	return im.NewGroup{}, errors.ErrUnsupported
}
func (nopMessenger) LeaveGroup(context.Context, string, string) error      { return nil }
func (nopMessenger) TagSelf(context.Context, string, string, string) error { return nil }

// NewerImage returns the newest version of an agent's image family, or ""
// if the agent already runs it.
func (m *Manager) NewerImage(a *store.Agent) string {
	latest, err := m.cfg.Images.Current(sandbox.Family(a.Image))
	if err != nil || latest == a.Image {
		return ""
	}
	return latest
}

// ErrUpToDate is returned when there is no newer image to move to.
var ErrUpToDate = errors.New("the agent already runs the newest image")

// UpgradeImage moves an agent to the newest version of its image. The
// sandbox is stopped (a checkpoint cannot be restored over a different
// image) and boots from the new one next time; every file the agent made
// is kept, since it lives in the agent's own layer.
func (m *Manager) UpgradeImage(ctx context.Context, agentID string) (string, error) {
	var latest string
	err := m.actor(agentID).call(func(a *actor) error {
		if a.busy() || a.holds > 0 {
			return ErrBusy
		}
		ag, err := m.store.Agent(ctx, agentID)
		if err != nil {
			return err
		}
		if latest = m.NewerImage(ag); latest == "" {
			return ErrUpToDate
		}
		spec, err := m.Spec(ag)
		if err != nil {
			return err
		}
		if a.state == sandbox.Running {
			m.scrubCredentials(ctx, spec)
		}
		if err := m.rt.Stop(ctx, spec); err != nil {
			return err
		}
		a.setState(sandbox.Stopped)
		return m.store.SetAgentImage(ctx, agentID, latest)
	})
	return latest, err
}

// Restart stops an agent's sandbox and discards its checkpoint, so its
// next message boots it cold. Background processes end and files stay. A
// checkpointed sandbox otherwise keeps the guest tools it booted with
// forever, and the owner had no way to move it on. It returns the state
// the sandbox was in.
func (m *Manager) Restart(ctx context.Context, agentID string) (string, error) {
	var was string
	err := m.actor(agentID).call(func(a *actor) error {
		if a.busy() || a.holds > 0 {
			return ErrBusy
		}
		ag, err := m.store.Agent(ctx, agentID)
		if err != nil {
			return err
		}
		spec, err := m.Spec(ag)
		if err != nil {
			return err
		}
		was = a.state
		if a.state == sandbox.Running {
			m.scrubCredentials(ctx, spec)
		}
		if err := m.rt.Stop(ctx, spec); err != nil {
			return err
		}
		a.setState(sandbox.Stopped)
		return nil
	})
	return was, err
}

// OwnCopies lists the harnesses an agent installed over the image's.
func (m *Manager) OwnCopies(ag *store.Agent) []sandbox.OwnCopy {
	spec, err := m.Spec(ag)
	if err != nil {
		return nil
	}
	return spec.OwnCopies()
}

// UseImageHarnesses removes an agent's own Claude Code and pi, so it runs
// the image's again. The sandbox stops first, because its upper layer
// cannot change while mounted; files elsewhere are untouched.
func (m *Manager) UseImageHarnesses(ctx context.Context, agentID string) error {
	return m.actor(agentID).call(func(a *actor) error {
		if a.busy() || a.holds > 0 {
			return ErrBusy
		}
		ag, err := m.store.Agent(ctx, agentID)
		if err != nil {
			return err
		}
		spec, err := m.Spec(ag)
		if err != nil {
			return err
		}
		if a.state == sandbox.Running {
			m.scrubCredentials(ctx, spec)
		}
		if err := m.rt.Stop(ctx, spec); err != nil {
			return err
		}
		a.setState(sandbox.Stopped)
		return spec.DropOwnCopies()
	})
}

// UpdateAgent saves an agent's settings. Changing the harness starts a
// fresh conversation, because the two harnesses keep incompatible
// transcripts. A new memory limit applies from the next cold boot.
func (m *Manager) UpdateAgent(ctx context.Context, updated *store.Agent) error {
	return m.actor(updated.ID).call(func(a *actor) error {
		current, err := m.store.Agent(ctx, updated.ID)
		if err != nil {
			return err
		}
		switched := current.Harness != updated.Harness
		if switched && a.busy() {
			return ErrBusy
		}
		fitHarness(current, updated)
		if err := m.store.UpdateAgentSettings(ctx, updated); err != nil {
			return err
		}
		if switched {
			a.forgetThreads()
			return m.store.ClearThreads(ctx, updated.ID)
		}
		return nil
	})
}

// Wait blocks until background work the manager started has finished;
// call it after cancelling the context Start was given.
func (m *Manager) Wait() {
	m.mu.Lock()
	m.stopped = true
	m.mu.Unlock()
	m.bg.Wait()
	m.loops.Wait()
}
