package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rahimnathwani/hermitator/internal/spool"
)

// sleeper is a runtime whose sandbox is the test's own spool server. It
// sleeps by pausing the background program, and can get it wrong the ways
// a gVisor release might.
type sleeper struct {
	Runtime
	looksIdle, stops, cold, loses bool

	pid       int
	stop      func()
	destroyed int
}

func (r *sleeper) Wake(ctx context.Context, s *Spec) (string, error) {
	if r.pid != 0 {
		syscall.Kill(r.pid, syscall.SIGCONT)
		if r.cold {
			return WakeCold, nil
		}
		return WakeRestore, nil
	}
	srv := &spool.Server{Root: s.SpoolDir(), Poll: 10 * time.Millisecond, Env: os.Environ()}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() { srv.Serve(ctx); close(done) }()
	r.stop = func() { cancel(); <-done }
	return WakeCold, s.Spool().Prepare()
}

func (r *sleeper) Processes(ctx context.Context, s *Spec) ([]Process, error) {
	b, err := readBeat(ctx, s)
	if err != nil {
		return nil, err
	}
	r.pid = b.pid
	ps := []Process{{PID: 1}, {PID: b.pid, PPID: 1}}
	if r.looksIdle {
		ps = ps[:1]
	}
	return ps, nil
}

func (r *sleeper) Suspend(context.Context, *Spec) (string, error) {
	sig := syscall.SIGSTOP
	if r.loses {
		sig = syscall.SIGKILL
	}
	syscall.Kill(r.pid, sig)
	if r.stops {
		return Stopped, nil
	}
	return Checkpointed, nil
}

func (r *sleeper) Destroy(ctx context.Context, s *Spec) error {
	if r.stop != nil {
		r.stop()
		r.stop = nil
	}
	if r.pid != 0 {
		syscall.Kill(r.pid, syscall.SIGKILL)
	}
	r.destroyed++
	return ctx.Err()
}

func TestCheckSleep(t *testing.T) {
	oldBeat, oldWait := checkBeat, beatWait
	t.Cleanup(func() { checkBeat, beatWait = oldBeat, oldWait })
	for _, tc := range []struct {
		name string
		rt   sleeper
		want string // in the error; empty for none
	}{
		{"works", sleeper{}, ""},
		{"every sandbox looks idle", sleeper{looksIdle: true}, "looks idle"},
		{"sleep stops it", sleeper{stops: true}, "kills what was running"},
		{"restore fails", sleeper{cold: true}, "could not be restored"},
		{"restore without the program", sleeper{loses: true}, "did not survive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			checkBeat = filepath.Join(dir, "beat")
			beatWait = 10 * time.Second
			if tc.rt.loses {
				beatWait = time.Second
			}
			err := CheckSleep(context.Background(), &tc.rt, &Spec{ID: "check", Dir: dir})
			switch {
			case tc.want == "" && err != nil:
				t.Fatal(err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v; want one saying %q", err, tc.want)
			}
			if tc.rt.destroyed != 2 {
				t.Fatalf("destroyed %d times; want before and after", tc.rt.destroyed)
			}
		})
	}
}

// Interrupted, it must still remove its sandbox, and not with the context
// that has just ended.
func TestCheckSleepClearsUpWhenInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	rt := &interrupted{cancel: cancel}
	err := CheckSleep(ctx, rt, &Spec{ID: "check", Dir: t.TempDir()})
	if err == nil || strings.Contains(err.Error(), "clear up") || rt.destroyed != 2 {
		t.Fatalf("err = %v, destroyed %d times", err, rt.destroyed)
	}
}

type interrupted struct {
	sleeper
	cancel func()
}

func (r *interrupted) Wake(ctx context.Context, s *Spec) (string, error) {
	r.cancel()
	return "", ctx.Err()
}
