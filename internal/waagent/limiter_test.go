package waagent

import (
	"context"
	"testing"
	"time"
)

func TestLimiterAllowsNPerRollingMinute(t *testing.T) {
	now := time.Unix(1000, 0)
	var slept []time.Duration
	l := newLimiter(3)
	l.now = func() time.Time { return now }
	l.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		now = now.Add(d)
		return nil
	}
	ctx := context.Background()
	for range 3 {
		l.wait(ctx)
		now = now.Add(10 * time.Second)
	}
	if len(slept) != 0 {
		t.Fatalf("slept within the limit: %v", slept)
	}
	// The fourth waits until the first is a minute old: 30 s from now.
	l.wait(ctx)
	if len(slept) != 1 || slept[0] != 30*time.Second {
		t.Fatalf("slept %v", slept)
	}
}

func TestLimiterGivesUpWithItsContext(t *testing.T) {
	l := newLimiter(1)
	l.wait(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.wait(ctx); err == nil {
		t.Fatal("wait returned nil after cancel")
	}
}
