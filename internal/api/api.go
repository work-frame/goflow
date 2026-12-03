package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/work-frame/goflow/internal/auth"
	"github.com/work-frame/goflow/internal/job"
	"github.com/work-frame/goflow/internal/metrics"
	"github.com/work-frame/goflow/internal/web"
)

const (
	// dbTimeout caps every storage call made while handling a request.
	dbTimeout = 3 * time.Second

	// statusClientClosedRequest is nginx's convention for "the client hung up first".
	// It isn't in the HTTP standard, but it keeps these out of the 5xx error count.
	statusClientClosedRequest = 499
)

// JobStore is what the API needs from job storage.
// database.JobStore satisfies it in production. Tests use small in-memory fakes.
type JobStore interface {
	Add(ctx context.Context, j *job.Job) error
	Get(ctx context.Context, userID, id string) (*job.Job, error)
	List(ctx context.Context, userID string, p job.ListParams) (job.Page, error)
	Delete(ctx context.Context, userID, id string) error
	// GetByIdempotencyKey finds the job userID created with key.
	GetByIdempotencyKey(ctx context.Context, userID, key string) (*job.Job, error)
	// Rerun puts a dead or failed job back to pending with fresh attempts.
	Rerun(ctx context.Context, userID, id string) (*job.Job, error)
}

// Pinger reports whether a dependency is reachable. *sql.DB satisfies it.
type Pinger interface {
	PingContext(ctx context.Context) error
}

// Waker is told that a new job is waiting in the outbox. *relay.Relay
// satisfies it. Wake must never block.
type Waker interface {
	Wake()
}

// Deps is everything the API needs from the outside world.
// A struct instead of a long parameter list: Task 17 adds a token signer
// without touching every NewRouter call again. Tests fill in only what they use.
type Deps struct {
	Jobs     JobStore
	Users    UserStore
	Sessions SessionStore
	Hasher   auth.Hasher
	DB       Pinger
	Logger   *slog.Logger
	// Relay is optional. nil means no queue is configured: jobs and their
	// outbox rows are saved, and wait there until a relay runs.
	//
	// It must be a true nil, not a nil *relay.Relay stored in the interface:
	// an interface holding a nil pointer is not == nil (see cmd/api and
	// FAILURES.md, case 25).
	Relay Waker

	// Live is optional: nil means no Redis is configured, and the live
	// update endpoints answer 503. Same rule as Relay: a true nil only.
	Live LiveEvents
	// StreamHeartbeat is how often an idle event stream sends a comment
	// line. Zero means every 25 seconds; tests set it lower.
	StreamHeartbeat time.Duration

	// RegistrationClosed turns POST /api/v1/auth/register off. The zero value
	// is open so tests stay short; production sets it from GOFLOW_REGISTRATION,
	// which defaults to closed.
	RegistrationClosed bool

	// Limiter applies the rate limits. nil means no limits: tests that
	// aren't about limits leave it out.
	Limiter RateLimiter
	// ClientIPHeader names the header a trusted proxy puts the client's
	// address in ("CF-Connecting-IP" on Render). Empty means use the
	// connection's address, the only safe choice without such a proxy.
	ClientIPHeader string

	// Metrics, when set, records every request. nil: nothing recorded.
	Metrics *metrics.Metrics
	// MetricsToken protects GET /metrics. Empty: the route doesn't exist.
	MetricsToken string

	// LogIPHeaders adds one "client ip sources" log line per request: the
	// connection's address and every header a proxy might put the client's
	// address in. For finding out which one to trust (Phase 9); off normally.
	LogIPHeaders bool

	// WebhookSecrets keeps users' signing secrets. nil: webhook jobs and
	// the secret endpoint answer 503.
	WebhookSecrets WebhookSecrets
	// WebhookAttempts lists delivery attempts. nil: the endpoint answers 503.
	WebhookAttempts WebhookAttempts

	// Keys keeps API keys (Task 86). nil: keys are refused with 401 and the
	// key endpoints answer 503.
	Keys KeyStore
}

