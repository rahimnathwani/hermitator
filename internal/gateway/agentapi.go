package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rahimnathwani/hermitator/internal/im"
	hstore "github.com/rahimnathwani/hermitator/internal/store"
	"github.com/rahimnathwani/hermitator/internal/waagent"
)

// Keys stores the API keys of agent accounts, encrypted (the vault).
type Keys interface {
	Secret(ctx context.Context, userID, name string) string
	PutSecret(ctx context.Context, userID, name, value string) error
}

// SetKeys sets where agent accounts' API keys are kept. Without it, agent
// accounts are not started.
func (g *Gateway) SetKeys(k Keys) { g.keys = k }

// SetAgentAPI points agent accounts at another API address, for tests.
func (g *Gateway) SetAgentAPI(baseURL string) { g.agentBase = baseURL }

// setupGrace is how long before an agent was connected its messages are
// still answered: what the owner typed while setting it up. Anything
// older in the API's 30-day buffer was never meant for hermitator, and
// an agent connected again with a new key would otherwise answer its
// whole history.
const setupGrace = 10 * time.Minute

// typingEvery is how often the typing indicator is renewed. It lasts 25 s,
// and read receipts and typing share 12 requests a minute.
const typingEvery = 20 * time.Second

// agentAccount is an agent connected through the Agent Platform API.
type agentAccount struct {
	id     string
	userID string
	client *waagent.Client
	queue  chan im.Message
	cancel context.CancelFunc
	done   chan struct{}
	since  time.Time
	online atomic.Bool

	mu sync.Mutex
	// lastIn is the newest message from each chat: a typing indicator
	// has to name one.
	lastIn  map[string]string
	typedAt map[string]time.Time
	names   map[string]string
	// texts remembers recent messages, since a quote arrives as an id.
	texts recentTexts
	// poll is the chat's open poll: the agent's last message, asking for
	// a numbered answer.
	poll map[string]*textPoll
}

type textPoll struct {
	question string
	options  []string
}

func (g *Gateway) agent(accountID string) *agentAccount {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.agents[accountID]
}

func (g *Gateway) newAgentClient(token string) *waagent.Client {
	var opts []waagent.Option
	if g.agentBase != "" {
		opts = append(opts, waagent.WithBaseURL(g.agentBase))
	}
	return waagent.New(token, opts...)
}

// ConnectAgent connects an agent the user created in WhatsApp, after
// checking its API key works, and makes agentID the hermitator agent that
// answers it.
func (g *Gateway) ConnectAgent(ctx context.Context, userID, token, name, agentID string) (*hstore.Account, error) {
	if g.keys == nil {
		return nil, errors.New("agent accounts are not available")
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("paste the agent's API key")
	}
	if dup, err := g.keyInUse(ctx, userID, token, ""); err != nil {
		return nil, err
	} else if dup != nil {
		return nil, fmt.Errorf("that key is already connected as %q", dup.PushName)
	}
	if err := g.checkKey(ctx, token); err != nil {
		return nil, err
	}
	if strings.TrimSpace(name) == "" {
		name = "WhatsApp agent"
	}
	acct := &hstore.Account{UserID: userID, PushName: strings.TrimSpace(name), Status: hstore.AccountConnected,
		FallbackAgentID: agentID, Kind: hstore.KindAgent, Transport: hstore.TransportAgentAPI}
	if err := g.store.CreateAccount(ctx, acct); err != nil {
		return nil, err
	}
	if err := g.keys.PutSecret(ctx, userID, acct.KeySecret(), token); err != nil {
		g.store.DeleteAccount(ctx, acct.ID)
		return nil, err
	}
	g.startAgent(acct, token)
	return acct, nil
}

