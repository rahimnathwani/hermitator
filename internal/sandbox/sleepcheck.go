package sandbox

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/rahimnathwani/hermitator/internal/spool"
)

// Replaced in tests: where CheckSleep's background program writes its
// count, as seen inside the sandbox, and how long it gets to count one
// further.
var (
	checkBeat = "/tmp/hermitator-check"
	beatWait  = 15 * time.Second
)

// CheckSleep puts a sandbox to sleep and wakes it, and reports whether a
// program an agent left running would have survived. s must be a sandbox of
// its own, which CheckSleep destroys; anything left of it from a check
// that was cut short is destroyed first.
//
// It goes through the same Wake and Suspend as every agent, because what
// it guards against is a gVisor release that behaves differently there:
// one made every agent look idle, so sleeps killed what was running, and
// nothing failed or was logged.
func CheckSleep(ctx context.Context, rt Runtime, s *Spec) (err error) {
	if err := rt.Destroy(ctx, s); err != nil {
		return fmt.Errorf("clear up after an earlier check: %w", err)
	}
	defer func() {
		// Also when ctx has ended, or the sandbox would stay.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if derr := rt.Destroy(ctx, s); derr != nil {
			err = errors.Join(err, fmt.Errorf("clear up: %w", derr))
		}
	}()

	if _, err := rt.Wake(ctx, s); err != nil {
		return fmt.Errorf("start a sandbox: %w", err)
	}
	// The count lives only in the program's memory, so only a program that
	// was saved and restored can carry on from it. It ends by itself, in
	// case hermitator is stopped before it can clear up.
	loop := `n=0; while [ $n -lt 3000 ]; do n=$((n+1)); echo $$ $n > ` + checkBeat + `.new; mv ` + checkBeat + `.new ` + checkBeat + `; sleep 0.1; done`
	if _, err := checkJob(ctx, s, "start", "sh -c '"+loop+"' >/dev/null 2>&1 </dev/null &"); err != nil {
		return fmt.Errorf("start a background program: %w", err)
	}
	before, err := nextBeat(ctx, s, beat{})
	if err != nil {
		return fmt.Errorf("the background program did not start: %w", err)
	}

	// Suspend plays safe when it cannot list processes, and then no agent
	// is ever simply stopped; say so here.
	ps, err := rt.Processes(ctx, s)
	if err != nil {
		return fmt.Errorf("list processes: %w", err)
	}
	if IdleProcesses(ps) {
		return errors.New("a sandbox with a program running looks idle, so sleep would kill the program")
	}
	state, err := rt.Suspend(ctx, s)
	if err != nil {
		return fmt.Errorf("sleep: %w", err)
	}
	if state != Checkpointed {
		return fmt.Errorf("sleep left the sandbox %s, not %s, which kills what was running", state, Checkpointed)
	}
	how, err := rt.Wake(ctx, s)
	if err != nil {
		return fmt.Errorf("wake: %w", err)
	}
	if how != WakeRestore {
		return fmt.Errorf("the saved sandbox could not be restored (it started %s), which loses what was running", how)
	}
	// The file outlives the program, so one reading proves nothing: the
	// count has to move on from what it says after the wake.
	after, err := readBeat(ctx, s)
	if err != nil {
		return fmt.Errorf("after waking: %w", err)
	}
	if after, err = nextBeat(ctx, s, after); err != nil {
		return fmt.Errorf("the background program did not survive the sleep: %w", err)
	}
	if after.pid != before.pid || after.n <= before.n {
		return fmt.Errorf("the background program started over: process %d at %d before the sleep, %d at %d after", before.pid, before.n, after.pid, after.n)
	}
	return nil
}

// beat is one reading of the background program: its PID and count.
type beat struct{ pid, n int }

// nextBeat waits for a reading other than last.
func nextBeat(ctx context.Context, s *Spec, last beat) (beat, error) {
	deadline := time.Now().Add(beatWait)
	for {
		b, err := readBeat(ctx, s)
		if err == nil && b != last {
			return b, nil
		}
		if ctx.Err() != nil {
			return beat{}, ctx.Err()
		}
		if time.Now().After(deadline) {
			if err == nil {
				err = fmt.Errorf("its count stayed at %d", b.n)
			}
			return beat{}, err
		}
		select {
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func readBeat(ctx context.Context, s *Spec) (beat, error) {
	out, err := checkJob(ctx, s, "read", "cat "+checkBeat)
	if err != nil {
		return beat{}, err
	}
	pid, n, _ := strings.Cut(strings.TrimSpace(out), " ")
	var b beat
	var err1, err2 error
	b.pid, err1 = strconv.Atoi(pid)
	b.n, err2 = strconv.Atoi(n)
	if err1 != nil || err2 != nil {
		return beat{}, fmt.Errorf("unexpected reading %q", out)
	}
	return b, nil
}

// checkJob runs a shell command under the sandbox's PID 1, as turns run.
func checkJob(ctx context.Context, s *Spec, id, script string) (string, error) {
	// A guest that never answers must not use up the whole check's time.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	id = "check-" + id
	c := s.Spool()
	if err := c.Submit(spool.Job{ID: id, Argv: []string{"sh", "-c", script}}); err != nil {
		return "", err
	}
	defer c.Remove(id)
	var out strings.Builder
	exit, err := c.Follow(ctx, id, func(line []byte) {
		if out.Len() < 4096 {
			out.Write(line)
			out.WriteByte('\n')
		}
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return "", errors.New("the sandbox does not run jobs")
	}
	if err != nil {
		return "", err
	}
	if !exit.OK() {
		return "", fmt.Errorf("%s: %s", exit, strings.TrimSpace(c.Stderr(id, 500)))
	}
	return out.String(), nil
}
