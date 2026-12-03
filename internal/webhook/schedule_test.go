package webhook

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/work-frame/goflow/internal/job"
	"github.com/work-frame/goflow/internal/worker"
)

// The schedule is the table agreed for Task 91, attempt by attempt.
func TestScheduleIsTheAgreedTable(t *testing.T) {
	want := map[int]time.Duration{
		0: 5 * time.Second, // never asked for, but never less than the first step
		1: 5 * time.Second, 2: 5 * time.Minute, 3: 30 * time.Minute, 4: 2 * time.Hour,
		5: 5 * time.Hour, 6: 10 * time.Hour, 7: 10 * time.Hour, 8: 10 * time.Hour, 9: 10 * time.Hour, 12: 10 * time.Hour,
	}
	for attempt, d := range want {
		if got := ScheduledDelay(attempt); got != d {
			t.Errorf("after attempt %d: %v, want %v", attempt, got, d)
		}
	}
	var total time.Duration
	for a := 1; a < job.DefaultWebhookMaxAttempts; a++ {
		total += ScheduledDelay(a)
	}
	if want := 27*time.Hour + 35*time.Minute + 5*time.Second; total != want {
		t.Errorf("the default %d attempts span at least %v, want %v", job.DefaultWebhookMaxAttempts, total, want)
	}
}

// Jitter only adds: never below the table, at most 20% above it, and it
// does spread (W5).
func TestBackoffAddsUpTo20Percent(t *testing.T) {
	for attempt := 1; attempt <= 9; attempt++ {
		min, max := ScheduledDelay(attempt), ScheduledDelay(attempt)*6/5
		lo, hi := time.Duration(1<<62), time.Duration(0)
		for range 2000 {
			d := Backoff(attempt)
			if d < min || d > max {
				t.Fatalf("after attempt %d: %v, outside [%v, %v]", attempt, d, min, max)
			}
			lo, hi = minDur(lo, d), maxDur(hi, d)
		}
		if spread := hi - lo; spread < (max-min)/2 {
			t.Errorf("after attempt %d: 2000 waits span only %v of a possible %v", attempt, spread, max-min)
		}
	}
}

func minDur(a, b time.Duration) time.Duration { return min(a, b) }
func maxDur(a, b time.Duration) time.Duration { return max(a, b) }

// Retry-After is honoured only where it means "come back later", in its
// two forms, and never as more than 24 hours.
func TestRetryAfterIsReadOnlyWhenUsable(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	h := func(v ...string) http.Header {
		hdr := http.Header{}
		for _, x := range v {
			hdr.Add("Retry-After", x)
		}
		return hdr
	}
	for _, c := range []struct {
		name string
		code int
		hdr  http.Header
		want time.Duration
	}{
		{"seconds on 429", 429, h("120"), 120 * time.Second},
		{"seconds on 503", 503, h(" 3600 "), time.Hour},
		{"a future date", 503, h("Fri, 04 Dec 2026 12:30:00 GMT"), 30 * time.Minute},
		{"a future date, RFC 850", 429, h("Friday, 04-Dec-26 12:01:00 GMT"), time.Minute},
		{"exactly the cap", 429, h("86400"), 24 * time.Hour},
		{"over the cap", 429, h("200000"), 24 * time.Hour},
		{"far over the cap", 429, h("99999999999999999999"), 24 * time.Hour},
		{"a date past the cap", 503, h("Mon, 07 Dec 2026 12:00:00 GMT"), 24 * time.Hour},
		{"zero: valid, nothing to add", 429, h("0"), 0},
		{"a date now: nothing to add", 429, h("Fri, 04 Dec 2026 12:00:00 GMT"), 0},
		{"a past date", 429, h("Thu, 03 Dec 2026 12:00:00 GMT"), 0},
		{"negative", 429, h("-5"), 0},
		{"a fraction", 429, h("1.5"), 0},
		{"words", 503, h("soon"), 0},
		{"empty", 503, h(""), 0},
		{"sent twice", 429, h("10", "20"), 0},
		{"none", 429, h(), 0},
		{"on a 500", 500, h("120"), 0},
		{"on a 502", 502, h("120"), 0},
		{"on a 408", 408, h("120"), 0},
		{"on a 200", 200, h("120"), 0},
	} {
		if got := retryAfter(c.code, c.hdr, now); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A delivery answered 429 or 503 with Retry-After records the accepted
// wait on the attempt and hands it to the pool; other answers don't.
func TestDeliveryPassesRetryAfterOn(t *testing.T) {
	for _, c := range []struct {
		code   int
		header string
		want   time.Duration
	}{
		{429, "120", 120 * time.Second},
		{503, "200000", 24 * time.Hour},
		{503, "0", 0},
		{500, "120", 0},
		{429, "", 0},
	} {
		d, rec := receiver(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if c.header != "" {
				w.Header().Set("Retry-After", c.header)
			}
			w.WriteHeader(c.code)
		}), 0)
		err := d.Handle(context.Background(), run("https://example.com/hook"))
		if err == nil || worker.IsPermanent(err) {
			t.Fatalf("%d %q: err %v, want a retry", c.code, c.header, err)
		}
		asked, ok := worker.RequestedDelay(err)
		if asked != c.want || ok != (c.want > 0) {
			t.Errorf("%d %q: the pool is asked for %v (%v), want %v", c.code, c.header, asked, ok, c.want)
		}
		if a := rec.last(t); a.RetryAfterS != int(c.want/time.Second) || a.Outcome != job.OutcomeRetry {
			t.Errorf("%d %q: recorded %+v, want retry_after_s %d", c.code, c.header, a, int(c.want/time.Second))
		}
	}
}
