# GoFlow

GoFlow is a job-processing platform written in Go. You submit background jobs, and GoFlow tracks them through their lifecycle (`pending`, `queued`, `processing`, then `completed`, or `retrying` and finally `dead` when a job keeps failing).

I'm building it to learn production Go: the standard library first, then HTTP, PostgreSQL, Redis queues, concurrent workers, observability, Docker and CI/CD.

## Status

- **Phase 1 (done):** command-line tool backed by a local JSON file
- **Phase 2 (done):** HTTP API with request IDs, structured logs, panic recovery and graceful shutdown
- **Phase 3 (done):** PostgreSQL storage with migrations, constraints and keyset pagination
- **Phase 4 (done):** accounts, login sessions, per-user jobs, `goflow login`, and a first deployment on Render and Neon ([DEPLOYMENT.md](DEPLOYMENT.md))
- **Phase 5 (done):** Redis job queue. A new job and an outbox row are saved in one transaction; with `GOFLOW_REDIS_URL` set, a background relay moves the ID to a Redis list and marks the job `queued`. A single worker (`cmd/worker`) takes IDs off the queue and runs jobs to `completed`; the work itself is a placeholder until real job types arrive. Deployed on Render since Phase 6.
- **Phase 6 (done):** a pool of concurrent workers (`GOFLOW_WORKERS`) with graceful shutdown. On Render, the API runs the pool itself against a free Key Value queue ([DEPLOYMENT.md](DEPLOYMENT.md)). Jobs are created, queued and completed end to end in production; the work is still a 5-second placeholder.
- **Phase 7 (done):** failed jobs retry with exponential backoff and jitter, up to 3 attempts, then become `dead`; permanent errors skip the retries. Each attempt has a 15-second limit. A dead job can be re-run with fresh attempts (`goflow job retry <id>`), and an `Idempotency-Key` header makes a repeated create return the first job instead of a second one.
- **Phase 8 (done):** live job status. Every status change is announced over Server-Sent Events (`GET /api/v1/events`) to the job's owner, opened with a 30-second single-use ticket. A dashboard at `/` logs in, lists your jobs and updates them live, and creates, retries and deletes jobs.
- **Phase 9 (done):** rate limits. Login is limited per email and per client address, password changes and stream tickets per account, with counters in Redis (in memory while Redis is down). On Render the client address comes from Cloudflare's `CF-Connecting-IP`, chosen by experiment ([DEPLOYMENT.md](DEPLOYMENT.md#finding-the-real-client-ip-task-37)).
- **Phase 10 (done):** observability. `GET /metrics` serves Prometheus metrics behind a token: requests by route pattern, jobs (status changes, attempt durations by outcome), the queue's sizes in Redis, live events, rate limits, and Go's own. They're read by hand for now, because a collector polling the free instance would keep it awake. The API also checks its own live-update path with a canary every 2 seconds: open streams and the dashboard's dot say `paused` within 10 seconds when job events stop reaching it, and `resumed` when they flow again. Passing health checks are no longer logged.
- **Phase 11 (done):** Docker. One image, built in two stages into a distroless static base and run as a non-root user, and a Compose stack (PostgreSQL, Valkey and the API) for development. Render builds and runs the same image (`runtime: docker` in `render.yaml`). An opt-in Compose profile adds Prometheus and Grafana with a GoFlow dashboard, for watching the metrics over time on your own machine.
- **Phase 12 (done):** distributed workers. A claimed job is held under a lease (a token valid for 30 s on PostgreSQL's clock, renewed every 10 s while the job runs), and only the current token can record a result. A reaper takes back jobs whose lease ran out. Any number of worker processes can share one database and one Redis; the Compose stack runs three worker containers from the API's image, and a SIGKILL test shows a killed worker's jobs coming back on another worker only after their leases run out ([DEVELOPMENT.md](DEVELOPMENT.md#crash-test-kill-a-worker-mid-job)). `./scripts/check.sh` refuses to run unless the PostgreSQL and Redis tests can run too, because a skipped test prints `ok`.
- **Phase 13 (done):** integration and load testing. Found first: the end-to-end tests that sometimes took 5.4 s were waiting for an HTTP connection the client never used ([FAILURES.md](FAILURES.md), case 48). Then: test servers' workers wait 1 s in Redis instead of the production 2 s, so stopping each one no longer waits out a 2 s take (case 49; `cmd/api` about 40 s → 32 s). The database tests now run in parallel, each on its own copy with 3 connections (case 50). Each end-to-end test now has its own database, Redis queue keys and events channel (case 51), and they run in parallel, except seven that measure time (case 52). `cmd/loadgen` and `scripts/loadtest.sh` measure jobs per second on the local stack with 1, 3 and 6 worker containers (DEVELOPMENT.md, Load testing). On the development laptop, with 2000-job runs, six workers finished about 720 jobs per second and fell behind the API; twelve kept up with it at about 900, so their own limit wasn't reached (DEVELOPMENT.md, Load testing). An earlier 500-job run had twelve slower than six; the longer runs didn't repeat that. `scripts/bench.sh` benchmarks one job's database writes (about 4.2 ms for a claim and completion on the laptop), one relay pass (20 ms for 100 rows), and the old Lock-versus-RLock question: with eight readers `Lock` is 4.3 times slower (DEVELOPMENT.md, Benchmarks).
- **Phase 14 (done):** CI/CD. GitHub Actions runs `./scripts/check.sh` with PostgreSQL and Valkey, and `govulncheck`, on every pull request and every push to `main` (DEVELOPMENT.md, CI). `main` accepts only pull requests that passed both, with no bypass, and Render deploys a commit only after CI passed on it (DEPLOYMENT.md, Deploys wait for CI).
- **Phase 15 (done):** webhook delivery. A `webhook` job POSTs a JSON body to an HTTPS URL, signed the [Standard Webhooks](https://www.standardwebhooks.com) way with the owner's signing secret, retried on timeouts, `408`, `429` and `5xx`, and buried on other answers. Every attempt is recorded, and shown by `goflow job attempts` and in the dashboard, which shows only the URL's host. Requests only reach public addresses on port 443 (`internal/egress`). Signing secrets are stored encrypted with a master key Render generates, and created from the CLI only. On 14 November 2026 the hosted API delivered its first webhook to `cmd/receiver` running on Render: `503` on purpose, then `200` one second later (DEPLOYMENT.md, Task 67).
- **Phase 16 (done):** production hardening. Neon's Free plan keeps 6 hours of history, so `scripts/backup.sh` makes an encrypted dump you keep yourself, and `scripts/restore-drill.sh` proves one restores. The first drill found that a Neon dump doesn't load into stock PostgreSQL (18 lines of a Neon-only column option); the drill now checks the whole dump before loading it, and restored production with every row, foreign key, index and CHECK accounted for. A Neon branch from a past moment was restored and compared too. A scheduled workflow asks the hosted `/readyz` every 6 hours, Dependabot alerts are on (no automatic PRs), and there's a [disaster recovery runbook](DEPLOYMENT.md#disaster-recovery-restoring-production-from-a-backup).
- **Phase 17 (done):** the relay and the reconciler no longer hold PostgreSQL row locks while they wait for Redis. The relay claims outbox rows with a token and a deadline, commits, sends, and finishes only its own rows; the reconciler reads without locks and never overwrites a newer state. Every send to Redis gets 2 s, and the deadline now really reaches the Redis call. The tests were written first and seen failing (FAILURES.md, case 66). Live on Render since 14 November 2026: migration 13 applied, and a job went through claim, send and a retry to `completed` (DEPLOYMENT.md, Task 72).
- **Phase 18 (done):** automated backups. A private repository, `goflow-backups`, backs up production every night at 02:41 UTC: dumped with a read-only role, restored in the runner and checked before anything else, encrypted with [age](https://age-encryption.org) to a public key (the private key is only in the password manager), and uploaded with an upload-only key to a Backblaze B2 bucket that refuses deletes for 35 days, even from the account owner. A heartbeat emails when a run fails or doesn't arrive. The first restore drill of a real backup found the first key's private half had never been saved; with a new key, a backup made by the workflow restored on the laptop with every row and constraint (DEPLOYMENT.md, Automated backups). A drill is due on the 1st of every month. A timed recovery drill (Task 81) restored the newest backup into a new Neon project with `scripts/recover.sh` and logged in on it locally: 20 min 20 s from the decision, under a minute of it machine work ([DEPLOYMENT.md](DEPLOYMENT.md#timed-recovery-drill-task-81)).
- **Phase 19 (done):** API keys for programs. A `gfk_` key with the `jobs:create` and/or `jobs:read` scope lets another program, such as a website's backend, create or read its owner's jobs; account routes stay closed to keys. Keys are hashed, last 30 to 365 days, need the password to make, and are limited to 60 creates a minute each and 120 per account ([API keys](#api-keys)). The dashboard has an API keys view that shows a new key exactly once (Task 87). A live test on Render (Task 88, `scripts/key-check.sh`) made a job with a real key, saw it refused everything else, revoked it and saw it refused at once ([DEPLOYMENT.md](DEPLOYMENT.md#api-keys-task-86)).

## Requirements

- Go 1.27 or newer
- Docker with Compose, for the development stack

## Build

```bash
git clone git@github.com:work-frame/goflow.git
cd goflow
go build -o bin/goflow ./cmd/goflow   # CLI
go build -o bin/api ./cmd/api         # HTTP API
go build -o bin/worker ./cmd/worker   # job worker
```

## HTTP API

### Run

```bash
./bin/api
```

Or the whole stack in containers, the API built from the [Dockerfile](Dockerfile) (development settings, registration open; see [DEVELOPMENT.md](DEVELOPMENT.md#the-development-stack)):

```bash
docker compose up -d --build   # PostgreSQL, Valkey and the API at http://localhost:8080
```

| Variable | Default | Meaning |
|---|---|---|
| `GOFLOW_DATABASE_URL` | none (required) | PostgreSQL URL. A database on another machine must use `sslmode=verify-full` (or `require`); the server refuses to start otherwise. Two exceptions: this machine, and a single-label private-network name such as Compose's `postgres`. |
| `GOFLOW_ADDR` | `:8080` | Address to listen on. Use `:0` for any free port. |
| `GOFLOW_BCRYPT_COST` | `12` | bcrypt cost for password hashes, 10 to 14. Each step doubles the time per hash. The server refuses to start outside this range. |
| `GOFLOW_REGISTRATION` | `closed` | `open` lets anyone create an account with `POST /api/v1/auth/register`; `closed` answers `403`. |
| `GOFLOW_METRICS_TOKEN` | none | Turns on `GET /metrics` and is the bearer token it requires; at least 32 characters (`openssl rand -base64 32`). Without it there is no `/metrics` route. A secret: never commit it. |
| `GOFLOW_CLIENT_IP_HEADER` | none | The header a trusted proxy puts the client's address in, for per-address rate limits: `CF-Connecting-IP` (Render, behind Cloudflare) or `True-Client-IP`. Empty: the connection's address. Never set it without such a proxy in front: then any header is whatever the client wants. `X-Forwarded-For` is refused, because its first entry is the client's own claim. |
| `GOFLOW_LOG_IP_HEADERS` | `off` | `on` adds a `client ip sources` log line per request: the connection's address and the `X-Forwarded-For`, `True-Client-IP`, `CF-Connecting-IP`, `X-Real-IP` and `Forwarded` headers, each capped at 200 characters. A diagnostic for finding out which one a host makes trustworthy ([DEPLOYMENT.md](DEPLOYMENT.md#finding-the-real-client-ip-task-37)); turn it off afterwards. |
| `PORT` | none | Port to listen on, as set by hosting platforms such as Render. Used only when `GOFLOW_ADDR` is not set. |
| `GOFLOW_REDIS_URL` | none (queue off) | Redis for the job queue, e.g. `redis://127.0.0.1:6379/0`. A Redis on another machine must use `rediss://` (TLS), except a single-label private-network name such as Render's `red-abc123`. Without it, new jobs stay `pending` in the outbox until a server with Redis starts. |
| `GOFLOW_WORKERS` | `0` | Job workers the API runs itself, 0 to 32. Needs `GOFLOW_REDIS_URL`. Any number of API instances and `cmd/worker` processes may run workers at once (leases). |

The server stops on `Ctrl+C` or `SIGTERM`, finishing in-flight requests first (up to 10 seconds).

### Endpoints

| Method | Path | Success | Errors |
|---|---|---|---|
| `GET` | `/healthz` | `200 {"status":"ok"}`: the process is alive | |
| `GET` | `/readyz` | `200`: the database answers within 2 s. Redis isn't checked: jobs wait in the outbox while it's down | `503` |
| `GET` | `/metrics` | `200`, Prometheus text format (needs `Authorization: Bearer <GOFLOW_METRICS_TOKEN>`) | `401`, `404` when no token is configured |
| `POST` | `/api/v1/auth/register` | `201` + user (`id`, `email`, `created_at`) | `400`, `409` email taken, `413`, `415` |
| `POST` | `/api/v1/auth/login` | `200 {"token","expires_at"}` | `400`, `401` invalid email or password, `429` too many attempts |
| `POST` | `/api/v1/auth/logout` | `204` (needs token) | `401` |
| `POST` | `/api/v1/auth/logout-all` | `200 {"sessions_ended":n}`, every device including this one (needs token) | `401` |
| `POST` | `/api/v1/auth/password` | `200 {"sessions_ended":n}`, ends your other sessions (needs token) | `400`, `401`, `403` wrong current password, `429` |
| `GET` | `/api/v1/auth/me` | `200` + user (needs token) | `401` |
| `POST` | `/api/v1/jobs` | `201` + job, `Location` header (needs token). With a repeated `Idempotency-Key`: `200` + the first job and `Idempotent-Replayed: true` | `400`, `401`, `413`, `415`, `422` key reused with a different title or for a different job |
| `GET` | `/api/v1/jobs` | `200 {"jobs":[...]}`, your jobs only (needs token) | `400` invalid `status` filter, `401` |
| `GET` | `/api/v1/jobs/{id}` | `200` + job (needs token) | `401`, `404` |
| `DELETE` | `/api/v1/jobs/{id}` | `204`, no body (needs token) | `401`, `404` |
| `GET` | `/api/v1/jobs/{id}/attempts` | `200 {"attempts":[...]}`: a webhook job's delivery attempts, oldest first (needs token) | `401`, `404` |
| `POST` | `/api/v1/webhook-secret` | `201 {"secret":"whsec_..."}`, shown once; after a rotation also `previous_valid_until` (needs token) | `401` |
| `POST` | `/api/v1/jobs/{id}/retry` | `200` + job, back to `pending` with 0 attempts (needs token) | `401`, `404`, `409` job isn't `dead` or `failed` |
| `POST` | `/api/v1/events/ticket` | `201 {"ticket","expires_in":30}`: opens one event stream, once, within 30 s (needs token) | `401`, `429`, `503` no Redis |
| `GET` | `/api/v1/events?ticket=…` | `200`, a Server-Sent Events stream of your jobs' changes (see below) | `401` missing, unknown, expired or used ticket, `503` no Redis |
| `POST` | `/api/v1/keys` | `201 {"key":{...},"secret":"gfk_..."}`: a new API key, the secret shown once (needs token and `password`) | `400`, `401`, `403` wrong password, `409` 10 active keys, `429` |
| `GET` | `/api/v1/keys` | `200 {"keys":[...]}`: every key you ever made, newest first, each `active`, `expired` or `revoked` (needs token) | `401` |
| `DELETE` | `/api/v1/keys/{id}` | `204`: the key stops working at once; revoking twice is fine (needs token) | `401`, `404` |
| `POST` | `/api/v1/keys/revoke-all` | `200 {"revoked":n}` (needs token) | `401` |

`GET /api/v1/jobs` returns jobs oldest first, one page at a time:

| Parameter | Default | Meaning |
|---|---|---|
| `status` | (all) | `pending`, `queued`, `processing`, `retrying`, `completed`, `dead`, or `failed` (jobs from before retries) |
| `limit` | 50 | Jobs per page, 1 to 200 |
| `cursor` | (start) | The `next_cursor` from the previous page. Treat it as opaque |

The response includes `next_cursor` until the last page, where it is omitted.

Every job belongs to the user who created it. Users only ever see their own jobs: someone else's job answers `404`, exactly like a job that doesn't exist.

### API keys

An API key lets another program, such as your website's backend, create or read your jobs without logging in. [`examples/contactform`](examples/contactform/README.md) is a small working example: a contact form whose backend turns each message into a signed webhook job with a `jobs:create` key that never reaches the browser. Make one with your session token (`gf` above) and your password again: asking for it means a stolen 24-hour session can't be turned into a key that lasts a year. The body goes through `<(...)`, so the password is in no command line (`gf` already uses standard input for the token):

```bash
read -s "PW?Password: " && echo
```

```bash
gf -X POST $API/keys -H 'Content-Type: application/json' \
  --data @<(P="$PW" jq -n '{name: "contact form", scopes: ["jobs:create"], expires_in_days: 90, password: env.P}')
unset PW
```

The answer holds `secret`, `gfk_` and 43 characters. It is shown this once; GoFlow keeps only its SHA-256. Lost it? Revoke the key and make another. The program then sends it like a token: `Authorization: Bearer gfk_...`.

| Rule | |
|---|---|
| Scopes | `jobs:create` (`POST /api/v1/jobs`) and `jobs:read` (list jobs, get one, its attempts). Pick one or both. Nothing else accepts a key: account routes, deleting, retrying, the webhook secret, the event stream and the key routes themselves need a logged-in person. A key without the route's scope gets `403` naming it; a key that doesn't work (unknown, expired, revoked) gets `401` |
| Whose jobs | The key's owner's, exactly like a session. Jobs made with a key say so in `api_key_id` |
| Lifetime | 30, 90 or 365 days. Revoking takes effect on the next request |
| How many | 10 active keys per account. Expired and revoked keys stay listed as history |
| Limits | 60 job creates a minute per key, and 120 a minute for all of an account's keys together. Making keys: 5 tries in 15 minutes |
| Owner reset | `goflow-admin reset-password` revokes every key too |

**Never put a key in a web page.** Anything sent to a browser can be read there, in the page source, the developer tools or the downloaded script. A contact form posts to your site's own backend; the backend reads the key from its own environment and calls GoFlow:

```text
browser ──form──► your backend (holds GOFLOW_API_KEY) ──POST /api/v1/jobs, Bearer gfk_...──► GoFlow
```

GoFlow sends no CORS headers, so a browser page couldn't call it with a key anyway; that is a side effect, not the protection.

### Job types

| `type` | What it does | Extra fields |
|---|---|---|
| `demo` (default) | Test behaviour picked by the title: `sleep:3s`, `fail`, `fail:permanent`, `flaky:2`, `hang` | none |
| `webhook` | POSTs `body` to `url`, signed (see Receiving webhooks); needs a signing secret first | `webhook.url`: `https://` on port 443, no username or password, no `#fragment`, at most 2,048 bytes, not `localhost` or a private, loopback or reserved IP address. `webhook.body`: any JSON value, at most 64 KiB |

Any job may set `max_attempts`, 1 to 10. The default is 3, and 8 for webhook jobs: the whole retry schedule (below).

```json
{"title": "order 1042 paid", "type": "webhook", "webhook": {"url": "https://example.com/hooks/goflow", "body": {"order": 1042}}, "max_attempts": 5}
```

`GET /api/v1/jobs/{id}` returns the webhook with its body. Lists and live events show the type and URL but leave the body out. With an `Idempotency-Key`, a second create must ask for the same work (title, type, URL, body and `max_attempts`) or it answers `422`; the body is compared as JSON, so spacing, key order and `1e2` versus `100` don't count as differences.

### Receiving webhooks

Create a signing secret once (`POST /api/v1/webhook-secret`, shown only in that response), give it to your receiver, then create webhook jobs. Each attempt is one `POST` with:

| Header | Value |
|---|---|
| `webhook-id` | the job's ID: the same on every attempt and re-run of that job |
| `webhook-timestamp` | when the attempt was signed, in Unix seconds |
| `webhook-signature` | `v1,<base64 HMAC-SHA256>` over `<webhook-id>.<webhook-timestamp>.<body>`, keyed with the secret's bytes; during a rotation, two of them separated by a space |

This is the [Standard Webhooks](https://www.standardwebhooks.com) format, so its libraries can verify it. A receiver should reject a stale timestamp and **remember the `webhook-id`s it has processed**, in the same transaction as the work: delivery is at least once, and an attempt whose `2xx` GoFlow never recorded (a crash, a timeout) is sent again.

| Receiver's answer | What GoFlow does |
|---|---|
| `2xx` | done: `completed` |
| `408`, `429`, `5xx`, a timeout (10 s for the whole request), a refused or reset connection | retries on the schedule below, up to `max_attempts`, then `dead` |
| `3xx` (never followed), other `4xx`, a private or reserved address, a bad certificate, no signing secret | `dead` at once |

**Retry schedule** (Task 91). After a failed attempt, a webhook job waits at least:

| After attempt | 1 | 2 | 3 | 4 | 5 | 6 | 7 and later |
|---|---|---|---|---|---|---|---|
| Wait | 5 s | 5 min | 30 min | 2 h | 5 h | 10 h | 10 h |

GoFlow adds a random 0 to 20% to each wait, never less, so deliveries that failed together don't all come back in the same second. With the default 8 attempts a webhook is tried for at least 27 h 35 min before it is `dead`; with 10, at least 47 h 35 min. A `dead` job can still be retried by hand (dashboard, `goflow job retry`, `POST /api/v1/jobs/{id}/retry`). Other job types keep their short backoff (1 to 2 s, doubling up to 5 minutes). On the free hosted setup a long wait can end up to about 6 hours late: see [DEPLOYMENT.md](DEPLOYMENT.md#limits-of-the-free-setup).

**`Retry-After`.** On a `429` or `503`, a receiver can ask for a longer wait with `Retry-After`, as a whole number of seconds or an HTTP date. GoFlow waits the longer of that and its own schedule, and never more than 24 hours for the header's sake: a receiver can slow GoFlow down, never speed it up. `0`, a date that has passed, or the header on any other status asks for no wait and is ignored; anything else (`-5`, `1.5`, `soon`, two headers) is malformed and ignored. The accepted value, after the 24-hour cap, is shown with the attempt as `retry_after_s` (and in the dashboard as `Retry-After: 120s`, or `24h` when capped).

`GET /api/v1/jobs/{id}/attempts` lists each attempt: when it started, how long it took, the status code, the outcome, a short error, and `retry_after_s` when the receiver asked for a wait. Bodies of answers are read up to 64 KiB and never stored.

[`cmd/receiver`](cmd/receiver/main.go) is a working receiver to read or copy: it checks the signature, then the timestamp (5 minutes either way), then whether it already processed that `webhook-id`, in that order. It keeps processed IDs in memory, which is fine for a demonstration and not for real work.

**Rotating your signing secret:** `POST /api/v1/webhook-secret` again. The previous secret keeps signing, next to the new one, for 24 hours (`previous_valid_until`), so your receiver can switch without missing a delivery. Which secrets sign is decided when each attempt is sent: a retry after those 24 hours carries only the new signature. Rotating twice within 24 hours drops the oldest at once.

### Examples

`read -s` asks for the password without showing it, so neither the password nor the token ends up in your shell history (in bash, use `read -s -p "Password: " PW`). Paste each block separately: a `read` pasted together with the next lines takes those lines as its answer.

```bash
API=http://localhost:8080/api/v1
read "EMAIL?Email: "
```

```bash
read -s "PW?Password: " && echo
```

Create an account (only while the server runs with `GOFLOW_REGISTRATION=open`):

```bash
E="$EMAIL" P="$PW" jq -n '{email:env.E,password:env.P}' \
  | curl -s -X POST $API/auth/register -H 'Content-Type: application/json' -d @-
```

Log in once and keep the token in an environment variable:

```bash
# jq reads the password from its environment (env.P). Passed as an argument
# (--arg p "$PW") it would show in the process list while jq runs.
export GOFLOW_TOKEN=$(E="$EMAIL" P="$PW" jq -n '{email:env.E,password:env.P}' \
  | curl -s -X POST $API/auth/login -H 'Content-Type: application/json' -d @- | jq -r .token)
unset PW

# gf sends the token on stdin (-H @-), so it never appears in the process list.
gf() { printf 'Authorization: Bearer %s\n' "$GOFLOW_TOKEN" | curl -s -H @- "$@"; }
gf -X POST $API/jobs -H 'Content-Type: application/json' -d '{"title":"send welcome email"}'
gf $API/jobs
gf "$API/jobs?status=pending"
gf $API/jobs/<id>
gf -X DELETE $API/jobs/<id>
gf -X POST $API/jobs/<id>/retry   # re-run a dead job
# Safe to send twice: the second answer is the first job, not a new one.
K=$(uuidgen)
gf -X POST $API/jobs -H 'Content-Type: application/json' -H "Idempotency-Key: $K" -d '{"title":"send invoice 42"}'
gf -X POST $API/auth/logout     # ends the session at once
```

### Live updates

`GET /api/v1/events` streams your jobs' changes as [Server-Sent Events](https://html.spec.whatwg.org/multipage/server-sent-events.html): one JSON object per `data:` line.

| `type` | Fields | Meaning |
|---|---|---|
| `ready` | | The server is listening. Load your jobs now (`GET /api/v1/jobs`), not before, or you can miss a change |
| `changed` | `job` | A job was created or its status or attempts changed. Keep it only if its `version` is higher than the copy you have: events can arrive out of order |
| `deleted` | `id` | A job was deleted |
| `resync` | | Events may have been lost (the server's Redis connection came back). Load your jobs again |
| `paused` | | Events have stopped reaching the server. The stream stays open, but your list may go stale until `resumed`. Sent within 10 s of the break, and right after `ready` if the stream opens during one |
| `resumed` | | Events flow again. Those sent during the pause are gone: load your jobs again |

Lines starting with `:` are heartbeats, sent every 25 s; ignore them. A job can go from `pending` straight to `processing` without a `queued` event: a fast worker can claim it before the relay marks it queued. When the stream ends (a restart, or you fell more than 64 events behind), get a new ticket, reconnect, and load your jobs again after `ready`.

Browsers can't send an `Authorization` header with `EventSource`, so the stream takes a ticket in the URL instead of your token. A ticket works once, for 30 seconds, and only opens a stream, so a copy in a log or in your shell history is useless. To watch from a terminal (each block on its own):

```bash
T=$(gf -X POST $API/events/ticket | jq -r .ticket)
```

```bash
curl -N "$API/events?ticket=$T"
```

Then create a job in a second terminal and watch it go by. Ctrl+C ends the stream.

### Request rules

- `POST` bodies must be sent with `Content-Type: application/json`.
- The body must be a single JSON object, at most 1 MiB.
- Unknown fields are rejected, not ignored.
- `title` is required, at most 200 characters.
- `Idempotency-Key` (optional, on `POST /api/v1/jobs`) is 1 to 255 visible ASCII characters, sent once; a UUID works. Use a new key for each new job and the same key when you send the same request again after a timeout. A key belongs to your account and lasts as long as the job it created: after you delete that job, the key can create a new one.
- `email` is required and stored lowercased, so `Dan@x.com` and `dan@x.com` are one account.
- `password` must be at least 12 characters and at most 72 bytes. It is stored only as a bcrypt hash and never returned.
- Send the login token as `Authorization: Bearer <token>`. It lasts 24 hours, and logout ends it immediately. The server stores only its SHA-256 hash.
- `POST /api/v1/auth/password` takes `{"current_password": "...", "new_password": "..."}`. It keeps the session that made the change and ends all others. `logout-all` ends every session, this one included. The API deletes expired sessions every hour.

### Rate limits

| What | Limit | Counted per |
|---|---|---|
| `POST /api/v1/auth/login` | 30 per 15 minutes | client address (an IPv6 address counts as its whole /64 network) |
| `POST /api/v1/auth/login` | 10 per 15 minutes | email, after trimming and lowercasing, registered or not |
| `POST /api/v1/auth/password` | 5 per 15 minutes | account |
| `POST /api/v1/events/ticket` | 30 per 5 minutes | account |
| `POST /api/v1/jobs` with an API key | 60 per minute | key |
| `POST /api/v1/jobs` with an API key | 120 per minute | account, all its keys together |
| `POST /api/v1/keys` | 5 per 15 minutes | account |

Every attempt counts, successful or not. Past a limit the answer is `429 {"error":"too many attempts; try again in N seconds"}` with a `Retry-After: N` header, until the window that started with the first counted attempt ends. Nothing is locked: the limit clears by itself.

### Errors

Every error response is JSON:

```json
{"error": "job not found"}
```

Unexpected server errors return `500 {"error":"internal error"}`. The details are logged server-side, never sent to the client.

### Request IDs

Every response carries an `X-Request-ID` header, and the same ID appears in the server log line for that request. Send your own `X-Request-ID` (letters, digits, `-`, `_`, up to 64 characters) to trace a request through the logs. Anything else is replaced with a generated ID.

## Dashboard

Open the API's address in a browser: `http://localhost:8080/` locally, or https://goflow-api-hewh.onrender.com/ for the hosted one. Log in with the same email and password as `goflow login`; **Show** next to the password lets you check what you typed, and it's hidden again at every login attempt and at logout. The page:

- shows an overview of your jobs: the total, how many are waiting, processing, retrying, completed and dead or failed, and the success rate (completed ÷ completed + dead + failed, `—` until a job has finished). It counts the full list the page holds, so the numbers change the moment an event arrives;
- lists your jobs, newest first, 25 to a page, with a search (title or ID) and a status filter, and updates them as they change;
- shows two health signals in the top bar: **API** (`GET /readyz`: the API and its database answer, checked every 30 s) and the live dot, which says `live` while updates flow;
- opens a job's details in a drawer (full-screen on a phone) when you click its row or its title: Overview (ID with a copy button, type, status, a webhook's host), Execution (attempts, next attempt, created and updated with how long ago), Attempt history (each webhook delivery's outcome, HTTP status, duration and error; other jobs say they have none) and Actions;
- copies a job's full ID from the table's ID column, saying "Copied" (or "Copy failed", if the browser refuses);
- creates a job, with an optional max attempts from 1 to 10 (left empty, the server's default of 3), each click with its own `Idempotency-Key`; retries a dead one; and deletes one after asking;
- keeps working through restarts: when the connection drops it says so, reconnects with a new ticket and reloads the list;
- has a second view, **API keys** (the link in the top bar, or `#keys` in the address): every key you ever made, newest first, with its status (active, expired or revoked), scopes, hint, when it was last used and when it expires. **New key** asks for a name, the scopes, a lifetime and your password, then shows the key once, with a Copy button: only **I've saved it** closes that window, and closing it wipes the key from the page. Revoking asks first and names the key. A job made with a key says so in its drawer, under **Created by**.

It is dark only, checked for WCAG AA contrast by `TestColorsMeetWCAGAA`, and stops its animations for anyone whose system asks for reduced motion.

The session token stays in the tab's `sessionStorage`: a refresh keeps you logged in, closing the tab forgets it. **Log out** also ends the session on the server. The page is three files embedded in the API binary ([`internal/web`](internal/web)); there is no build step.

## CLI

The CLI is a client for the HTTP API, so the API must be running, locally or hosted (`export GOFLOW_API_URL=https://goflow-api-hewh.onrender.com`).

```bash
goflow login                             # asks for email and password (the password isn't shown)
goflow job create send welcome email     # prints the new job's ID
goflow job list                          # every job, oldest first, with TRIES (attempts/max)
goflow job list --status pending         # filter by status
goflow job get <id>                      # one job as JSON
goflow job delete <id>                   # remove a job
goflow job retry <id>                    # re-run a dead job with fresh attempts
goflow logout                            # ends the session on the server and deletes the saved login
```

Webhooks (options go before the title):

```bash
goflow webhook-secret                    # creates your signing secret, or replaces it; printed once
goflow job create --webhook https://example.com/hooks/goflow --body @order.json --max-attempts 5 order 1042 paid
goflow job attempts <id>                 # each delivery attempt: when, how long, status, outcome, error
```

`goflow webhook-secret` prints the secret alone on standard output and the warning on standard error, so `goflow webhook-secret > receiver-secret.txt` keeps it out of your terminal's scrollback. Nothing can print it again: the CLI doesn't save it, and the API has no way to return an existing secret. Run it again only to rotate: the old secret keeps signing for 24 hours.

`--body` takes a JSON value or `@file`. Prefer `@file`: text typed after `--body` stays in your shell history, and the CLI says so when you do it. The body is checked to be JSON, and a file to be at most 64 KiB, before anything is sent.

Until GoFlow has real job types, a job's title can pick a test behaviour, to watch retries and timeouts happen:

| Title | What the worker does |
|---|---|
| `sleep:3s` | works for 3 s (at most 1 minute), then succeeds |
| `fail` | fails every time: retried with backoff, then `dead` after 3 attempts |
| `fail:permanent` | fails with a permanent error: `dead` after 1 attempt |
| `flaky:2` | fails on attempts 1 and 2, succeeds on attempt 3 |
| `hang` | never finishes on its own: cancelled at the 15-second limit and retried |
| anything else | works for 5 s, then succeeds |

| Variable | Default | Meaning |
|---|---|---|
| `GOFLOW_API_URL` | `http://localhost:8080` | Where the API is running |
| `GOFLOW_TOKEN` | none | A session token to use instead of the saved login, for scripts and CI |

`goflow login` saves the session in `~/.config/goflow/credentials` (or `$XDG_CONFIG_HOME/goflow/credentials`) with mode `0600`, so only you can read it. The CLI refuses to use the file if other users can read it, and only sends the token to the API that issued it. In a script, pipe the email and password on two lines: `printf '%s\n%s\n' "$EMAIL" "$PASSWORD" | goflow login`.

Exit codes: `0` success, `1` failure (including an unreachable API), `2` incorrect usage. Each command gives up after 90 seconds, long enough for a free hosting plan to wake a sleeping server; Ctrl+C stops it sooner.

## Resetting a password (owner only)

There is no "forgot password" email yet: the hosted API can't send mail on Render's free plan, and registration is closed, so the only account is the owner's. Until that changes, the owner resets a password from their own machine, straight against the database:

```bash
go run ./cmd/goflow-admin reset-password
```

It asks for everything at prompts, so nothing lands in shell history: the database URL and the email (hidden), the new password twice (hidden), then `reset` to confirm. It applies the API's own password rules and bcrypt cost (`GOFLOW_BCRYPT_COST`, default 12), then changes the password and ends every session of that account in one transaction. It prints the account's creation date and how many sessions it ended, never the URL, the password or the hash. A remote database needs `sslmode=verify-full`, and the login must be allowed to write: the owner role, not the read-only backup role. `goflow-admin` is not in the container image. How to rehearse it on a Neon branch before touching production: [DEPLOYMENT.md](DEPLOYMENT.md#resetting-a-password-by-hand-task-78).

## Development

Run every check before committing:

```bash
./scripts/check.sh
```

It runs `gofmt`, `go vet` and `go test -race`, and stops at the first failure. It needs `GOFLOW_TEST_DATABASE_URL` and `GOFLOW_TEST_REDIS_URL`, and refuses to run without them, because the tests that use PostgreSQL and Redis would skip and still print `ok` ([DEVELOPMENT.md](DEVELOPMENT.md#checks)).

## Project layout

```text
cmd/goflow/            CLI entry point
cmd/api/               HTTP server: settings, startup, session cleanup, graceful shutdown
internal/api/          routes, handlers, middleware, JSON helpers
internal/auth/         users, password hashing, session tokens, API keys and their scopes
internal/cli/          CLI commands, login prompt, output
internal/client/       Go client for the HTTP API
internal/credentials/  the saved login file (~/.config/goflow/credentials)
internal/database/     PostgreSQL: connection, migrations, stores
internal/events/       live updates: publishing job changes, routing them to their owner, stream tickets
internal/web/          the dashboard: index.html, app.js and style.css, embedded, with their security headers
internal/job/          Job type, validation, pagination rules
internal/queue/        Redis list of job IDs waiting for a worker
internal/metrics/      Prometheus metrics and the token-protected /metrics handler
internal/ratelimit/    fixed-window rate limits, counted in Redis or, as a fallback, in memory
internal/relay/        background loop: outbox (PostgreSQL) to queue (Redis)
internal/worker/       pool of goroutines that take job IDs off the queue and run the jobs
internal/loadgen/      creates jobs, follows them to completion, and reports rate and percentiles
internal/urlcheck/     TLS rules for database and Redis URLs, shared by the API and the worker
internal/egress/       the HTTP client for user-chosen URLs: public addresses on port 443 only (SSRF protection)
internal/secrets/      AES-256-GCM encryption of stored secrets under GOFLOW_SECRETS_KEY, with key rotation
internal/webhook/      webhook delivery: signing, one POST per attempt, outcomes, attempt records
cmd/worker/            worker entry point
cmd/loadgen/           load generator for the local stack (refuses any other API)
cmd/receiver/          example webhook receiver; runs on Render as goflow-receiver (Task 67)
examples/contactform/  example contact form: its backend makes webhook jobs with an API key (Task 89); not in the image
cmd/goflow-admin/      owner-only tools run on your own machine: reset-password (Task 78); not in the image
scripts/               development scripts, and the SQL compose's PostgreSQL runs once
Dockerfile             the container image: build stage, then distroless static
.dockerignore          what the image build may see (an allowlist)
compose.yaml           the development stack: PostgreSQL, Valkey, the API, three workers
compose.capacity.yaml  CPU and memory limits for the capacity test only (scripts/capacity.sh)
monitoring/            Prometheus and Grafana settings and the GoFlow dashboard (compose profile monitoring)
render.yaml            Render deployment (see DEPLOYMENT.md)
```

## Roadmap

1. CLI and Go fundamentals (done)
2. HTTP API (done)
3. PostgreSQL (done)
4. Authentication and first deployment (done)
5. Redis job queue (done)
6. Worker pool (done)
7. Retries, backoff, dead letter queue (done)
8. Live status updates and a dashboard (done: Server-Sent Events, not WebSocket)
9. Rate limiting (done)
10. Metrics and live-update health (done: Prometheus metrics behind a token, read by hand; the dashboard says `paused` when events stop flowing, not just when its connection drops ([how](ARCHITECTURE.md#delivery-health)))
11. Docker (done: one distroless image locally and on Render, a Compose stack, and opt-in Prometheus and Grafana)
12. Distributed workers (done: leases on PostgreSQL's clock, fenced results, three worker containers locally, and a SIGKILL test)
13. Integration and load testing (done: every test isolated and the slow ones found; `cmd/api` about 45 s → 26 s and the database tests 17 s → 5.5 s on the laptop; a load generator and benchmarks for the local stack)
14. CI/CD (done: GitHub Actions runs the full check and govulncheck on every pull request and push to `main`; `main` is protected with no bypass; Render deploys only after CI passes on the commit)
15. Webhook delivery (done: signed, retried, recorded, SSRF-safe deliveries with encrypted signing secrets, and a live delivery to an example receiver on Render)
16. Production hardening (done: encrypted backups beyond Neon's 6 hours, restore drills with real results, a disaster recovery runbook, an uptime check, Dependabot alerts)
17. No locks held across a network call (done: the relay's outbox claims, the reconciler, Redis deadlines that reach the call; tests written red first)
18. Automated backups (done: nightly, verified before upload, age encryption to a public key, a read-only database role, an upload-only key, B2 storage locked for 35 days, a heartbeat, a real backup restored with the real key)
19. API keys for programs (done: scoped, hashed keys with limits, Task 86; the dashboard's keys view, Task 87; a live test on Render, Task 88)

See [FAILURES.md](FAILURES.md) for what breaks when each safeguard is removed, with real output, and [DEPLOYMENT.md](DEPLOYMENT.md) for how the hosted API is set up.
