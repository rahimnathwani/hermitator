// Package gateway connects hermitator to WhatsApp.
//
// One process holds a whatsmeow client for every linked account. Each
// account is a companion device of its owner's phone, exactly like
// WhatsApp Web, so messages the owner sends from their phone arrive here
// too, flagged as their own.
//
// It also polls, for every agent the owner created in WhatsApp and
// connected with an API key, WhatsApp's Agent Platform API (agentapi.go).
// Those accounts do less (one direct chat with the creator, no edits,
// reactions or polls), and the Messenger methods make up for it where
// they can.
package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"

	"github.com/rahimnathwani/hermitator/internal/im"
	hstore "github.com/rahimnathwani/hermitator/internal/store"
)

// Handler receives incoming messages. It reports whether the message is
// queued for a turn, which marks it done when it starts; any other
// message is done when the handler returns.
type Handler func(ctx context.Context, msg im.Message) (queued bool)

// inboundKeep is how long a message's ID is remembered, to recognise
// WhatsApp delivering it again.
const inboundKeep = 72 * time.Hour

// Gateway manages every linked WhatsApp account.
type Gateway struct {
	container *sqlstore.Container
	store     *hstore.Store
	log       *slog.Logger
	handler   Handler

	ctx      context.Context
	mu       sync.Mutex
	accounts map[string]*account
	pairings map[string]*Pairing
	sent     recent
	names    nameCache

	keys      Keys
	agentBase string
	agents    map[string]*agentAccount
}

type account struct {
	id     string
	client *whatsmeow.Client
	queue  chan im.Message
	// replayed hands over, once per process, messages a restart left
	// unanswered.
	replayed sync.Once
}

func init() {
	// This is the name the owner sees under Linked Devices on their phone.
	store.SetOSInfo("hermitator", [3]uint32{1, 0, 0})
	store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()
}

// Open opens (creating if needed) whatsmeow's device database.
func Open(ctx context.Context, path string, st *hstore.Store, log *slog.Logger) (*Gateway, error) {
	q := url.Values{}
	for _, p := range []string{"foreign_keys(1)", "journal_mode(WAL)", "busy_timeout(10000)"} {
		q.Add("_pragma", p)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	container := sqlstore.NewWithDB(db, "sqlite3", waLogger{log.With("component", "whatsmeow")})
	if err := container.Upgrade(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("upgrade %s: %w", path, err)
	}
	return &Gateway{
		container: container,
		store:     st,
		log:       log,
		accounts:  map[string]*account{},
		pairings:  map[string]*Pairing{},
		agents:    map[string]*agentAccount{},
	}, nil
}

// SetHandler sets where incoming messages go.
func (g *Gateway) SetHandler(h Handler) { g.handler = h }

// Start connects every linked account.
func (g *Gateway) Start(ctx context.Context) error {
	g.ctx = ctx
	accts, err := g.store.Accounts(ctx, "")
	if err != nil {
		return err
	}
	for _, a := range accts {
		if a.AgentAPI() {
			if a.Status == hstore.AccountLoggedOut || g.keys == nil {
				continue
			}
			if token := g.keys.Secret(ctx, a.UserID, a.KeySecret()); token != "" {
				g.startAgent(a, token)
			}
			continue
		}
		if a.JID == "" || a.Status == hstore.AccountLoggedOut {
			continue
		}
		jid, err := types.ParseJID(a.JID)
		if err != nil {
			g.log.Error("bad account jid", "account", a.ID, "jid", a.JID)
			continue
		}
		device, err := g.container.GetDevice(ctx, jid)
		if err != nil || device == nil {
			g.log.Warn("device missing from whatsmeow store; marking logged out", "account", a.ID)
			g.store.SetAccountStatus(ctx, a.ID, hstore.AccountLoggedOut, "")
			continue
		}
		client := whatsmeow.NewClient(device, waLogger{g.log.With("component", "whatsmeow", "account", a.ID)})
		g.attach(a.ID, client)
		if err := client.Connect(); err != nil {
			g.log.Error("connect", "account", a.ID, "err", err)
		}
	}
	go func() {
		<-ctx.Done()
		g.Close()
	}()
	return nil
}

// attach starts delivering a client's events for an account.
func (g *Gateway) attach(accountID string, client *whatsmeow.Client) {
	a := &account{id: accountID, client: client, queue: make(chan im.Message, 256)}
	g.mu.Lock()
	g.accounts[accountID] = a
	g.mu.Unlock()
	// WhatsApp is told a message arrived only once handleEvent has
	// written it down; by default it is told at once, and a message a
	// restart caught in between was lost.
	client.SynchronousAck = true
	client.AddEventHandler(func(evt any) { g.handleEvent(a, evt) })
	// whatsmeow calls handlers synchronously; hand messages to a goroutine
	// that preserves their order.
	go g.runQueue(g.ctx, a.id, a.queue)
}

// runQueue hands an account's messages to the handler, one at a time and
// in order.
func (g *Gateway) runQueue(ctx context.Context, accountID string, queue chan im.Message) {
	pruned := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-queue:
			if g.handler != nil && !g.handler(g.ctx, msg) {
				g.store.InboundDone(g.ctx, accountID, msg.ID)
			}
			if time.Since(pruned) > time.Hour {
				pruned = time.Now()
				g.store.PruneInbound(g.ctx, pruned.Add(-inboundKeep))
			}
		}
	}
}

