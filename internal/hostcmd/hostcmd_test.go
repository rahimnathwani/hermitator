package hostcmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type version string

func (v version) Version() string                          { return string(v) }
func (version) Facts(context.Context) []string             { return nil }
func (version) Doctor(context.Context) (string, bool)      { return "", true }
func (version) Logs(context.Context, int) (string, error)  { return "", nil }
func (version) Restart()                                   {}
func (version) ImageStatus() string                        { return "" }
func (version) UpdateImage(context.Context) (bool, string) { return false, "" }

// A restart notice is announced once, and only while the restart it
// records could still be the one that just finished.
func TestRestartNotice(t *testing.T) {
	dir := t.TempDir()
	c := &Commands{StateDir: dir, Ops: version("v1.2.3")}
	write := func(at time.Time) {
		b, _ := json.Marshal(restartNotice{AccountID: "acct", Chat: "me@s.whatsapp.net", At: at})
		os.WriteFile(filepath.Join(dir, restartNoticeFile), b, 0o600)
	}

	write(time.Now().Add(-5 * time.Second))
	acct, chat, text, ok := c.RestartNotice()
	if !ok || acct != "acct" || chat != "me@s.whatsapp.net" || !strings.Contains(text, "running v1.2.3, 5s after you asked") {
		t.Fatalf("fresh notice = %q %q %q %v", acct, chat, text, ok)
	}
	if _, _, _, ok := c.RestartNotice(); ok {
		t.Fatal("the same notice was announced twice")
	}

	write(time.Now().Add(-restartNoticeFor - time.Minute))
	if _, _, _, ok := c.RestartNotice(); ok {
		t.Fatal("a notice from a restart that never came back was announced")
	}
	if _, err := os.Stat(filepath.Join(dir, restartNoticeFile)); err == nil {
		t.Fatal("a stale notice was left to be found again")
	}

	if _, _, _, ok := (&Commands{}).RestartNotice(); ok {
		t.Fatal("a notice without a state directory")
	}
}
