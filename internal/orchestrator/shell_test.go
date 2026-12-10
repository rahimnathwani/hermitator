package orchestrator

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rahimnathwani/hermitator/internal/spool"
)

func TestFormatShell(t *testing.T) {
	if got := formatShell("", spool.Exit{}); got != "_(no output)_" {
		t.Errorf("empty = %q", got)
	}
	if got := formatShell("a```b\n", spool.Exit{}); got != "```a'''b```" {
		t.Errorf("backticks = %q", got)
	}
	long := strings.Repeat("é", maxShellOutput)
	got := formatShell(long, spool.Exit{Code: 1})
	if !strings.HasPrefix(got, "```…") || !strings.Contains(got, "exit") || !strings.HasSuffix(strings.Split(got, "```")[1], "é") {
		t.Errorf("long output = %.40q…", got)
	}
}

func TestParseRisk(t *testing.T) {
	got := parseRisk("/workspace/shop\t3\t2\n/workspace/clean\t0\t0\ngarbage\n/workspace/new\t       1\t0\n")
	if len(got) != 2 || got[0] != (RepoAtRisk{"/workspace/shop", 3, 2}) || got[1] != (RepoAtRisk{"/workspace/new", 1, 0}) {
		t.Fatalf("parseRisk = %+v", got)
	}
}

func TestShellCommand(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	chat := "self@s.whatsapp.net"
	e.link(t, chat)
	e.m.HandleMessage(ctx, e.msg(chat, "/sh echo hello; echo oops >&2; exit 3", true))
	got := e.rec.wait(t, "text")
	if !strings.Contains(got.body, "```hello\noops```") || !strings.Contains(got.body, "3") {
		t.Fatalf("/sh reply = %q", got.body)
	}
	if turns, _ := e.st.Turns(ctx, e.agent.ID, 1); len(turns) != 0 {
		t.Fatal("/sh ran a model turn")
	}
	// Someone else in the chat cannot run commands.
	e.m.HandleMessage(ctx, e.from("15550009999", "/sh id"))
	time.Sleep(300 * time.Millisecond)
	e.rec.mu.Lock()
	defer e.rec.mu.Unlock()
	for _, s := range e.rec.log {
		if strings.Contains(s.body, "uid=") {
			t.Fatal("a stranger ran /sh")
		}
	}
}