// NewRouter returns the HTTP handler for the whole API, wrapped in middleware.
//
// Request flow, outermost first:
// withRequestID → logRequests → recordMetrics → recoverPanics → jsonMuxErrors → mux → handler
func NewRouter(d Deps) http.Handler {
	h := &handler{store: d.Jobs, relay: d.Relay, live: d.Live, heartbeat: d.StreamHeartbeat, users: d.Users, sessions: d.Sessions, hasher: d.Hasher, db: d.DB, logger: d.Logger, registrationClosed: d.RegistrationClosed, limiter: d.Limiter, clientIPHeader: d.ClientIPHeader, metrics: d.Metrics,
		secrets: d.WebhookSecrets, attempts: d.WebhookAttempts, keys: d.Keys}
	h.prepareDummyHash()

	mux := http.NewServeMux()
	// The dashboard: "/", "/app.js" and "/style.css". Every other path
	// still gets the API's JSON 404.
	web.Register(mux)
	mux.HandleFunc("GET /healthz", handleHealth)
	mux.HandleFunc("GET /readyz", h.ready)
	mux.HandleFunc("POST /api/v1/auth/register", h.register)
	mux.HandleFunc("POST /api/v1/auth/login", h.login)
	mux.HandleFunc("POST /api/v1/auth/logout", h.requireSession(h.logout))
	mux.HandleFunc("POST /api/v1/auth/logout-all", h.requireSession(h.logoutAll))
	mux.HandleFunc("POST /api/v1/auth/password", h.requireSession(h.changePassword))
	mux.HandleFunc("GET /api/v1/auth/me", h.requireSession(h.me))
	// requireAuth: a session, or an API key with the named scope (Task 86).
	// Every other route takes a session only: a new route is closed to
	// keys unless it is added here with a scope.
	mux.HandleFunc("POST /api/v1/jobs", h.requireAuth(auth.ScopeJobsCreate, h.createJob))
	mux.HandleFunc("GET /api/v1/jobs", h.requireAuth(auth.ScopeJobsRead, h.listJobs))
	mux.HandleFunc("GET /api/v1/jobs/{id}", h.requireAuth(auth.ScopeJobsRead, h.getJob))
	mux.HandleFunc("GET /api/v1/jobs/{id}/attempts", h.requireAuth(auth.ScopeJobsRead, h.listAttempts))
	mux.HandleFunc("DELETE /api/v1/jobs/{id}", h.requireSession(h.deleteJob))
	mux.HandleFunc("POST /api/v1/jobs/{id}/retry", h.requireSession(h.retryJob))
	mux.HandleFunc("POST /api/v1/webhook-secret", h.requireSession(h.rotateSecret))
	mux.HandleFunc("POST /api/v1/events/ticket", h.requireSession(h.createTicket))
	mux.HandleFunc("POST /api/v1/keys", h.requireSession(h.keysAvailable(h.createKey)))
	mux.HandleFunc("GET /api/v1/keys", h.requireSession(h.keysAvailable(h.listKeys)))
	mux.HandleFunc("DELETE /api/v1/keys/{id}", h.requireSession(h.keysAvailable(h.revokeKey)))
	mux.HandleFunc("POST /api/v1/keys/revoke-all", h.requireSession(h.keysAvailable(h.revokeAllKeys)))
	// No requireSession: a browser's EventSource can't send the
	// Authorization header, so the stream authenticates with a ticket.
	mux.HandleFunc("GET /api/v1/events", h.streamEvents)
	if d.Metrics != nil && d.MetricsToken != "" {
		mux.Handle("GET /metrics", d.Metrics.Handler(d.MetricsToken))
	}

	var handler http.Handler = mux
	handler = jsonMuxErrors(handler)
	handler = recoverPanics(d.Logger, handler)
	if d.Metrics != nil {
		// Outside recoverPanics, so a panic counts as the 500 it became.
		handler = recordMetrics(d.Metrics, handler)
	}
	handler = logRequests(d.Logger, handler)
	if d.LogIPHeaders {
		handler = logIPSources(d.Logger, handler)
	}
	handler = withRequestID(handler)
	return handler
}

// handler holds what the endpoints depend on.
type handler struct {
	store     JobStore
	relay     Waker      // nil when no queue is configured
	live      LiveEvents // nil when no queue is configured
	heartbeat time.Duration
	users     UserStore
	sessions  SessionStore
	dummy     dummyHash
	hasher    auth.Hasher
	db        Pinger
	logger    *slog.Logger

	registrationClosed bool
	limiter            RateLimiter // nil: no limits
	metrics            *metrics.Metrics
	clientIPHeader     string

	secrets  WebhookSecrets  // nil: webhooks unavailable
	attempts WebhookAttempts // nil: attempts unavailable
	keys     KeyStore        // nil: API keys unavailable
}

// dbContext derives a storage context from the request: it ends when the client
// disconnects, the server cancels the request, or dbTimeout passes.
func dbContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), dbTimeout)
}

// internalError logs the real cause server-side and sends the client a generic 500.
func (h *handler) internalError(w http.ResponseWriter, r *http.Request, err error) {
	h.logger.Error("internal error", "request_id", RequestID(r.Context()), "err", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

// storeError turns an unexpected storage error into the right response.
func (h *handler) storeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, context.Canceled):
		h.logger.Info("request cancelled by client", "request_id", RequestID(r.Context()))
		w.WriteHeader(statusClientClosedRequest)
	case errors.Is(err, context.DeadlineExceeded):
		h.logger.Warn("storage timeout", "request_id", RequestID(r.Context()), "err", err)
		writeError(w, http.StatusServiceUnavailable, "service temporarily unavailable")
	default:
		h.internalError(w, r, err)
	}
}

