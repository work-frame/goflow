package loadgen

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI creates jobs j1, j2, ... and answers each job's status from
// done(n, age): n is the job's number, age how long since it was created.
// It has no event stream, so the run finds every job by polling.
type fakeAPI struct {
	mu      sync.Mutex
	created []time.Time
	done    func(n int, age time.Duration) bool
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/jobs":
		f.mu.Lock()
		f.created = append(f.created, time.Now())
		n := len(f.created)
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"id":"j%d","title":"sleep:0s","status":"pending"}`, n)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/jobs/j"):
		n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/api/v1/jobs/j"))
		f.mu.Lock()
		age := time.Since(f.created[n-1])
		f.mu.Unlock()
		status := "pending"
		if f.done(n, age) {
			status = "completed"
		}
		json.NewEncoder(w).Encode(map[string]string{"id": fmt.Sprintf("j%d", n), "title": "sleep:0s", "status": status})
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}

func (f *fakeAPI) times() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.created)
}

func pacedRun(t *testing.T, f *fakeAPI, cfg Config) Report {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	cfg.API, cfg.Token = srv.URL, "t"
	cfg.PollEvery, cfg.PollBatch = 10*time.Millisecond, 500
	rep, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Window == nil {
		t.Fatal("a paced run has no Window report")
	}
	return rep
}

// Creates follow the schedule: Rate per second, evenly spaced, for warm-up
// plus window, and the window's share is the cohort.
func TestPacedRunKeepsItsSchedule(t *testing.T) {
	f := &fakeAPI{done: func(int, time.Duration) bool { return true }}
	rep := pacedRun(t, f, Config{Rate: 50, Warmup: 200 * time.Millisecond, Measure: 400 * time.Millisecond, Wait: 5 * time.Second})
	times := f.times()
	if len(times) != 30 || rep.Window.Scheduled != 20 {
		t.Fatalf("%d creates, %d in the window; want 30 and 20", len(times), rep.Window.Scheduled)
	}
	slices.SortFunc(times, func(a, b time.Time) int { return a.Compare(b) })
	if span := times[len(times)-1].Sub(times[0]); span < 540*time.Millisecond || span > 800*time.Millisecond {
		t.Errorf("30 creates at 50/s spanned %v, want about 580 ms", span)
	}
	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap > 80*time.Millisecond {
			t.Errorf("create %d came %v after the one before; want about 20 ms", i, gap)
		}
	}
	if !rep.Window.RateHeld || rep.Window.CompletionRatio != 1 {
		t.Errorf("window %+v: want the rate held and every job completed", rep.Window)
	}
}

// Warm-up jobs never reach the cohort's numbers: here they never finish,
// and the cohort is still complete. Case 79 breaks this one.
func TestWarmupJobsAreNotInTheCohort(t *testing.T) {
	const warmupJobs = 10 // 50/s for 200 ms
	f := &fakeAPI{done: func(n int, _ time.Duration) bool { return n > warmupJobs }}
	rep := pacedRun(t, f, Config{Rate: 50, Warmup: 200 * time.Millisecond, Measure: 400 * time.Millisecond, Wait: 500 * time.Millisecond})
	w := rep.Window
	if w.Scheduled != 20 || w.Completed != 20 || w.CompletionRatio != 1 || len(w.Unfinished) != 0 {
		t.Errorf("cohort %d scheduled, %d completed, ratio %.3f, %d unfinished; want 20, 20, 1 and 0: warm-up jobs counted",
			w.Scheduled, w.Completed, w.CompletionRatio, len(w.Unfinished))
	}
	if len(rep.Unfinished) != warmupJobs {
		t.Errorf("the run reports %d unfinished jobs, want the %d warm-up ones", len(rep.Unfinished), warmupJobs)
	}
}

// Jobs created at the very end of the window are followed until they
// finish: a job that takes 300 ms counts as completed, whatever time the
// window closed. The window doesn't penalize late arrivals.
func TestTheCohortIsDrainedAfterTheWindow(t *testing.T) {
	f := &fakeAPI{done: func(_ int, age time.Duration) bool { return age >= 300*time.Millisecond }}
	rep := pacedRun(t, f, Config{Rate: 50, Warmup: 100 * time.Millisecond, Measure: 300 * time.Millisecond, Wait: 3 * time.Second})
	w := rep.Window
	if w.CompletionRatio != 1 || w.Completed != w.Scheduled {
		t.Errorf("ratio %.3f (%d of %d): want 1, every cohort job followed past the window's end", w.CompletionRatio, w.Completed, w.Scheduled)
	}
	if w.P50 < 300*time.Millisecond || w.P95 > 600*time.Millisecond {
		t.Errorf("p50 %v, p95 %v: want each about 300 ms", w.P50, w.P95)
	}
}

// Cohort jobs still open when the drain limit runs out are incomplete:
// listed, and counted against the ratio.
func TestUnfinishedCohortJobsCountAsIncomplete(t *testing.T) {
	f := &fakeAPI{done: func(n int, _ time.Duration) bool { return n%4 != 0 }} // every fourth never finishes
	rep := pacedRun(t, f, Config{Rate: 50, Warmup: 0, Measure: 400 * time.Millisecond, Wait: 300 * time.Millisecond})
	w := rep.Window
	if w.Scheduled != 20 || len(w.Unfinished) != 5 || w.Completed != 15 || w.CompletionRatio != 0.75 {
		t.Errorf("cohort: %d scheduled, %d completed, unfinished %v, ratio %.3f; want 20, 15, 5 listed, 0.75",
			w.Scheduled, w.Completed, w.Unfinished, w.CompletionRatio)
	}
	if !PastKnee(w.CompletionRatio, w.P95) {
		t.Error("a cohort with a quarter unfinished isn't past the knee")
	}
}

// The knee's two thresholds, each on both sides.
func TestPastKnee(t *testing.T) {
	for _, c := range []struct {
		ratio float64
		p95   time.Duration
		want  bool
	}{
		{1, time.Second, false},
		{0.95, 2 * time.Second, false},
		{0.9499, time.Second, true},
		{1, 2*time.Second + time.Millisecond, true},
		{0.5, 5 * time.Second, true},
	} {
		if got := PastKnee(c.ratio, c.p95); got != c.want {
			t.Errorf("PastKnee(%v, %v) = %v, want %v", c.ratio, c.p95, got, c.want)
		}
	}
}

// A paced run refuses settings that make no sense, before sending anything.
func TestPacedRunRefusesBadSettings(t *testing.T) {
	for _, cfg := range []Config{
		{API: "http://127.0.0.1:1", Token: "t", Rate: 10, Measure: 0},
		{API: "http://127.0.0.1:1", Token: "t", Rate: 10, Measure: time.Second, Warmup: -time.Second},
		{API: "http://127.0.0.1:1", Token: "t", Rate: 20000, Measure: time.Second},
	} {
		if _, err := Run(context.Background(), cfg); err == nil {
			t.Errorf("Run(%+v) = nil error, want a refusal", cfg)
		}
	}
}
