// Package waagent is a client for WhatsApp's Agent Platform API
// (https://api.whatsapp.com/agent/v1): the agents a WhatsApp user creates
// under Settings > Agents and connects to a host with an API key.
//
// It is the officially sanctioned way in, unlike the linked-device client
// in internal/gateway, but narrower: an agent can talk only to the account
// that created it, in one direct chat; it cannot edit, react, or send
// polls; and the chat is not end-to-end encrypted.
//
// Messages are fetched by long polling, so the host needs no public
// endpoint. Updates are kept for 30 days and polling does not consume
// them, so a caller that saves the offset only after it has written a
// message down loses nothing across restarts.
package waagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is the API's address.
const DefaultBaseURL = "https://api.whatsapp.com/agent/v1"

// Limits from the developer manual.
const (
	MaxText    = 4096
	MaxCaption = 1024
	// PollTimeout is the longest a poll may be held open, in seconds.
	PollTimeout = 25
	// TypingLasts is how long a typing indicator shows unless refreshed.
	TypingLasts = 25 * time.Second
)

// MaxMedia is the upload limit for each kind of media.
var MaxMedia = map[string]int64{
	"image":    5 << 20,
	"sticker":  500 << 10,
	"video":    16 << 20,
	"audio":    16 << 20,
	"document": 16 << 20,
}

// Client talks to the API for one agent. Its methods are safe for
// concurrent use; it serialises sends and keeps under the rate limits.
type Client struct {
	token   string
	baseURL string
	http    *http.Client

	sendMu sync.Mutex // the API does not order concurrent sends
	limits map[string]*limiter
}

// Option configures a Client.
type Option func(*Client)

// WithBaseURL points the client somewhere else, such as a test server.
func WithBaseURL(u string) Option { return func(c *Client) { c.baseURL = u } }