// Close disconnects every client.
func (g *Gateway) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, a := range g.accounts {
		a.client.Disconnect()
	}
	for _, p := range g.pairings {
		p.cancel()
	}
	for _, a := range g.agents {
		a.cancel()
	}
}

func (g *Gateway) client(accountID string) (*whatsmeow.Client, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	a := g.accounts[accountID]
	if a == nil {
		return nil, fmt.Errorf("account %s is not connected", accountID)
	}
	return a.client, nil
}

// Connected reports whether an account's client is online.
func (g *Gateway) Connected(accountID string) bool {
	if a := g.agent(accountID); a != nil {
		return a.online.Load()
	}
	c, err := g.client(accountID)
	return err == nil && c.IsConnected() && c.IsLoggedIn()
}

// ApplyKind sets an account's presence to match whose number it is. An
// agent's number shows as online, which also makes typing indicators
// reliable. The owner's own number stays offline: a companion device that
// claims to be online stops the phone from getting notifications.
func (g *Gateway) ApplyKind(ctx context.Context, accountID string) error {
	acct, err := g.store.Account(ctx, accountID)
	if err != nil || acct.AgentAPI() {
		return err
	}
	cli, err := g.client(accountID)
	if err != nil {
		return err
	}
	if cli.Store.PushName == "" {
		return nil // presence needs a profile name; WhatsApp sets one soon after pairing
	}
	presence := types.PresenceAvailable
	if acct.Personal() {
		presence = types.PresenceUnavailable
	}
	return cli.SendPresence(ctx, presence)
}

// Remove logs an account out of WhatsApp and forgets it. An agent
// account's key is deleted; the agent itself stays in WhatsApp until its
// owner removes it there.
func (g *Gateway) Remove(ctx context.Context, accountID string) error {
	if acct, err := g.store.Account(ctx, accountID); err == nil && acct.AgentAPI() {
		g.stopAgent(accountID)
		if g.keys != nil {
			g.keys.PutSecret(ctx, acct.UserID, acct.KeySecret(), "")
		}
		return g.store.DeleteAccount(ctx, accountID)
	}
	g.mu.Lock()
	a := g.accounts[accountID]
	delete(g.accounts, accountID)
	g.mu.Unlock()
	if a != nil {
		if a.client.IsLoggedIn() {
			if err := a.client.Logout(ctx); err != nil {
				g.log.Warn("logout", "account", accountID, "err", err)
			}
		}
		a.client.Disconnect()
		if a.client.Store.ID != nil {
			g.container.DeleteDevice(ctx, a.client.Store)
		}
	}
	return g.store.DeleteAccount(ctx, accountID)
}

