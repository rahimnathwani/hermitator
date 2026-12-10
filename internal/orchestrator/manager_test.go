package orchestrator

import (
	"log/slog"
	"testing"
	"time"

	"github.com/rahimnathwani/hermitator/internal/sandbox"
)

// Wait sees out background work already started, and none starts once it
// has begun. Starting work by checking first and adding to bg after (as
// reap once did, with ctx.Err) let an Add race a blocked Wait, which go
// test -race reported in CI; goBackground does both under the lock Wait
// takes.
func TestBackgroundWorkAndWait(t *testing.T) {
	m := New(Config{}, nil, nil, &sandbox.Local{}, slog.New(slog.DiscardHandler))
	release := make(chan struct{})
	if !m.goBackground(func() { <-release }) {
		t.Fatal("background work refused before Wait")
	}
	waited := make(chan struct{})
	go func() {
		m.Wait()
		close(waited)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		stopped := m.stopped
		m.mu.Unlock()
		if stopped {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Wait never began")
		}
		time.Sleep(time.Millisecond)
	}
	if m.goBackground(func() { t.Error("background work ran after Wait began") }) {
		t.Fatal("background work started after Wait began")
	}
	select {
	case <-waited:
		t.Fatal("Wait returned with background work still running")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return once the work ended")
	}
}
