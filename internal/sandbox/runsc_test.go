package sandbox

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeRunsc stands in for a gVisor release: `ps` lists the sandbox's host
// process, as it has since release-20261207, and `debug --ps` prints list.
func fakeRunsc(t *testing.T, list string) (*Runsc, *Spec, func() string) {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	os.WriteFile(filepath.Join(dir, "list"), []byte(list), 0o600)
	script := `#!/bin/sh
while [ "${1#--}" != "$1" ]; do shift 2; done
echo "$1" >> "` + calls + `"
case "$1" in
state) echo '{"status":"running"}' ;;
ps) printf 'PID       SANDBOX\n465095    abc\n' ;;
debug) [ "$2" = --ps ] && cat "` + dir + `/list" ;;
checkpoint) echo image > "$3/checkpoint.img" ;;
esac
`
	bin := filepath.Join(dir, "runsc")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &Runsc{Binary: bin, Root: dir, Log: slog.New(slog.DiscardHandler)}
	return r, &Spec{ID: "abc", Dir: t.TempDir()}, func() string {
		b, _ := os.ReadFile(calls)
		return string(b)
	}
}

const psHeader = "UID       PID       PPID      PGID      C         TTY       STIME     TIME      CMD\n" +
	"0         1         0         1         0         ?         00:45     370ms     hermitator-gues\n"

// After a gVisor upgrade every agent looked idle, so its background
// processes were killed at each sleep instead of being saved.
func TestSuspendKeepsBackgroundProcesses(t *testing.T) {
	for _, tc := range []struct {
		name, list, want string
	}{
		{"a server runs", psHeader + "0         109       1         109       0         ?         00:47     130ms     python\n", Checkpointed},
		{"only init", psHeader, Stopped},
		{"a list it cannot read", "PID       SANDBOX\n465095    abc\n", Checkpointed},
		{"no list", "", Checkpointed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, s, calls := fakeRunsc(t, tc.list)
			got, err := r.Suspend(context.Background(), s)
			if err != nil || got != tc.want {
				t.Fatalf("Suspend = %q, %v; want %q", got, err, tc.want)
			}
			if saved := strings.Contains(calls(), "checkpoint"); saved != (tc.want == Checkpointed) || saved != s.hasCheckpoint() {
				t.Fatalf("checkpoint taken = %v; runsc calls:\n%s", saved, calls())
			}
		})
	}
}
