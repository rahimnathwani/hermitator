package waagent_test

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rahimnathwani/hermitator/internal/waagent"
	"github.com/rahimnathwani/hermitator/internal/waagent/waagenttest"
)

func setup(t *testing.T) (*waagenttest.Server, *waagent.Client) {
	t.Helper()
	srv := waagenttest.New("tok")
	t.Cleanup(srv.Close)
	return srv, waagent.New("tok", waagent.WithBaseURL(srv.BaseURL()))
}

func TestPollFromStartAndOffsets(t *testing.T) {
	srv, c := setup(t)
	ctx := context.Background()
	first := srv.DeliverText("hello")
	srv.DeliverText("again")

	u, err := c.Poll(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(u.Messages) != 2 || u.Messages[0].ID != first || u.Messages[0].Text.Body != "hello" || u.Next != 2 {
		t.Fatalf("poll = %+v", u)
	}
	if u.AgentID != waagenttest.AgentID || u.Names[waagenttest.Creator] != "Alex" {
		t.Fatalf("agent %q names %v", u.AgentID, u.Names)
	}
	// Polling does not consume: the same offset reads the same updates.
	again, err := c.Poll(ctx, 0, 0)
	if err != nil || len(again.Messages) != 2 {
		t.Fatalf("re-read = %+v, %v", again, err)
	}
	// Nothing new: an empty poll keeps the offset it was given.
	empty, err := c.Poll(ctx, u.Next, 0)
	if err != nil || len(empty.Messages) != 0 || empty.Next != u.Next {
		t.Fatalf("empty = %+v, %v", empty, err)
	}
}

func TestPollWaitsForAMessage(t *testing.T) {
	srv, c := setup(t)
	go func() {
		time.Sleep(100 * time.Millisecond)
		srv.DeliverText("late")
	}()
	start := time.Now()
	u, err := c.Poll(context.Background(), 0, 5)
	if err != nil || len(u.Messages) != 1 {
		t.Fatalf("poll = %+v, %v", u, err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("poll did not return when the message arrived")
	}
}

func TestNewerPollReplacesOlder(t *testing.T) {
	_, c := setup(t)
	ctx := context.Background()
	errs := make(chan error, 1)
	go func() {
		_, err := c.Poll(ctx, 0, 3)
		errs <- err
	}()
	time.Sleep(100 * time.Millisecond)
	go c.Poll(ctx, 0, 1)
	err := <-errs
	if !waagent.Retryable(err) || waagent.TokenRejected(err) {
		t.Fatalf("replaced poll: %v (retryable %v)", err, waagent.Retryable(err))
	}
}

func TestTokenRejected(t *testing.T) {
	srv, c := setup(t)
	ctx := context.Background()
	srv.Rotate("new")
	_, err := c.Poll(ctx, 0, 0)
	if !waagent.TokenRejected(err) {
		t.Fatalf("rotated key: %v", err)
	}
	if _, err := waagent.New("", waagent.WithBaseURL(srv.BaseURL())).Poll(ctx, 0, 0); !waagent.TokenRejected(err) {
		t.Fatalf("no key: %v", err)
	}
	// A code-100 answer to a send could be a length cap, not the key.
	srv.Rotate("tok")
	_, err = c.Send(ctx, waagent.Outgoing{To: waagenttest.Creator, Text: strings.Repeat("x", waagent.MaxText+1)})
	if err == nil || waagent.TokenRejected(err) {
		t.Fatalf("over-long text: %v", err)
	}
}

func TestSendTextAndReply(t *testing.T) {
	srv, c := setup(t)
	ctx := context.Background()
	in := srv.DeliverText("question")
	id, err := c.Send(ctx, waagent.Outgoing{To: waagenttest.Creator, Text: "answer", QuoteID: in})
	if err != nil || id == "" {
		t.Fatalf("send = %q, %v", id, err)
	}
	sent := srv.Sent()
	if len(sent) != 1 || sent[0].Text != "answer" || sent[0].QuoteID != in || sent[0].ID != id {
		t.Fatalf("sent = %+v", sent)
	}
}

func TestSendToSomeoneElseIsForbidden(t *testing.T) {
	_, c := setup(t)
	_, err := c.Send(context.Background(), waagent.Outgoing{To: "user:1", Text: "hi"})
	var e *waagent.Error
	if !asError(err, &e) || e.Status != http.StatusForbidden || e.Code != waagent.CodeNotCreator {
		t.Fatalf("err = %v", err)
	}
	if waagent.Retryable(err) || waagent.Unknown(err) {
		t.Fatal("a 403 is neither retryable nor unknown")
	}
}

func TestUploadSendAndDownloadMedia(t *testing.T) {
	srv, c := setup(t)
	ctx := context.Background()
	pdf := []byte("%PDF-1.4 fake")
	id, err := c.Upload(ctx, pdf, "application/pdf", "report.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if got, mimeType := srv.MediaBytes(id); !bytes.Equal(got, pdf) || mimeType != "application/pdf" {
		t.Fatalf("stored %q as %s", got, mimeType)
	}
	if _, err := c.Send(ctx, waagent.Outgoing{To: waagenttest.Creator, Kind: "document", MediaID: id, Caption: "here", FileName: "report.pdf"}); err != nil {
		t.Fatal(err)
	}
	if s := srv.Sent()[0]; s.Type != "document" || s.MediaID != id || s.Name != "report.pdf" || s.Caption != "here" {
		t.Fatalf("sent = %+v", s)
	}

	photo := srv.AddMedia([]byte("jpegbytes"), "image/jpeg", "")
	srv.Deliver(waagent.Message{Type: "image", Image: photo})
	u, err := c.Poll(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	md, kind := u.Messages[0].Attachment()
	if kind != "image" || md.ID != photo.ID {
		t.Fatalf("attachment %s %+v", kind, md)
	}
	data, err := c.Download(ctx, md.ID, 1<<20)
	if err != nil || string(data) != "jpegbytes" {
		t.Fatalf("download = %q, %v", data, err)
	}
	if _, err := c.Download(ctx, md.ID, 3); err == nil {
		t.Fatal("download over the limit succeeded")
	}
	if err := c.DeleteMedia(ctx, md.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Media(ctx, md.ID); err == nil {
		t.Fatal("deleted media still there")
	}
}

func TestDownloadChecksDigest(t *testing.T) {
	srv, c := setup(t)
	md := srv.AddMedia([]byte("original"), "image/png", "")
	srv.Fail = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/content") {
			w.Write([]byte("tampered"))
			return true
		}
		return false
	}
	if _, err := c.Download(context.Background(), md.ID, 1<<20); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("err = %v", err)
	}
}

func TestMarkReadWithTyping(t *testing.T) {
	srv, c := setup(t)
	ctx := context.Background()
	in := srv.DeliverText("hi")
	if err := c.MarkRead(ctx, in, true); err != nil {
		t.Fatal(err)
	}
	if err := c.MarkRead(ctx, "wamid.nope", false); err == nil {
		t.Fatal("marking an unknown message read succeeded")
	}
	if r := srv.Reads(); len(r) != 1 || r[0].MessageID != in || !r[0].Typing {
		t.Fatalf("reads = %+v", r)
	}
}

func TestErrorClasses(t *testing.T) {
	srv, c := setup(t)
	ctx := context.Background()
	var status atomic.Int32
	var code atomic.Int32
	srv.Fail = func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(status.Load()))
		w.Write([]byte(`{"error":{"message":"x","type":"OAuthException","code":` + strconv.Itoa(int(code.Load())) + `,"fbtrace_id":"T"}}`))
		return true
	}
	for _, tc := range []struct {
		status, code       int
		retryable, unknown bool
	}{
		{429, waagent.CodeRateLimited, true, false},
		{503, waagent.CodeNotAccepted, true, false},
		{500, waagent.CodeInternal, false, true},
		{400, waagent.CodeMalformed, false, false},
	} {
		status.Store(int32(tc.status))
		code.Store(int32(tc.code))
		_, err := c.Send(ctx, waagent.Outgoing{To: waagenttest.Creator, Text: "hi"})
		if waagent.Retryable(err) != tc.retryable || waagent.Unknown(err) != tc.unknown {
			t.Errorf("HTTP %d: retryable %v unknown %v", tc.status, waagent.Retryable(err), waagent.Unknown(err))
		}
		var e *waagent.Error
		if !asError(err, &e) || e.TraceID != "T" || e.Path != "messages" {
			t.Errorf("HTTP %d: %#v", tc.status, err)
		}
	}
}

func TestMessageTime(t *testing.T) {
	m := waagent.Message{Timestamp: "1736844652"}
	if m.Time().Unix() != 1736844652 {
		t.Fatal(m.Time())
	}
}

func asError(err error, e **waagent.Error) bool {
	x, ok := err.(*waagent.Error)
	*e = x
	return ok
}
