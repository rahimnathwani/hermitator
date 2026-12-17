// Package waagenttest is an in-memory WhatsApp Agent Platform API for
// tests, following the developer manual's rules: one buffered sequence of
// updates per agent, 204 on an empty poll, 409 when a newer poll replaces
// one, and an agent that may message only its creator.
package waagenttest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rahimnathwani/hermitator/internal/waagent"
)

// Creator is the user id of the account that created the fake's agent.
const Creator = "user:50972923564215"

// AgentID is the fake agent's numeric id.
const AgentID = "123456789"

// Server is a fake API for one agent.
type Server struct {
	*httptest.Server

	mu      sync.Mutex
	token   string
	updates []json.RawMessage // index is the offset
	kinds   []string          // "message" or "status", parallel to updates
	polls   int               // generation of the newest poll
	wake    chan struct{}
	media   map[string]storedMedia
	nextID  int
	sent    []Sent
	reads   []Read
	// Fail, when set, answers a request instead of the fake.
	Fail func(w http.ResponseWriter, r *http.Request) bool
}

// Sent is a message the agent sent.
type Sent struct {
	ID      string
	To      string
	Type    string
	Text    string
	QuoteID string
	MediaID string
	Caption string
	Name    string
}

// Read is a call to POST /statuses.
type Read struct {
	MessageID string
	Typing    bool
}

type storedMedia struct {
	data []byte
	mime string
	name string
}

// New starts a fake agent accepting token.
func New(token string) *Server {
	s := &Server{token: token, wake: make(chan struct{}), media: map[string]storedMedia{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /agent/v1/updates", s.poll)
	mux.HandleFunc("POST /agent/v1/messages", s.send)
	mux.HandleFunc("POST /agent/v1/statuses", s.status)
	mux.HandleFunc("POST /agent/v1/media", s.upload)
	mux.HandleFunc("GET /agent/v1/media/{id}", s.mediaInfo)
	mux.HandleFunc("GET /agent/v1/media/{id}/content", s.content)
	mux.HandleFunc("DELETE /agent/v1/media/{id}", s.deleteMedia)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Fail != nil && s.Fail(w, r) {
			return
		}
		auth := r.Header.Get("Authorization")
		token, ok := strings.CutPrefix(auth, "Bearer ")
		switch {
		case !ok || token == "":
			writeError(w, http.StatusUnauthorized, waagent.CodeNoAuth, "(#190) Missing or malformed Authorization header", "")
			return
		case token != s.Token():
			writeError(w, http.StatusBadRequest, waagent.CodeInvalid, "(#100) Invalid token", "")
			return
		}
		mux.ServeHTTP(w, r)
	}))
	return s
}

// BaseURL is where to point a client.
func (s *Server) BaseURL() string { return s.URL + "/agent/v1" }

// Token is the key the fake accepts.
func (s *Server) Token() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

// Rotate replaces the key, as regenerating it in WhatsApp does. A poll
// held open with the old key ends with the error a new one would get.
func (s *Server) Rotate(token string) {
	s.mu.Lock()
	s.token = token
	close(s.wake)
	s.wake = make(chan struct{})
	s.mu.Unlock()
}

// Deliver adds an incoming message from the creator and returns its
// wamid. The message's From, ID and Timestamp are filled in when empty.
func (s *Server) Deliver(m waagent.Message) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.From == "" {
		m.From = Creator
	}
	if m.ID == "" {
		s.nextID++
		m.ID = fmt.Sprintf("wamid.IN%d", s.nextID)
	}
	if m.Timestamp == "" {
		m.Timestamp = strconv.FormatInt(time.Now().Unix(), 10)
	}
	raw, _ := json.Marshal(m)
	s.push(raw, "message")
	return m.ID
}

// DeliverText adds an incoming text message.
func (s *Server) DeliverText(text string) string {
	return s.Deliver(waagent.Message{Type: "text", Text: &waagent.Text{Body: text}})
}

// AddMedia stores bytes as if the creator had sent them and returns the
// payload object an incoming message carries.
func (s *Server) AddMedia(data []byte, mimeType, name string) *waagent.Media {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.storeMedia(data, mimeType, name)
	sum := sha256.Sum256(data)
	return &waagent.Media{ID: id, MIME: mimeType, SHA256: base64.StdEncoding.EncodeToString(sum[:]), FileName: name}
}

// Sent returns what the agent has sent so far.
func (s *Server) Sent() []Sent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Sent(nil), s.sent...)
}

// Reads returns the read receipts and typing indicators so far.
func (s *Server) Reads() []Read {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Read(nil), s.reads...)
}

// MediaBytes returns an uploaded file and its MIME type.
func (s *Server) MediaBytes(id string) ([]byte, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.media[id]
	return m.data, m.mime
}