// handleHealth is the liveness check: the process is up and serving HTTP.
func handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ready is the readiness check: can this instance serve real traffic right now?
func (h *handler) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	// Only the database: with the outbox, this instance can accept jobs
	// while Redis is down. They wait in the outbox until it's back.
	if err := h.db.PingContext(ctx); err != nil {
		h.notReady(w, r, "database", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// notReady logs which dependency failed and answers 503. The client learns
// only "not ready": addresses and error details stay in the logs.
func (h *handler) notReady(w http.ResponseWriter, r *http.Request, dependency string, err error) {
	h.logger.Warn("readiness check failed", "request_id", RequestID(r.Context()), "dependency", dependency, "err", err)
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready"})
}

type createJobRequest struct {
	Title string `json:"title"`
	// Type is "demo" (the default) or "webhook"; a webhook job needs
	// Webhook, and no other job may have one.
	Type        job.Type     `json:"type"`
	Webhook     *job.Webhook `json:"webhook"`
	MaxAttempts *int         `json:"max_attempts"`
}

// applyCreateRequest sets j's type, payload and attempt limit from req. A
// *job.InvalidError's message is safe to show to the client.
func applyCreateRequest(j *job.Job, req createJobRequest) error {
	switch req.Type {
	case "", job.TypeDemo:
		if req.Webhook != nil {
			return job.Invalidf(`"webhook" is only allowed with "type": "webhook"`)
		}
	case job.TypeWebhook:
		if req.Webhook == nil {
			return job.Invalidf(`a webhook job needs "webhook": {"url": ..., "body": ...}`)
		}
		if err := job.ValidateWebhook(*req.Webhook); err != nil {
			return err
		}
		j.Type = job.TypeWebhook
		j.Webhook = req.Webhook
		j.MaxAttempts = job.DefaultWebhookMaxAttempts // unless the request says otherwise, below
	default:
		return job.Invalidf(`type must be "demo" or "webhook"`)
	}
	if req.MaxAttempts != nil {
		if err := job.ValidateMaxAttempts(*req.MaxAttempts); err != nil {
			return err
		}
		j.MaxAttempts = *req.MaxAttempts
	}
	return nil
}

// Idempotency-Key: a client sends a unique value with a create, and sends
// the same value again if it never saw the answer (a timeout, a dropped
// connection). The second request returns the first job instead of making
// another. Names and status codes follow the IETF draft
// draft-ietf-httpapi-idempotency-key-header.
const (
	idempotencyKeyHeader = "Idempotency-Key"
	replayedHeader       = "Idempotent-Replayed"
)

// idempotencyKey returns the request's key, "" if it has none, or an error
// if the header is there but unusable.
func idempotencyKey(r *http.Request) (string, error) {
	values := r.Header.Values(idempotencyKeyHeader)
	switch len(values) {
	case 0:
		return "", nil
	case 1:
		if err := job.ValidateIdempotencyKey(values[0]); err != nil {
			return "", err
		}
		return values[0], nil
	default:
		return "", errors.New("send one Idempotency-Key header, not several")
	}
}

func (h *handler) createJob(w http.ResponseWriter, r *http.Request) {
	// First, before any other work: a key over its limits costs nothing more.
	if h.limitKeyJobs(w, r) {
		return
	}
	key, err := idempotencyKey(r)
	if err != nil {
		writeError(w, http.StatusBadRequest,
			fmt.Sprintf("Idempotency-Key must be 1 to %d visible ASCII characters, sent once", job.MaxIdempotencyKeyLength))
		return
	}

	var req createJobRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeRequestError(w, err)
		return
	}

	j, err := job.New(req.Title)
	switch {
	case errors.Is(err, job.ErrEmptyTitle):
		writeError(w, http.StatusBadRequest, "title is required")
		return
	case errors.Is(err, job.ErrTitleTooLong):
		writeError(w, http.StatusBadRequest,
			fmt.Sprintf("title must be at most %d characters", job.MaxTitleLength))
		return
	case err != nil:
		h.internalError(w, r, err)
		return
	}
	if err := applyCreateRequest(j, req); err != nil {
		var invalid *job.InvalidError
		if errors.As(err, &invalid) {
			writeError(w, http.StatusBadRequest, invalid.Error())
			return
		}
		h.internalError(w, r, err)
		return
	}

	ctx, cancel := dbContext(r)
	defer cancel()

	// A webhook is always signed, so its owner needs a secret first
	// (Task 65, decision K6).
	if j.Type == job.TypeWebhook && !h.requireSecret(ctx, w, r) {
		return
	}

	// The owner always comes from the session or the key, never from the
	// request body.
	j.UserID = callerID(r)
	j.IdempotencyKey = key
	if k := currentKey(r); k != nil {
		j.APIKeyID = k.ID
	}
	// One transaction: the job and its outbox row. Redis is not involved,
	// so a Redis outage can't fail this request or lose the job.
	err = h.store.Add(ctx, j)
	if errors.Is(err, job.ErrDuplicateKey) {
		// PostgreSQL's unique index decided: an earlier request with this
		// key won. Never "check first, then insert" in Go: two requests
		// would both pass the check (FAILURES.md, case 34).
		h.replayCreate(ctx, w, r, j)
		return
	}
	if err != nil {
		h.storeError(w, r, err)
		return
	}
	// Tell the relay there's something to send. Only after a successful
	// Add: a wake-up for a rolled-back job would find nothing, which is
	// harmless, but there's no reason to send one.
	if h.relay != nil {
		h.relay.Wake()
	}

	w.Header().Set("Location", "/api/v1/jobs/"+j.ID)
	writeJSON(w, http.StatusCreated, j)
}

// replayCreate answers a create whose Idempotency-Key was already used by
// the same user: the first job, unchanged, with 200 instead of 201 and
// Idempotent-Replayed: true. Nothing new is stored or queued.
func (h *handler) replayCreate(ctx context.Context, w http.ResponseWriter, r *http.Request, req *job.Job) {
	first, err := h.store.GetByIdempotencyKey(ctx, req.UserID, req.IdempotencyKey)
	if errors.Is(err, job.ErrNotFound) {
		// The first job was deleted between our INSERT failing and this read.
		writeError(w, http.StatusConflict, "the job for this Idempotency-Key was just deleted; try again")
		return
	}
	if err != nil {
		h.storeError(w, r, err)
		return
	}
	// Same key, different request: almost always a client bug (a key
	// reused for new work). Silently returning the old job would hide it.
	if first.Title != req.Title {
		writeError(w, http.StatusUnprocessableEntity, "this Idempotency-Key was already used with a different title")
		return
	}
	if !sameWork(first, req) {
		writeError(w, http.StatusUnprocessableEntity, "this Idempotency-Key was already used for a different job")
		return
	}

	w.Header().Set("Location", "/api/v1/jobs/"+first.ID)
	w.Header().Set(replayedHeader, "true")
	writeJSON(w, http.StatusOK, first)
}

type listJobsResponse struct {
	Jobs []*job.Job `json:"jobs"`
	// NextCursor is omitted on the last page.
	NextCursor string `json:"next_cursor,omitempty"`
}

func (h *handler) listJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	status := job.Status(q.Get("status"))
	if status != "" && !status.Valid() {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid status %q", status))
		return
	}

	limit, err := parseLimit(q.Get("limit"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	var after *job.Cursor
	if raw := q.Get("cursor"); raw != "" {
		c, err := decodeCursor(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		after = &c
	}

	ctx, cancel := dbContext(r)
	defer cancel()

	page, err := h.store.List(ctx, callerID(r), job.ListParams{Status: status, After: after, Limit: limit})
	if err != nil {
		h.storeError(w, r, err)
		return
	}

	for i, j := range page.Jobs {
		page.Jobs[i] = j.WithoutBody()
	}
	resp := listJobsResponse{Jobs: page.Jobs}
	if page.Next != nil {
		resp.NextCursor = encodeCursor(*page.Next)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *handler) getJob(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := dbContext(r)
	defer cancel()

	j, err := h.store.Get(ctx, callerID(r), r.PathValue("id"))
	if errors.Is(err, job.ErrNotFound) {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	if err != nil {
		h.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, j)
}

func (h *handler) deleteJob(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := dbContext(r)
	defer cancel()

	err := h.store.Delete(ctx, callerID(r), r.PathValue("id"))
	if errors.Is(err, job.ErrNotFound) {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	if err != nil {
		h.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// retryJob re-runs one of the caller's dead jobs: attempts back to 0,
// status pending, and through the outbox to the queue again.
func (h *handler) retryJob(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := dbContext(r)
	defer cancel()

	j, err := h.store.Rerun(ctx, callerID(r), r.PathValue("id"))
	switch {
	case errors.Is(err, job.ErrNotFound):
		writeError(w, http.StatusNotFound, "job not found")
		return
	case errors.Is(err, job.ErrNotRerunnable):
		writeError(w, http.StatusConflict, "only a dead or failed job can be retried")
		return
	case err != nil:
		h.storeError(w, r, err)
		return
	}
	if h.relay != nil {
		h.relay.Wake()
	}
	writeJSON(w, http.StatusOK, j)
}