// WithHTTPClient replaces the HTTP client.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// New returns a client authenticating with an agent's API key.
func New(token string, opts ...Option) *Client {
	c := &Client{
		token:   token,
		baseURL: DefaultBaseURL,
		// A poll is held for up to 25 s; a send's read timeout should be
		// well above the usual time, since a timed-out send leaves it
		// unknown whether the message went.
		http: &http.Client{Timeout: 90 * time.Second},
		limits: map[string]*limiter{
			"messages":     newLimiter(12),
			"statuses":     newLimiter(12),
			"updates":      newLimiter(15),
			"media POST":   newLimiter(12),
			"media GET":    newLimiter(12),
			"media DELETE": newLimiter(12),
		},
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Error is an error response from the API.
type Error struct {
	Status  int    // HTTP status
	Code    int    // error.code
	Message string // error.message; its wording is not guaranteed
	Details string // error.error_data.details
	TraceID string // error.fbtrace_id, for support requests
	// Path is the endpoint that answered, such as "updates".
	Path string
}

func (e *Error) Error() string {
	s := fmt.Sprintf("whatsapp agent api %s: HTTP %d, code %d: %s", e.Path, e.Status, e.Code, e.Message)
	if e.Details != "" {
		s += " (" + e.Details + ")"
	}
	return s
}

// Error codes the manual lists.
const (
	CodeInternal      = 2
	CodeInvalid       = 100 // bad token, unknown media, or a length cap
	CodeNoAuth        = 190
	CodeRateLimited   = 130429
	CodeNotCreator    = 131005
	CodeMalformed     = 131009
	CodeNotAccepted   = 131016
	CodeMediaRejected = 131053
	CodeReplaced      = 1752041
)

// TokenRejected reports whether err means the API key is missing or no
// longer valid: it was regenerated, the agent was removed, or WhatsApp was
// reinstalled. Only a poll tells this apart from other code-100 errors,
// because a poll has no fields that could be over a length cap and no
// media id that could be unknown.
func TokenRejected(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Code == CodeNoAuth || (e.Path == "updates" && e.Status == http.StatusBadRequest && e.Code == CodeInvalid)
}

// Retryable reports whether a request that failed with err was certainly
// not carried out and may be sent again after backing off.
func Retryable(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Status == http.StatusTooManyRequests || (e.Status == http.StatusServiceUnavailable && e.Code == CodeNotAccepted) ||
		e.Status == http.StatusConflict
}

// Unknown reports whether a send that failed with err may nonetheless
// have been delivered: a server error, a reset connection or a timeout.
// Sending it again risks the message arriving twice.
func Unknown(err error) bool {
	if err == nil {
		return false
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Status >= 500 && !(e.Status == http.StatusServiceUnavailable && e.Code == CodeNotAccepted)
	}
	return !errors.Is(err, context.Canceled)
}

// Updates is what one poll returned.
type Updates struct {
	// AgentID is the agent's numeric id.
	AgentID  string
	Messages []Message
	Statuses []Status
	// Names are profile names WhatsApp sent with this poll, by user id.
	Names map[string]string
	// Next is the offset for the next poll. On an empty poll it is the
	// offset that was asked for, or -1 if none was.
	Next int64
}

// Message is an incoming message.
type Message struct {
	From      string    `json:"from"` // user:<id>, opaque
	ID        string    `json:"id"`   // wamid
	Timestamp string    `json:"timestamp"`
	Type      string    `json:"type"` // text, image, audio, video, document, sticker, reaction
	Context   *Context  `json:"context,omitempty"`
	Text      *Text     `json:"text,omitempty"`
	Image     *Media    `json:"image,omitempty"`
	Audio     *Media    `json:"audio,omitempty"`
	Video     *Media    `json:"video,omitempty"`
	Document  *Media    `json:"document,omitempty"`
	Sticker   *Media    `json:"sticker,omitempty"`
	Reaction  *Reaction `json:"reaction,omitempty"`
}

// Time is when the message was sent.
func (m *Message) Time() time.Time {
	sec, err := strconv.ParseInt(m.Timestamp, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}

// Attachment returns the message's media and its kind, if it has any.
func (m *Message) Attachment() (*Media, string) {
	switch {
	case m.Image != nil:
		return m.Image, "image"
	case m.Audio != nil:
		return m.Audio, "audio"
	case m.Video != nil:
		return m.Video, "video"
	case m.Document != nil:
		return m.Document, "document"
	case m.Sticker != nil:
		return m.Sticker, "sticker"
	}
	return nil, ""
}

// Context says which earlier message this one quotes.
type Context struct {
	ID   string `json:"id"`
	From string `json:"from"` // user:<id>, or agent:<id> when the agent wrote it
}

// Text is a text message's content.
type Text struct {
	Body string `json:"body"`
}

// Media is an attachment of an incoming message.
type Media struct {
	ID       string `json:"id"`
	MIME     string `json:"mime_type"`
	SHA256   string `json:"sha256"` // Base64
	Caption  string `json:"caption,omitempty"`
	FileName string `json:"filename,omitempty"`
	Voice    bool   `json:"voice,omitempty"`
}

// Reaction is an emoji on an earlier message; an empty one was taken back.
type Reaction struct {
	MessageID string `json:"message_id"`
	Emoji     string `json:"emoji"`
}

// Status is a delivery or read receipt for a message the agent sent.
type Status struct {
	ID          string `json:"id"`
	Status      string `json:"status"` // delivered or read
	RecipientID string `json:"recipient_id"`
	Timestamp   string `json:"timestamp"`
}

// Poll waits up to timeout seconds for updates at or after offset; a
// negative offset starts from the head, skipping everything already
// stored. Only one poll per agent may run at a time.
func (c *Client) Poll(ctx context.Context, offset int64, timeout int) (*Updates, error) {
	q := url.Values{"limit": {"100"}, "timeout": {strconv.Itoa(min(max(timeout, 0), PollTimeout))}}
	if offset >= 0 {
		q.Set("offset", strconv.FormatInt(offset, 10))
	}
	var body struct {
		Entry []struct {
			ID      string `json:"id"`
			Changes []struct {
				Value struct {
					Contacts []struct {
						WaID    string `json:"wa_id"`
						Profile *struct {
							Name string `json:"name"`
						} `json:"profile"`
					} `json:"contacts"`
					Messages []Message `json:"messages"`
					Statuses []Status  `json:"statuses"`
				} `json:"value"`
			} `json:"changes"`
		} `json:"entry"`
		NextOffset *int64 `json:"next_offset"`
	}
	status, err := c.do(ctx, "updates", http.MethodGet, "/updates?"+q.Encode(), nil, "", &body)
	if err != nil {
		return nil, err
	}
	u := &Updates{Next: offset, Names: map[string]string{}}
	if offset < 0 {
		u.Next = -1
	}
	if status == http.StatusNoContent {
		return u, nil
	}
	if body.NextOffset == nil {
		return nil, &Error{Path: "updates", Status: status, Message: "response has no next_offset"}
	}
	u.Next = *body.NextOffset
	for _, e := range body.Entry {
		u.AgentID = e.ID
		for _, ch := range e.Changes {
			u.Messages = append(u.Messages, ch.Value.Messages...)
			u.Statuses = append(u.Statuses, ch.Value.Statuses...)
			for _, ct := range ch.Value.Contacts {
				if ct.Profile != nil && ct.Profile.Name != "" {
					u.Names[ct.WaID] = ct.Profile.Name
				}
			}
		}
	}
	return u, nil
}

// Outgoing is a message to send. Exactly one of Text and MediaID is set.
type Outgoing struct {
	To string // user:<id>, as it arrived
	// QuoteID, when set, is the wamid of a message in the chat to quote.
	QuoteID string
	Text    string
	// PreviewURL asks for a preview of the first link in Text.
	PreviewURL bool
	// Kind is image, audio, video, document or sticker, for media.
	Kind     string
	MediaID  string
	Caption  string
	FileName string
}

// Send sends a message and returns its wamid. On failure, Retryable and
// Unknown say whether it is safe to send again.
func (c *Client) Send(ctx context.Context, m Outgoing) (string, error) {
	req := map[string]any{"messaging_product": "whatsapp", "to": m.To}
	if m.QuoteID != "" {
		req["context"] = map[string]string{"message_id": m.QuoteID}
	}
	switch {
	case m.MediaID != "":
		obj := map[string]any{"id": m.MediaID}
		if m.Caption != "" {
			obj["caption"] = m.Caption
		}
		if m.FileName != "" && m.Kind == "document" {
			obj["filename"] = m.FileName
		}
		req["type"], req[m.Kind] = m.Kind, obj
	default:
		text := map[string]any{"body": m.Text}
		if m.PreviewURL {
			text["preview_url"] = true
		}
		req["type"], req["text"] = "text", text
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	var resp struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if _, err := c.do(ctx, "messages", http.MethodPost, "/messages", bytes.NewReader(payload), "application/json", &resp); err != nil {
		return "", err
	}
	if len(resp.Messages) == 0 {
		return "", nil
	}
	return resp.Messages[0].ID, nil
}

// MarkRead marks an incoming message as read and, with typing, shows a
// typing indicator for up to TypingLasts or until the next reply.
func (c *Client) MarkRead(ctx context.Context, messageID string, typing bool) error {
	req := map[string]any{"messaging_product": "whatsapp", "status": "read", "message_id": messageID}
	if typing {
		req["typing_indicator"] = map[string]string{"type": "text"}
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = c.do(ctx, "statuses", http.MethodPost, "/statuses", bytes.NewReader(payload), "application/json", nil)
	return err
}

// Upload stores a file for an outgoing message and returns its media id.
func (c *Client) Upload(ctx context.Context, data []byte, mimeType, fileName string) (string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	w.WriteField("messaging_product", "whatsapp")
	w.WriteField("type", mimeType)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, fileName))
	h.Set("Content-Type", mimeType)
	part, err := w.CreatePart(h)
	if err != nil {
		return "", err
	}
	part.Write(data)
	if err := w.Close(); err != nil {
		return "", err
	}
	var resp struct {
		ID string `json:"id"`
	}
	if _, err := c.do(ctx, "media POST", http.MethodPost, "/media", &buf, w.FormDataContentType(), &resp); err != nil {
		return "", err
	}
	return resp.ID, nil
}

// MediaInfo describes a stored media object.
type MediaInfo struct {
	URL      string `json:"url"`
	MIME     string `json:"mime_type"`
	SHA256   string `json:"sha256"` // hex
	FileSize int64  `json:"file_size"`
	ID       string `json:"id"`
}

// Media returns a media object's metadata.
func (c *Client) Media(ctx context.Context, id string) (*MediaInfo, error) {
	var info MediaInfo
	if _, err := c.do(ctx, "media GET", http.MethodGet, "/media/"+url.PathEscape(id), nil, "", &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// Download fetches a media object's bytes, refusing more than limit, and
// checks them against the digest the API reported.
func (c *Client) Download(ctx context.Context, id string, limit int64) ([]byte, error) {
	info, err := c.Media(ctx, id)
	if err != nil {
		return nil, err
	}
	if info.FileSize > limit {
		return nil, fmt.Errorf("it is %d MB; hermitator fetches at most %d MB", info.FileSize>>20, limit>>20)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, info.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeError("media download", resp)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("it is over %d MB; hermitator fetches at most that", limit>>20)
	}
	if info.SHA256 != "" {
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != info.SHA256 {
			return nil, errors.New("downloaded media does not match its digest")
		}
	}
	return data, nil
}

// DeleteMedia deletes a media object.
func (c *Client) DeleteMedia(ctx context.Context, id string) error {
	_, err := c.do(ctx, "media DELETE", http.MethodDelete, "/media/"+url.PathEscape(id), nil, "", nil)
	return err
}

// SHA256Base64 converts an incoming payload's Base64 digest to the hex
// form MediaInfo uses.
func SHA256Base64(b64 string) string {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return ""
	}
	return hex.EncodeToString(raw)
}

// do sends a request after waiting for room under its rate limit, and
// decodes a JSON answer into out. It returns the HTTP status.
func (c *Client) do(ctx context.Context, limit, method, path string, body io.Reader, contentType string, out any) (int, error) {
	if l := c.limits[limit]; l != nil {
		if err := l.wait(ctx); err != nil {
			return 0, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	name, _, _ := strings.Cut(limit, " ")
	switch {
	case resp.StatusCode == http.StatusNoContent:
		return resp.StatusCode, nil
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return resp.StatusCode, decodeError(name, resp)
	case out == nil:
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out); err != nil {
		return resp.StatusCode, fmt.Errorf("whatsapp agent api %s: %w", name, err)
	}
	return resp.StatusCode, nil
}

func decodeError(path string, resp *http.Response) error {
	var body struct {
		Error struct {
			Message   string `json:"message"`
			Code      int    `json:"code"`
			ErrorData struct {
				Details string `json:"details"`
			} `json:"error_data"`
			TraceID string `json:"fbtrace_id"`
		} `json:"error"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	e := &Error{Path: path, Status: resp.StatusCode}
	if json.Unmarshal(raw, &body) == nil {
		e.Code, e.Message, e.Details, e.TraceID = body.Error.Code, body.Error.Message, body.Error.ErrorData.Details, body.Error.TraceID
	}
	if e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}
	return e
}

// limiter allows n requests in any rolling minute, matching the API's own
// per-agent counters, so a busy agent waits instead of getting 429s.
type limiter struct {
	mu    sync.Mutex
	n     int
	times []time.Time
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

func newLimiter(n int) *limiter {
	return &limiter{n: n, now: time.Now, sleep: sleepCtx}
}

func (l *limiter) wait(ctx context.Context) error {
	for {
		l.mu.Lock()
		now := l.now()
		for len(l.times) > 0 && now.Sub(l.times[0]) >= time.Minute {
			l.times = l.times[1:]
		}
		if len(l.times) < l.n {
			l.times = append(l.times, now)
			l.mu.Unlock()
			return nil
		}
		d := time.Minute - now.Sub(l.times[0])
		l.mu.Unlock()
		if err := l.sleep(ctx, d); err != nil {
			return err
		}
	}
}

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