func (s *Server) push(raw json.RawMessage, kind string) {
	s.updates = append(s.updates, raw)
	s.kinds = append(s.kinds, kind)
	close(s.wake)
	s.wake = make(chan struct{})
}

func (s *Server) storeMedia(data []byte, mimeType, name string) string {
	s.nextID++
	id := fmt.Sprintf("media-%d", s.nextID)
	s.media[id] = storedMedia{data: data, mime: mimeType, name: name}
	return id
}

func (s *Server) poll(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	num := func(name string, def int) (int, bool) {
		v := q.Get(name)
		if v == "" {
			return def, true
		}
		n, err := strconv.Atoi(v)
		return n, err == nil
	}
	limit, ok1 := num("limit", 50)
	timeout, ok2 := num("timeout", 15)
	s.mu.Lock()
	offset, ok3 := num("offset", len(s.updates))
	s.mu.Unlock()
	if !ok1 || !ok2 || !ok3 {
		writeError(w, http.StatusBadRequest, waagent.CodeMalformed, "(#131009) Malformed query parameters", "")
		return
	}
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 100)
	timeout = min(max(timeout, 0), waagent.PollTimeout)
	offset = max(offset, 0)

	s.mu.Lock()
	s.polls++
	gen := s.polls
	token := s.token
	s.mu.Unlock()
	deadline := time.After(time.Duration(timeout) * time.Second)
	for {
		s.mu.Lock()
		if s.polls != gen {
			s.mu.Unlock()
			writeError(w, http.StatusConflict, waagent.CodeReplaced, "(#1752041) A newer poll replaced this one", "")
			return
		}
		if s.token != token {
			s.mu.Unlock()
			writeError(w, http.StatusBadRequest, waagent.CodeInvalid, "(#100) Invalid token", "")
			return
		}
		if offset < len(s.updates) {
			end := min(offset+limit, len(s.updates))
			var msgs, sts []json.RawMessage
			for i := offset; i < end; i++ {
				if s.kinds[i] == "message" {
					msgs = append(msgs, s.updates[i])
				} else {
					sts = append(sts, s.updates[i])
				}
			}
			s.mu.Unlock()
			writeUpdates(w, msgs, sts, end)
			return
		}
		wake := s.wake
		s.mu.Unlock()
		select {
		case <-wake:
		case <-deadline:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-r.Context().Done():
			return
		case <-time.After(20 * time.Millisecond):
			// Notices a newer poll even when nothing arrives.
		}
	}
}