// ReplaceAgentKey gives an agent account a new API key, after the old one
// was regenerated in WhatsApp. The agent is the same, so polling carries
// on where it was.
func (g *Gateway) ReplaceAgentKey(ctx context.Context, accountID, token string) error {
	acct, err := g.store.Account(ctx, accountID)
	if err != nil {
		return err
	}
	if !acct.AgentAPI() || g.keys == nil {
		return errors.New("this account has no API key")
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return errors.New("paste the agent's API key")
	}
	if dup, err := g.keyInUse(ctx, acct.UserID, token, acct.ID); err != nil {
		return err
	} else if dup != nil {
		return fmt.Errorf("that key is already connected as %q", dup.PushName)
	}
	if err := g.checkKey(ctx, token); err != nil {
		return err
	}
	g.stopAgent(accountID)
	if err := g.keys.PutSecret(ctx, acct.UserID, acct.KeySecret(), token); err != nil {
		return err
	}
	g.store.SetAccountStatus(ctx, acct.ID, hstore.AccountConnected, "")
	acct, err = g.store.Account(ctx, accountID)
	if err != nil {
		return err
	}
	g.startAgent(acct, token)
	return nil
}

// checkKey asks the API whether a key works. A poll without an offset and
// with no wait answers at once, and starts nothing.
func (g *Gateway) checkKey(ctx context.Context, token string) error {
	_, err := g.newAgentClient(token).Poll(ctx, -1, 0)
	switch {
	case err == nil:
		return nil
	case waagent.TokenRejected(err):
		return errors.New("WhatsApp did not accept that key; copy it again from the agent's chat info, or generate a new one")
	}
	return fmt.Errorf("could not reach WhatsApp: %w", err)
}

