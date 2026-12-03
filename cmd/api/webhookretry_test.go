package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/work-frame/goflow/internal/egress"
	"github.com/work-frame/goflow/internal/job"
)

// maxAttemptsOf reads a job's max_attempts.
func maxAttemptsOf(t *testing.T, client *http.Client, base, token, id string) int {
	t.Helper()
	n, _ := retryStateOf(t, client, base, token, id)
	return n
}

// retryStateOf reads a job's max_attempts and next_attempt_at.
func retryStateOf(t *testing.T, client *http.Client, base, token, id string) (maxAttempts int, next time.Time) {
	t.Helper()
	status, _, body := requestAs(t, client, http.MethodGet, base+"/api/v1/jobs/"+id, token, "")
	if status != http.StatusOK {
		t.Fatalf("get %s: %d %s", id, status, body)
	}
	var got struct {
		MaxAttempts   int        `json:"max_attempts"`
		NextAttemptAt *time.Time `json:"next_attempt_at"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.NextAttemptAt != nil {
		next = *got.NextAttemptAt
	}
	return got.MaxAttempts, next
}

// A webhook job without max_attempts gets the whole schedule; every other
// job keeps 3, and an explicit value is kept (W2).
func TestWebhookJobsDefaultToEightAttempts(t *testing.T) {
	parallelTest(t)
	dbURL := testDatabaseURL(t)
	base, _ := startServer(t, dbURL)
	client := testClient(t, 5*time.Second)
	token := signUp(t, client, base, dbURL)
	if status, _, body := requestAs(t, client, http.MethodPost, base+"/api/v1/webhook-secret", token, ""); status != http.StatusCreated {
		t.Fatalf("webhook-secret: %d %s", status, body)
	}
	for _, c := range []struct {
		body string
		want int
	}{
		{`{"title":"hook","type":"webhook","webhook":{"url":"https://example.com/hook","body":{}}}`, job.DefaultWebhookMaxAttempts},
		{`{"title":"hook 2","type":"webhook","webhook":{"url":"https://example.com/hook","body":{}},"max_attempts":2}`, 2},
		{`{"title":"hook 10","type":"webhook","webhook":{"url":"https://example.com/hook","body":{}},"max_attempts":10}`, 10},
		{`{"title":"sleep:1s"}`, job.DefaultMaxAttempts},
	} {
		status, _, body := requestAs(t, client, http.MethodPost, base+"/api/v1/jobs", token, c.body)
		var created struct {
			ID          string `json:"id"`
			MaxAttempts int    `json:"max_attempts"`
		}
		json.Unmarshal(body, &created)
		if status != http.StatusCreated || created.MaxAttempts != c.want {
			t.Errorf("%s: %d, max_attempts %d, want %d", c.body, status, created.MaxAttempts, c.want)
		}
	}
}

// A receiver answering 429 with Retry-After: 3600 makes the next attempt
// wait an hour, not the schedule's 5 seconds, and the attempt says so. The
// due time is read from PostgreSQL, through the API.
func TestWebhookRetryAfterIsHonouredEndToEnd(t *testing.T) {
	parallelTest(t)
	var hits atomic.Int32
	recv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(recv.Close)

	cfg := testConfig("127.0.0.1:0", testDatabaseURL(t))
	cfg.RedisURL = testRedisURL(t)
	cfg.Workers = 1
	cfg.WebhookClient = egress.NewTestClient(t, egress.TestOptions{
		Allow:   []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		Hosts:   map[string]netip.AddrPort{"example.com": netip.MustParseAddrPort(recv.Listener.Addr().String())},
		RootCAs: recv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
	})
	base, _ := startServerWith(t, cfg)
	client := testClient(t, 5*time.Second)
	token := signUp(t, client, base, cfg.DatabaseURL)
	if status, _, body := requestAs(t, client, http.MethodPost, base+"/api/v1/webhook-secret", token, ""); status != http.StatusCreated {
		t.Fatalf("webhook-secret: %d %s", status, body)
	}
	status, _, body := requestAs(t, client, http.MethodPost, base+"/api/v1/jobs", token,
		`{"title":"busy receiver","type":"webhook","webhook":{"url":"https://example.com/hook","body":{"n":1}}}`)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, body)
	}
	var created struct{ ID string }
	json.Unmarshal(body, &created)

	deadline := time.Now().Add(15 * time.Second)
	for {
		st, attempts := jobState(t, client, base, token, created.ID)
		if st == "retrying" && attempts == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job is %s after %d attempts, want retrying after 1", st, attempts)
		}
		time.Sleep(50 * time.Millisecond)
	}
	attemptAt := time.Now()
	_, next := retryStateOf(t, client, base, token, created.ID)
	if wait := next.Sub(attemptAt); wait < 59*time.Minute || wait > 61*time.Minute {
		t.Errorf("next attempt in %v, want about 1 h: the receiver's Retry-After, not the 5 s schedule", wait.Round(time.Second))
	}

	status, _, body = requestAs(t, client, http.MethodGet, base+"/api/v1/jobs/"+created.ID+"/attempts", token, "")
	if status != http.StatusOK || !strings.Contains(string(body), `"retry_after_s":3600`) || !strings.Contains(string(body), `"status_code":429`) {
		t.Errorf("attempts: %d %s, want 429 with retry_after_s 3600", status, body)
	}
	time.Sleep(6 * time.Second) // past the 5–6 s the schedule alone would wait
	if n := hits.Load(); n != 1 {
		t.Errorf("the receiver was called %d times, want 1: it asked for an hour", n)
	}
}

// cmd/worker can't be started in a test (it needs its own process); its
// source must give webhook jobs the same schedule as the API.
func TestWorkerUsesTheWebhookSchedule(t *testing.T) {
	parallelTest(t)
	src := readRepoFile(t, "cmd/worker/main.go")
	if !strings.Contains(src, "TypeBackoff: map[job.Type]func(int) time.Duration{job.TypeWebhook: webhook.Backoff}") {
		t.Error("cmd/worker doesn't give webhook jobs webhook.Backoff")
	}
}