func writeUpdates(w http.ResponseWriter, msgs, sts []json.RawMessage, next int) {
	if msgs == nil {
		msgs = []json.RawMessage{}
	}
	if sts == nil {
		sts = []json.RawMessage{}
	}
	body := map[string]any{
		"object": "whatsapp_agent_platform",
		"entry": []any{map[string]any{
			"id": AgentID,
			"changes": []any{map[string]any{
				"field": "messages",
				"value": map[string]any{
					"messaging_product": "whatsapp",
					"contacts":          []any{map[string]any{"wa_id": Creator, "profile": map[string]string{"name": "Alex"}}},
					"messages":          msgs,
					"statuses":          sts,
				},
			}},
		}},
		"next_offset": next,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

func (s *Server) send(w http.ResponseWriter, r *http.Request) {
	var req map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, waagent.CodeMalformed, "(#131009) Missing or malformed required fields", err.Error())
		return
	}
	str := func(k string) string {
		var v string
		json.Unmarshal(req[k], &v)
		return v
	}
	to, typ := str("to"), str("type")
	switch {
	case str("messaging_product") != "whatsapp" || typ == "":
		writeError(w, http.StatusBadRequest, waagent.CodeMalformed, "(#131009) Missing or malformed required fields", "")
		return
	case !strings.HasPrefix(to, "user:"):
		writeError(w, http.StatusBadRequest, waagent.CodeMalformed, "(#131009) Missing or malformed required fields",
			`Invalid participant format; expected "<type>:<int id>", where type = agent|user`)
		return
	case to != Creator:
		writeError(w, http.StatusForbidden, waagent.CodeNotCreator, "(#131005) The recipient is not the agent's creator", "")
		return
	case typ == "reaction":
		writeError(w, http.StatusBadRequest, waagent.CodeMalformed, "(#131009) Reactions are receive-only", "")
		return
	}
	sent := Sent{To: to, Type: typ}
	if raw, ok := req["context"]; ok {
		var c struct {
			MessageID string `json:"message_id"`
		}
		json.Unmarshal(raw, &c)
		if c.MessageID == "" {
			writeError(w, http.StatusBadRequest, waagent.CodeMalformed, "(#131009) context.message_id is required", "")
			return
		}
		sent.QuoteID = c.MessageID
	}
	var payload struct {
		Body     string `json:"body"`
		ID       string `json:"id"`
		Caption  string `json:"caption"`
		FileName string `json:"filename"`
	}
	raw, ok := req[typ]
	if !ok {
		writeError(w, http.StatusBadRequest, waagent.CodeMalformed, "(#131009) Missing or malformed required fields", typ+" is required when type="+typ)
		return
	}
	json.Unmarshal(raw, &payload)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch typ {
	case "text":
		if len([]rune(payload.Body)) > waagent.MaxText {
			writeError(w, http.StatusBadRequest, waagent.CodeInvalid, "text.body", "")
			return
		}
		sent.Text = payload.Body
	case "image", "audio", "video", "document", "sticker":
		if _, ok := s.media[payload.ID]; !ok {
			writeError(w, http.StatusBadRequest, waagent.CodeMalformed, "(#131009) Unknown media id", "")
			return
		}
		if len([]rune(payload.Caption)) > waagent.MaxCaption {
			writeError(w, http.StatusBadRequest, waagent.CodeInvalid, typ+".caption", "")
			return
		}
		sent.MediaID, sent.Caption, sent.Name = payload.ID, payload.Caption, payload.FileName
	default:
		writeError(w, http.StatusBadRequest, waagent.CodeMalformed, "(#131009) Missing or malformed required fields", "unknown type")
		return
	}
	s.nextID++
	sent.ID = fmt.Sprintf("wamid.OUT%d", s.nextID)
	s.sent = append(s.sent, sent)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"messaging_product": "whatsapp",
		"contacts":          []any{map[string]string{"input": to, "wa_id": to}},
		"messages":          []any{map[string]string{"id": sent.ID}},
	})
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Product   string `json:"messaging_product"`
		Status    string `json:"status"`
		MessageID string `json:"message_id"`
		Typing    *struct {
			Type string `json:"type"`
		} `json:"typing_indicator"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Product != "whatsapp" || req.Status != "read" || req.MessageID == "" {
		writeError(w, http.StatusBadRequest, waagent.CodeMalformed, "(#131009) Missing or malformed required fields", "")
		return
	}
	if req.Typing != nil && req.Typing.Type != "text" {
		writeError(w, http.StatusBadRequest, waagent.CodeMalformed, "(#131009) typing_indicator.type must be text", "")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	found := false
	for i, raw := range s.updates {
		var m waagent.Message
		if s.kinds[i] == "message" && json.Unmarshal(raw, &m) == nil && m.ID == req.MessageID {
			found = true
		}
	}
	if !found {
		writeError(w, http.StatusBadRequest, waagent.CodeMalformed, "(#131009) Invalid field",
			`Field "message_id" must be a wamid issued by this platform.`)
		return
	}
	s.reads = append(s.reads, Read{MessageID: req.MessageID, Typing: req.Typing != nil})
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"success":true}`))
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeError(w, http.StatusBadRequest, waagent.CodeMalformed, "(#131009) Invalid upload", err.Error())
		return
	}
	f, hdr, err := r.FormFile("file")
	if err != nil || r.FormValue("messaging_product") != "whatsapp" {
		writeError(w, http.StatusBadRequest, waagent.CodeMalformed, "(#131009) Invalid upload", "")
		return
	}
	data, _ := io.ReadAll(f)
	mimeType := r.FormValue("type")
	if mimeType == "" {
		mimeType = hdr.Header.Get("Content-Type")
	}
	if mimeType == "" {
		writeError(w, http.StatusBadRequest, waagent.CodeMediaRejected, "(#131053) Media upload error", "no MIME type")
		return
	}
	s.mu.Lock()
	id := s.storeMedia(data, mimeType, hdr.Filename)
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"id": id})
}

func (s *Server) mediaInfo(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	m, ok := s.media[id]
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusBadRequest, waagent.CodeInvalid, "(#100) Unknown media id", "")
		return
	}
	sum := sha256.Sum256(m.data)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"url": s.BaseURL() + "/media/" + id + "/content", "mime_type": m.mime,
		"sha256": hex.EncodeToString(sum[:]), "file_size": len(m.data), "id": id, "messaging_product": "whatsapp",
	})
}

func (s *Server) content(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	m, ok := s.media[r.PathValue("id")]
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, waagent.CodeInvalid, "(#100) Unknown media id", "")
		return
	}
	w.Header().Set("Content-Type", m.mime)
	w.Write(m.data)
}

func (s *Server) deleteMedia(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	_, ok := s.media[id]
	delete(s.media, id)
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusBadRequest, waagent.CodeInvalid, "(#100) Unknown media id", "")
		return
	}
	w.Write([]byte(`{"success":true}`))
}

func writeError(w http.ResponseWriter, status, code int, message, details string) {
	e := map[string]any{"message": message, "type": "OAuthException", "code": code, "fbtrace_id": "AWfake"}
	if details != "" {
		e["error_data"] = map[string]string{"messaging_product": "whatsapp", "details": details}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": e})
}
