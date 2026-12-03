package worker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/work-frame/goflow/internal/job"
)

// A delay asked for with After can make the wait longer than the
// schedule, never shorter, and never longer than MaxRequestedDelay.
// Case 78 breaks this one.
func TestRetryDelayIsNeverShorterThanTheSchedule(t *testing.T) {
	boom := errors.New("receiver answered 503")
	for _, c := range []struct {
		name      string
		scheduled time.Duration
		err       error
		want      time.Duration
	}{
		{"nothing asked", 30 * time.Minute, boom, 30 * time.Minute},
		{"asked for less", 30 * time.Minute, After(boom, time.Second), 30 * time.Minute},
		{"asked for more", 5 * time.Second, After(boom, time.Hour), time.Hour},
		{"asked for too much", 5 * time.Second, After(boom, 72*time.Hour), MaxRequestedDelay},
		{"schedule longer than the cap", 30 * time.Hour, After(boom, 72*time.Hour), 30 * time.Hour},
		{"asked for zero", 5 * time.Second, After(boom, 0), 5 * time.Second},
		{"asked for less than zero", 5 * time.Second, After(boom, -time.Hour), 5 * time.Second},
		{"wrapped again", 5 * time.Second, fmt.Errorf("attempt 2: %w", After(boom, time.Hour)), time.Hour},
	} {
		if got := RetryDelay(c.scheduled, c.err); got != c.want {
			t.Errorf("%s: RetryDelay = %v, want %v", c.name, got, c.want)
		}
	}
	if After(nil, time.Hour) != nil {
		t.Error("After(nil) isn't nil")
	}
	if err := After(boom, time.Hour); err.Error() != boom.Error() || !errors.Is(err, boom) {
		t.Errorf("After changes the error: %v", err)
	}
}

// Webhook jobs follow their own schedule, and a delay the handler asks
// for, through the real pool; every other type keeps Backoff.
func TestEachTypeHasItsSchedule(t *testing.T) {
	q, s := &memQueue{pending: []string{"demo", "hook", "hook-asks-less", "hook-asks-more"}},
		newMemStore("demo", "hook", "hook-asks-less", "hook-asks-more")
	s.types = map[string]job.Type{"hook": job.TypeWebhook, "hook-asks-less": job.TypeWebhook, "hook-asks-more": job.TypeWebhook}
	p := newPool(q, s, 1, func(_ context.Context, r Run) error {
		boom := errors.New("down")
		switch r.JobID {
		case "hook-asks-less":
			return After(boom, time.Second)
		case "hook-asks-more":
			return After(boom, 3*time.Hour)
		}
		return boom
	})
	p.Backoff = func(int) time.Duration { return time.Minute }
	p.TypeBackoff = map[job.Type]func(int) time.Duration{job.TypeWebhook: func(int) time.Duration { return time.Hour }}
	start(t, p)
	before := time.Now()

	eventually(t, "all four retried", func() bool { return len(q.scheduled()) == 4 })
	want := map[string]time.Duration{"demo": time.Minute, "hook": time.Hour, "hook-asks-less": time.Hour, "hook-asks-more": 3 * time.Hour}
	q.mu.Lock()
	defer q.mu.Unlock()
	for id, d := range want {
		due := q.delayed[id]
		if got := due.Sub(before); got < d-time.Second || got > d+5*time.Second {
			t.Errorf("%s is due in %v, want %v", id, got.Round(time.Second), d)
		}
	}
}