func (g *Gateway) handleEvent(a *account, evt any) {
	ctx := g.ctx
	switch e := evt.(type) {
	case *events.Message:
		msg, ok := g.convert(ctx, a, e)
		if !ok {
			return
		}
		raw, err := encodeEvent(e)
		if err == nil {
			fresh, err := g.store.Receive(ctx, a.id, msg.ID, raw)
			if err == nil && !fresh {
				return // WhatsApp delivered it again
			}
		}
		g.dispatch(a, msg)
	case *events.Connected:
		g.store.SetAccountStatus(ctx, a.id, hstore.AccountConnected, a.client.Store.PushName)
		g.ApplyKind(ctx, a.id)
		g.log.Info("whatsapp connected", "account", a.id)
		a.replayed.Do(func() { go g.replay(a) })
	case *events.PushNameSetting:
		g.store.SetAccountStatus(ctx, a.id, hstore.AccountConnected, a.client.Store.PushName)
		g.ApplyKind(ctx, a.id)
	case *events.Disconnected:
		g.store.SetAccountStatus(ctx, a.id, hstore.AccountDisconnected, "")
	case *events.LoggedOut:
		g.log.Warn("whatsapp logged out (device removed on the phone?)", "account", a.id, "reason", e.Reason)
		g.store.SetAccountStatus(ctx, a.id, hstore.AccountLoggedOut, "")
		g.mu.Lock()
		delete(g.accounts, a.id)
		g.mu.Unlock()
	case *events.StreamReplaced:
		g.log.Error("whatsapp session opened elsewhere; is another hermitator running with this database?", "account", a.id)
	case *events.TemporaryBan:
		g.log.Error("whatsapp temporary ban", "account", a.id, "detail", e.String())
	}
}

// dispatch queues a message for the handler.
func (g *Gateway) dispatch(a *account, msg im.Message) { g.queueFor(a.id, a.queue, msg) }

func (g *Gateway) queueFor(accountID string, queue chan im.Message, msg im.Message) {
	select {
	case queue <- msg:
	default:
		// Still written down: the next start hands it over.
		g.log.Warn("message queue full; leaving a message for later", "account", accountID)
	}
}

// replay hands over again the messages no turn took before hermitator
// last stopped, however old they are by now: a message is never dropped
// for being late, only labelled with its age when the agent reads it.
func (g *Gateway) replay(a *account) {
	pending, err := g.store.PendingInbound(g.ctx, a.id)
	if err != nil {
		g.log.Warn("pending messages", "account", a.id, "err", err)
		return
	}
	for _, in := range pending {
		if e, err := decodeEvent(in.Raw); err == nil {
			if msg, ok := g.convert(g.ctx, a, e); ok {
				g.log.Info("handing over a message from before the restart", "account", a.id, "message", in.MessageID)
				g.dispatch(a, msg)
				continue
			}
		}
		g.store.InboundDone(g.ctx, a.id, in.MessageID)
	}
	g.store.PruneInbound(g.ctx, time.Now().Add(-inboundKeep))
}

// storedEvent is how a message is written down: its envelope as JSON, and
// its content as the protobuf WhatsApp sent.
type storedEvent struct {
	Info    types.MessageInfo `json:"info"`
	Message []byte            `json:"message"`
	IsEdit  bool              `json:"is_edit,omitempty"`
}

func encodeEvent(e *events.Message) ([]byte, error) {
	m, err := proto.Marshal(e.Message)
	if err != nil {
		return nil, err
	}
	return json.Marshal(storedEvent{Info: e.Info, Message: m, IsEdit: e.IsEdit})
}

func decodeEvent(raw []byte) (*events.Message, error) {
	var s storedEvent
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	var m waE2E.Message
	if err := proto.Unmarshal(s.Message, &m); err != nil {
		return nil, err
	}
	return &events.Message{Info: s.Info, Message: &m, IsEdit: s.IsEdit}, nil
}

// recent remembers IDs of messages hermitator sent, so their echoes are
// never mistaken for the owner typing.
type recent struct {
	mu   sync.Mutex
	ids  map[string]time.Time
	last time.Time
}

func (r *recent) add(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ids == nil {
		r.ids = map[string]time.Time{}
	}
	now := time.Now()
	r.ids[id] = now
	if now.Sub(r.last) > time.Minute {
		r.last = now
		for k, t := range r.ids {
			if now.Sub(t) > time.Hour {
				delete(r.ids, k)
			}
		}
	}
}

func (r *recent) has(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.ids[id]
	return ok
}

// waLogger adapts slog to whatsmeow's logger.
type waLogger struct{ l *slog.Logger }

func (w waLogger) Warnf(msg string, args ...any)  { w.l.Warn(fmt.Sprintf(msg, args...)) }
func (w waLogger) Errorf(msg string, args ...any) { w.l.Error(fmt.Sprintf(msg, args...)) }
func (w waLogger) Infof(msg string, args ...any)  { w.l.Debug(fmt.Sprintf(msg, args...)) }
func (w waLogger) Debugf(msg string, args ...any) {}
func (w waLogger) Sub(module string) waLog.Logger {
	return waLogger{w.l.With("module", strings.ToLower(module))}
}

// ErrNotPaired is returned for operations on an unknown pairing.
var ErrNotPaired = errors.New("no such pairing in progress")
