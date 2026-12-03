package webhook

import (
	"math/rand/v2"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/work-frame/goflow/internal/worker"
)

// schedule is the minimum wait after each failed delivery attempt (Task
// 91): after attempt 1, 5 seconds; after attempt 2, 5 minutes; and so on.
// Attempts past the end wait the last entry, 10 hours. With the default 8
// attempts a webhook is tried for at least 27 h 35 min before it is dead;
// with 10, at least 47 h 35 min. The shape follows Svix's.
var schedule = []time.Duration{
	5 * time.Second,
	5 * time.Minute,
	30 * time.Minute,
	2 * time.Hour,
	5 * time.Hour,
	10 * time.Hour,
	10 * time.Hour,
}

// jitterFraction is the most Backoff adds to the schedule: up to 20%,
// never less than the schedule. Webhooks that failed together (a receiver
// that was down) then come back spread out, not all in the same second.
const jitterFraction = 5 // 1/5 = 20%

// ScheduledDelay is the schedule's wait after failed attempt n, without
// jitter: the least a webhook job waits before attempt n+1.
func ScheduledDelay(attempt int) time.Duration {
	i := min(max(attempt, 1), len(schedule)) - 1
	return schedule[i]
}

// Backoff is the wait after failed attempt n for webhook jobs: the
// schedule plus up to 20%. Other job types keep worker.Backoff.
func Backoff(attempt int) time.Duration {
	d := ScheduledDelay(attempt)
	return d + time.Duration(rand.Int64N(int64(d)/jitterFraction+1))
}

var digits = regexp.MustCompile(`^[0-9]+$`)

// retryAfter reads a Retry-After header on a 429 or 503 answer and returns
// the wait it asks for, in whole seconds, capped at
// worker.MaxRequestedDelay. It returns 0 when there is nothing to honour:
//
//   - another status (Retry-After means "come back later" only there)
//   - no header, or more than one
//   - "0", or a date that isn't in the future: valid, but no wait to add
//   - anything else that isn't a whole number of seconds or an HTTP date
//     ("-5", "1.5", "soon"): malformed, ignored
//
// The pool then waits the longer of this and the schedule (worker.RetryDelay).
func retryAfter(code int, h http.Header, now time.Time) time.Duration {
	if code != http.StatusTooManyRequests && code != http.StatusServiceUnavailable {
		return 0
	}
	values := h.Values("Retry-After")
	if len(values) != 1 {
		return 0
	}
	v := strings.TrimSpace(values[0])
	var d time.Duration
	switch {
	case digits.MatchString(v):
		if len(v) > 9 { // more than 31 years in seconds: certainly over the cap
			return worker.MaxRequestedDelay
		}
		n, _ := strconv.Atoi(v)
		d = time.Duration(n) * time.Second
	default:
		t, err := http.ParseTime(v)
		if err != nil {
			return 0
		}
		d = t.Sub(now)
		if rem := d % time.Second; rem > 0 {
			d += time.Second - rem // whole seconds, rounded up: never sooner than asked
		}
	}
	if d <= 0 {
		return 0
	}
	return min(d, worker.MaxRequestedDelay)
}