// keyInUse returns the user's other agent account with this key: two
// pollers on one agent would keep replacing each other's polls.
func (g *Gateway) keyInUse(ctx context.Context, userID, token, except string) (*hstore.Account, error) {
	accts, err := g.store.Accounts(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, a := range accts {
		if a.AgentAPI() && a.ID != except && g.keys.Secret(ctx, userID, a.KeySecret()) == token {
			return a, nil
		}
	}
	return nil, nil
}

// startAgent starts polling for an agent account.
func (g *Gateway) startAgent(acct *hstore.Account, token string) {
	ctx, cancel := context.WithCancel(g.ctx)
	a := &agentAccount{
		id: acct.ID, userID: acct.UserID, client: g.newAgentClient(token),
		queue: make(chan im.Message, 256), cancel: cancel, done: make(chan struct{}),
		since:  acct.CreatedAt.Add(-setupGrace),
		lastIn: map[string]string{}, typedAt: map[string]time.Time{}, names: map[string]string{},
		poll: map[string]*textPoll{},
	}
	g.mu.Lock()
	g.agents[acct.ID] = a
	g.mu.Unlock()
	go g.runQueue(ctx, acct.ID, a.queue)
	go func() {
		defer close(a.done)
		g.replayAgent(ctx, a)
		g.pollAgent(ctx, a, acct.AgentOffset)
	}()
}

// stopAgent stops polling for an agent account and waits for it.
func (g *Gateway) stopAgent(accountID string) {
	g.mu.Lock()
	a := g.agents[accountID]
	delete(g.agents, accountID)
	g.mu.Unlock()
	if a != nil {
		a.cancel()
		<-a.done
	}
}

// pollAgent long-polls the API until ctx ends or the key stops working.
// Each message is written down (store.Receive) before the offset moves
// past it, so a restart in between hands it over again instead of losing
// it; the API keeps updates for 30 days, so the offset can lag safely.
func (g *Gateway) pollAgent(ctx context.Context, a *agentAccount, offset int64) {
	first := offset < 0
	if first {
		offset = 0 // the whole buffer, filtered by a.since below
	}
	// The first poll answers at once, so the panel shows the account as
	// connected without waiting out a quiet long poll.
	backoff, failures, wait := time.Second, 0, 0
	for ctx.Err() == nil {
		u, err := a.client.Poll(ctx, offset, wait)
		wait = waagent.PollTimeout
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if waagent.TokenRejected(err) {
				g.log.Warn("whatsapp agent key rejected; it was regenerated, the agent removed, or whatsapp reinstalled", "account", a.id)
				a.online.Store(false)
				g.store.SetAccountStatus(g.ctx, a.id, hstore.AccountLoggedOut, "")
				return
			}
			failures++
			if failures == 3 {
				a.online.Store(false)
				g.store.SetAccountStatus(g.ctx, a.id, hstore.AccountDisconnected, "")
			}
			if failures <= 3 || failures%20 == 0 {
				g.log.Warn("poll whatsapp agent", "account", a.id, "failures", failures, "err", err)
			}
			if sleepCtx(ctx, backoff) != nil {
				return
			}
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff, failures = time.Second, 0
		if !a.online.Swap(true) {
			g.store.SetAccountStatus(g.ctx, a.id, hstore.AccountConnected, "")
			g.log.Info("whatsapp agent connected", "account", a.id)
		}
		a.mu.Lock()
		for id, name := range u.Names {
			a.names[id] = name
		}
		a.mu.Unlock()
		for _, m := range u.Messages {
			if first && m.Time().Before(a.since) {
				continue
			}
			g.receiveAgent(ctx, a, m)
		}
		if u.Next != offset && u.Next >= 0 {
			offset = u.Next
			first = false
			if err := g.store.SetAgentOffset(g.ctx, a.id, offset); err != nil {
				g.log.Error("save whatsapp agent offset", "account", a.id, "err", err)
			}
		}
	}
}

func (g *Gateway) receiveAgent(ctx context.Context, a *agentAccount, m waagent.Message) {
	raw, err := json.Marshal(m)
	if err != nil {
		return
	}
	fresh, err := g.store.Receive(ctx, a.id, m.ID, raw)
	if err != nil {
		g.log.Error("record whatsapp agent message", "account", a.id, "err", err)
		return // not past the offset in the store either: polled again
	}
	if !fresh {
		return
	}
	msg, ok := g.convertAgent(a, m)
	if !ok {
		g.store.InboundDone(ctx, a.id, m.ID)
		return
	}
	g.queueFor(a.id, a.queue, msg)
}

// replayAgent hands over messages written down but not answered before
// hermitator last stopped.
func (g *Gateway) replayAgent(ctx context.Context, a *agentAccount) {
	pending, err := g.store.PendingInbound(ctx, a.id)
	if err != nil {
		return
	}
	for _, in := range pending {
		var m waagent.Message
		if json.Unmarshal(in.Raw, &m) == nil {
			if msg, ok := g.convertAgent(a, m); ok {
				g.log.Info("handing over a message from before the restart", "account", a.id, "message", in.MessageID)
				g.queueFor(a.id, a.queue, msg)
				continue
			}
		}
		g.store.InboundDone(ctx, a.id, in.MessageID)
	}
}

var bareNumber = regexp.MustCompile(`^\s*(\d{1,2})\s*\.?\s*$`)

// convertAgent turns an API message into an im.Message. Everything comes
// from the agent's creator, in its one direct chat.
func (g *Gateway) convertAgent(a *agentAccount, m waagent.Message) (im.Message, bool) {
	a.mu.Lock()
	name := a.names[m.From]
	a.mu.Unlock()
	msg := im.Message{
		AccountID: a.id, Chat: m.From, ChatName: name, Sender: m.From, SenderName: name,
		ID: m.ID, Time: m.Time(),
	}
	switch m.Type {
	case "text":
		if m.Text == nil {
			return im.Message{}, false
		}
		msg.Text = m.Text.Body
	case "reaction":
		if m.Reaction == nil || m.Reaction.MessageID == "" {
			return im.Message{}, false
		}
		msg.Reaction, msg.ReactsTo = m.Reaction.Emoji, m.Reaction.MessageID
		return msg, true
	case "image", "audio", "video", "document":
		md, kind := m.Attachment()
		if md == nil {
			return im.Message{}, false
		}
		id, cli := md.ID, a.client
		msg.Text = md.Caption
		msg.Media = &im.Media{Kind: kind, MIME: md.MIME, FileName: md.FileName, Voice: md.Voice,
			Fetch: func(ctx context.Context) ([]byte, error) { return cli.Download(ctx, id, maxDownload) }}
	default:
		return im.Message{}, false // stickers, as on linked numbers
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if m.Context != nil && m.Context.ID != "" {
		msg.QuotedID = m.Context.ID
		msg.Mentioned = strings.HasPrefix(m.Context.From, "agent:")
		if quoted := a.texts.get(m.Context.ID); quoted != "" {
			msg.QuotedText, msg.Text = quoted, im.QuoteText(quoted, msg.Text)
		}
	}
	if p := a.poll[m.From]; p != nil && msg.Media == nil && msg.QuotedID == "" {
		if text, ok := p.answer(msg.Text); ok {
			msg.Text, msg.Mentioned = text, true
			delete(a.poll, m.From)
		}
	}
	a.lastIn[m.From] = m.ID
	a.texts.add(m.ID, msg.Text)
	return msg, true
}

// answer reads a reply to a numbered poll: its number, or an option
// typed out.
func (p *textPoll) answer(text string) (string, bool) {
	chosen := ""
	if sm := bareNumber.FindStringSubmatch(text); sm != nil {
		if n, _ := strconv.Atoi(sm[1]); n >= 1 && n <= len(p.options) {
			chosen = p.options[n-1]
		}
	}
	for _, o := range p.options {
		if strings.EqualFold(strings.TrimSpace(text), o) {
			chosen = o
		}
	}
	if chosen == "" {
		return "", false
	}
	return fmt.Sprintf("[Answer to your poll %q: %s]", p.question, chosen), true
}

// sendText sends text, in pieces if it is over the API's limit, and
// returns the last piece's id.
func (g *Gateway) agentSendText(ctx context.Context, a *agentAccount, chat, text, quoteID string) (string, error) {
	var last string
	for i, piece := range splitText(text, waagent.MaxText) {
		out := waagent.Outgoing{To: chat, Text: piece}
		if i == 0 {
			out.QuoteID = quoteID
		}
		id, err := sendRetrying(ctx, a.client, out)
		if err != nil {
			return last, err
		}
		last = id
		a.mu.Lock()
		a.texts.add(id, piece)
		delete(a.poll, chat)
		a.mu.Unlock()
	}
	return last, nil
}

// sendRetrying sends, and sends again only when the API said the message
// certainly did not go: a send whose fate is unknown is not repeated, so
// nothing arrives twice.
func sendRetrying(ctx context.Context, c *waagent.Client, out waagent.Outgoing) (string, error) {
	backoff := 2 * time.Second
	for attempt := 1; ; attempt++ {
		id, err := c.Send(ctx, out)
		if err == nil || !waagent.Retryable(err) || attempt == 4 {
			return id, err
		}
		if sleepCtx(ctx, backoff) != nil {
			return "", ctx.Err()
		}
		backoff *= 2
	}
}

func (g *Gateway) agentSendPoll(ctx context.Context, a *agentAccount, chat, question string, options []string) error {
	var b strings.Builder
	b.WriteString("📊 *" + question + "*\n")
	for i, o := range options {
		fmt.Fprintf(&b, "\n%d. %s", i+1, o)
	}
	b.WriteString("\n\nReply with a number.")
	if _, err := g.agentSendText(ctx, a, chat, b.String(), ""); err != nil {
		return err
	}
	a.mu.Lock()
	a.poll[chat] = &textPoll{question: question, options: options}
	a.mu.Unlock()
	return nil
}

func (g *Gateway) agentTyping(ctx context.Context, a *agentAccount, chat string, typing bool) error {
	if !typing {
		return nil // the indicator cannot be withdrawn; it ends with the reply
	}
	a.mu.Lock()
	last := a.lastIn[chat]
	due := time.Since(a.typedAt[chat]) >= typingEvery
	if last != "" && due {
		a.typedAt[chat] = time.Now()
	}
	a.mu.Unlock()
	if last == "" || !due {
		return nil
	}
	return a.client.MarkRead(ctx, last, true)
}

// agentMediaKind is how a file goes out through the API, within its
// accepted types and sizes; anything else goes as a document.
func agentMediaKind(mimeBase string, size int) string {
	kind := "document"
	switch mimeBase {
	case "image/jpeg", "image/png":
		kind = "image"
	case "video/mp4", "video/3gpp":
		kind = "video"
	case "audio/aac", "audio/mp4", "audio/mpeg", "audio/amr", "audio/ogg", "audio/opus":
		kind = "audio"
	}
	if int64(size) > waagent.MaxMedia[kind] {
		return "document"
	}
	return kind
}

// agentDocumentTypes are the document MIME types the API accepts; other
// files go as application/octet-stream.
var agentDocumentTypes = map[string]bool{
	"application/pdf": true, "text/plain": true, "application/msword": true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": true,
	"application/vnd.ms-excel": true,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         true,
	"application/vnd.ms-powerpoint":                                             true,
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": true,
}

func (g *Gateway) agentSendFile(ctx context.Context, a *agentAccount, chat, name string, data []byte, caption string) error {
	if int64(len(data)) > waagent.MaxMedia["document"] {
		return fmt.Errorf("%s is %d MB; WhatsApp agents can send at most %d MB", name, len(data)>>20, waagent.MaxMedia["document"]>>20)
	}
	mimeType := mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	base, _, _ := strings.Cut(mimeType, ";")
	kind := agentMediaKind(base, len(data))
	if kind == "document" && !agentDocumentTypes[base] {
		base = "application/octet-stream"
	}
	id, err := a.client.Upload(ctx, data, base, name)
	if err != nil {
		return err
	}
	out := waagent.Outgoing{To: chat, Kind: kind, MediaID: id, FileName: name}
	var rest string
	if kind != "audio" {
		out.Caption, rest = splitCaption(caption)
	} else {
		rest = caption
	}
	if _, err := sendRetrying(ctx, a.client, out); err != nil {
		return err
	}
	if strings.TrimSpace(rest) != "" {
		_, err = g.agentSendText(ctx, a, chat, rest, "")
	}
	return err
}

// splitCaption fits a caption to the API's limit; what does not fit
// follows as a message.
func splitCaption(caption string) (string, string) {
	pieces := splitText(caption, waagent.MaxCaption)
	if len(pieces) == 0 {
		return "", ""
	}
	return pieces[0], strings.Join(pieces[1:], "\n")
}

// splitText cuts text into pieces of at most limit characters, at a
// paragraph, line or word break when there is one in the second half.
func splitText(text string, limit int) []string {
	var out []string
	r := []rune(strings.TrimSpace(text))
	for len(r) > limit {
		cut := limit
		for _, sep := range []string{"\n\n", "\n", " "} {
			if i := lastIndex(r[:limit], []rune(sep)); i >= limit/2 {
				cut = i
				break
			}
		}
		out = append(out, strings.TrimSpace(string(r[:cut])))
		r = []rune(strings.TrimSpace(string(r[cut:])))
	}
	if len(r) > 0 {
		out = append(out, string(r))
	}
	return out
}

func lastIndex(r, sep []rune) int {
	for i := len(r) - len(sep); i >= 0; i-- {
		if string(r[i:i+len(sep)]) == string(sep) {
			return i
		}
	}
	return -1
}

// recentTexts remembers the text of the last few hundred messages.
type recentTexts struct {
	order []string
	text  map[string]string
}

func (r *recentTexts) add(id, text string) {
	if id == "" || text == "" {
		return
	}
	if r.text == nil {
		r.text = map[string]string{}
	}
	if _, ok := r.text[id]; !ok {
		r.order = append(r.order, id)
	}
	r.text[id] = text
	for len(r.order) > 500 {
		delete(r.text, r.order[0])
		r.order = r.order[1:]
	}
}

func (r *recentTexts) get(id string) string { return r.text[id] }

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
