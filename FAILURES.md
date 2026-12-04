# Failures

Every safeguard in GoFlow exists because removing it breaks something. This file records, for each one: what it protects, the change that removes it, what catches the problem, and the output observed when it was removed on purpose.

Each case was reproduced on a real machine (Arch Linux, Go 1.27, PostgreSQL 17) during development. To reproduce one, commit your work first, apply the change, run the command, then restore with `git checkout -- <file>`.

---

## 1. Titles are measured in characters, not bytes

- **Safeguard:** `job.New` uses `utf8.RuneCountInString(title)` for the 200-character limit.
- **Removed:** `len(title)`, which counts bytes.
- **Caught by:** `TestNew/200_multi-byte_characters`
- **Observed:**
  ```text
  --- FAIL: TestNew/200_multi-byte_characters
      error = job: title exceeds 200 characters, want <nil>
  ```
- **Why:** `"é"` is 2 bytes in UTF-8, so 200 of them measure 400 with `len`. Users writing in French, Yoruba with tone marks, or with emoji would be rejected well before 200 characters.

## 2. An empty job list is `[]`, never `null`

- **Safeguard:** `List` builds its result with `make([]*Job, 0, n)`.
- **Removed:** `var out []*Job` (a nil slice).
- **Caught by:** `TestMemoryStoreListEmptyIsNotNil`
- **Observed:**
  ```text
  List() returned nil, want empty slice
  ```
- **Why:** `encoding/json` encodes a nil slice as `null`. A client calling `jobs.map(...)` on an empty list would crash. Only the empty case fails: `append` works on nil slices, so every non-empty test still passed.

## 3. A missing data file means "no jobs yet"

- **Safeguard:** `Load` treats `errors.Is(err, fs.ErrNotExist)` as an empty store.
- **Removed:** the three-line `fs.ErrNotExist` check.
- **Caught by:** `TestLoadMissingFileReturnsEmptyStore`
- **Observed:**
  ```text
  Load: job: read /tmp/.../does-not-exist.json: open /tmp/.../does-not-exist.json: no such file or directory
  ```
- **Why:** on a fresh install, the very first `goflow job list` would fail because no jobs had been saved yet.
- **Note:** this break was accidentally committed and merged (PR #3). `main` stopped compiling until PR #4 restored the check. Lesson: commit exactly what was tested.

## 4. Unknown JSON fields are rejected

- **Safeguard:** `decodeJSON` calls `dec.DisallowUnknownFields()`.
- **Removed:** that line.
- **Caught by:** `TestCreateJobRequestValidation/unknown_field`
- **Observed:**
  ```text
  status = 201, want 400
  ```
- **Why:** `{"title":"x","priority":5}` was accepted and `priority` silently dropped. The client believed it had set a priority.

## 5. Shutdown waits for in-flight requests

- **Safeguard:** `srv.Shutdown(ctx)` with a 10-second limit.
- **Removed:** `srv.Close()`.
- **Caught by:** no automated test yet. Reproduced manually with a temporary 5-second `/slow` endpoint and `SIGINT` sent 1 second into the request.
- **Observed:**

  | | `Shutdown` | `Close` |
  |---|---|---|
  | Gap between signal and stop | 4.2 s | 0 ms |
  | Client result | `200 {"status":"finally"}`, `Connection: close` | `curl: (52) Empty reply from server` |

- **Why:** every deploy sends `SIGTERM`. With `Close`, every request in progress at that moment fails.

## 6. The in-memory store is locked

- **Safeguard:** `MemoryStore` guards its map with `sync.RWMutex`.
- **Removed:** the lock (the store as originally written in Task 2).
- **Caught by:** `TestMemoryStoreConcurrentAccess`, `TestConcurrentRequests`
- **Observed** without the race detector, the process crashed:
  ```text
  fatal error: concurrent map writes
  ... (*MemoryStore).Add ... store.go:35
  fatal error: concurrent map iteration and map write
  ... (*MemoryStore).List ... store.go:51
  ```
  With `-race`:
  ```text
  WARNING: DATA RACE
  Read at ... by goroutine 57:  (*MemoryStore).Add() store.go:32
  Previous write at ... by goroutine 43:  (*MemoryStore).Add() store.go:35
  ```
- **Why:** `net/http` runs every request in its own goroutine. Line 32 is the duplicate-ID check and line 35 the write: a check-then-act race. A `fatal error` can't be recovered, so one bad moment takes the whole server down.

## 7. Writers take the exclusive lock

- **Safeguard:** `Add` and `Delete` use `Lock`. `Get` and `List` use `RLock`.
- **Removed:** `RLock` in `Add`.
- **Caught by:** `TestMemoryStoreConcurrentAccess` with `-race`
- **Observed:** the same race as case 6, at the same two lines.
- **Why:** `RLock` allows many holders at once. It promises that every holder only reads.

## 8. A request that is never cancelled never ends

- **Safeguard:** the end-to-end test calls `cancel()` before waiting for the server to stop.
- **Removed:** that `cancel()` call.
- **Caught by:** `TestServerEndToEnd`, through its 15-second guard
- **Observed:**
  ```text
  --- FAIL: TestServerEndToEnd (15.01s)
      server did not shut down within 15s
  ```
- **Why:** `run` waits for its context to be cancelled. Without the `time.After` guard, the test would have hung until `go test`'s 10-minute default timeout.

## 9. The PostgreSQL driver must be imported

- **Safeguard:** `import _ "github.com/jackc/pgx/v5/stdlib"` in `internal/database`.
- **Removed:** that import.
- **Caught by:** `TestOpenConnectsAndConfiguresPool`, **not** the compiler
- **Observed:**
  ```text
  BUILD STILL WORKS
  Open: database: open: sql: unknown driver "pgx" (forgotten import?)
  ```
- **Why:** `sql.Open("pgx", ...)` looks the driver up by name at runtime. The blank import registers that name. To the compiler, `"pgx"` is only a string.

## 10. Migrations hold an advisory lock

- **Safeguard:** each migration runs in a transaction holding `pg_advisory_xact_lock`.
- **Removed:** the lock (replaced with `SELECT $1::bigint`).
- **Caught by:** `TestMigrateConcurrently` (5 concurrent callers), failing 5 out of 5 runs
- **Observed:**
  ```text
  apply migration 0001_create_jobs.sql: ERROR: duplicate key value violates unique constraint "pg_type_typname_nsp_index" (SQLSTATE 23505)
  apply migration 0001_create_jobs.sql: ERROR: relation "jobs" already exists (SQLSTATE 42P07)
  ```
- **Why:** every caller saw "migration 1 not applied" and ran `CREATE TABLE jobs`. That's the same check-then-act race as case 6, now across database connections, where a Go mutex can't help. PostgreSQL's own catalog prevented duplicate tables, but only by failing 4 of the 5 callers.

## 11. Timestamps are truncated to microseconds

- **Safeguard:** `job.New` uses `time.Now().UTC().Truncate(time.Microsecond)`.
- **Removed:** the `Truncate` call.
- **Caught by:** `TestJobStoreAddAndGetRoundTrip` and `TestNewTruncatesToMicroseconds`
- **Observed:**
  ```text
  timestamps changed on round trip:
   got  2026-10-24 15:45:28.598097 +0000 UTC
   want 2026-10-24 15:45:28.598097452 +0000 UTC

  CreatedAt has 62 leftover nanoseconds, want 0
  ```
- **Why:** Go keeps nanoseconds and PostgreSQL keeps microseconds, so a stored job no longer equaled itself. PostgreSQL also rounds the extra digits, which can push a time later. Truncating once in Go leaves nothing to round.

## 12. The request ID travels in the context

- **Safeguard:** `withRequestID` passes `r.WithContext(ctx)` to the next handler.
- **Removed:** passing the original `r`.
- **Caught by:** `TestLogRequestsWritesOneLinePerRequest`. All `TestRequestID...` tests still passed.
- **Observed:**
  ```text
  --- FAIL: TestLogRequestsWritesOneLinePerRequest
      log line missing "request_id":"test-id"
      log: {"level":"INFO","msg":"request","request_id":"","method":"GET","path":"/nope","status":404,...}
  ```
- **Why:** the response header is written straight to `w`, so the client still received an ID. The log reads the ID from the request's context, and `context.WithValue` returns a new context that only the new request carries. A user would report an ID that appears nowhere in the logs.

## 13. Storage calls inherit the request's context

- **Safeguard:** `dbContext` derives the storage context from `r.Context()` with a 3-second timeout.
- **Removed:** `context.WithTimeout(context.Background(), dbTimeout)`.
- **Caught by:** `TestStoreReceivesRequestContextWithDeadline`. Its deadline check still passed.
- **Observed:**
  ```text
  --- FAIL: TestStoreReceivesRequestContextWithDeadline
      after the client disconnected, store ctx.Err() = <nil>, want context.Canceled
  ```
- **Why:** every request still succeeded and the 3-second limit still applied, but a client that disconnected no longer cancelled its query. Slow queries would keep running and holding pool connections for responses nobody reads.

## 14. The template database is closed before it's copied

- **Safeguard:** `createTemplate` calls `tpl.Close()` after migrating the template database.
- **Removed:** that call.
- **Caught by:** every test that uses `newMigratedTestDB`
- **Observed:**
  ```text
  --- FAIL: TestJobStoreAddAndGetRoundTrip (5.03s)
      create test database: ERROR: source database "goflow_tpl_053c99f0476b" is being accessed by other users (SQLSTATE 55006)
  ```
  Every affected test took 5 seconds to fail. The run took 36.6 s instead of about 2 s.
- **Why:** PostgreSQL won't copy a database that has open connections. It waits up to 5 seconds for them to close before failing. The template's pool kept idle connections open, so every copy waited the full 5 seconds and then failed. The leak first showed up as slowness, not as an error.

- **Template databases as a speed-up:** measured over 5 runs each, the template version averaged 1.76 s against 2.06 s, but the ranges overlapped almost completely. With one migration, `CREATE DATABASE` dominates, and every `CREATE DATABASE` already copies a template. Kept for when migrations grow, not for speed today.

## 15. Pages fetch one extra row

- **Safeguard:** `JobStore.List` queries `LIMIT limit + 1`. The extra row only proves that another page exists.
- **Removed:** `LIMIT limit`.
- **Caught by:** `TestJobStoreListPaginates`
- **Observed:**
  ```text
  pages = 1, want 3 (2 + 2 + 1)
  paged IDs = [1075f347... 4ef350e5...],
         want [1075f347... 4ef350e5... 6af9be0f... 16b09a43... 85274e9d...]
  ```
- **Why:** a full first page looked exactly like a last page, so no `next_cursor` was returned. Clients stopped after page 1 and three of five jobs were never shown, with no error anywhere.

- **Since Task 15:** the JSON file store was removed when the CLI became an API client. The lesson stands.

## 16. The CLI moves to the next page

- **Safeguard:** `runList` sets `cursor = next` after each page.
- **Removed:** that line.
- **Caught by:** `TestListShowsEveryPage`, but only because the test run had a time limit
- **Observed:**
  ```text
  panic: test timed out after 5s
          running tests:
                  TestListShowsEveryPage (5s)
  ```
- **Why:** the CLI asked for page 1 forever. Nothing failed: every request succeeded. Run with `go test -timeout 5s`, Go stopped it and named the stuck test. With the default 10-minute timeout, the same bug looks like a frozen terminal or a CI job that never finishes.

## 17. Passwords are hashed with a salted, slow hash

- **Safeguard:** `Hasher.Hash` uses `bcrypt.GenerateFromPassword`.
- **Removed:** an unsalted SHA-256 of the password (`sha256.Sum256`, hex-encoded).
- **Caught by:** `TestHashIsSalted`, `TestHashUsesCost` and `TestHashAndCompare`
- **Observed:**
  ```text
  --- FAIL: TestHashAndCompare (0.00s)
      password_test.go:46: Compare(right password) = auth: compare password: crypto/bcrypt: bcrypt hashes must start with '$', but hashedSecret started with '9', want nil
  --- FAIL: TestHashIsSalted (0.00s)
      password_test.go:63: two hashes of the same password are equal: no salt
  --- FAIL: TestHashUsesCost (0.00s)
      password_test.go:74: crypto/bcrypt: bcrypt hashes must start with '$', but hashedSecret started with 'f'
  ```
- **Why:** SHA-256 gives the same output for the same input on every machine. `echo -n "same password twice" | sha256sum` printed `f0f2b492...` twice. With a leaked users table, an attacker hashes millions of common passwords once and looks up every account. bcrypt stores a random salt inside each hash, so two users with the same password get different hashes. Its cost setting also makes every guess slow: measured with `go test -bench` on an i5-8265U, cost 12 took 446 ms per hash and cost 4 took 1.8 ms. SHA-256 has no cost to raise.

## 18. A taken email is told apart by the constraint name

- **Safeguard:** `UserStore.Create` returns `auth.ErrEmailTaken` only when the unique violation comes from `users_email_key`.
- **Removed:** the `pgErr.ConstraintName == usersEmailKey` check, so every `23505` became "email taken".
- **Caught by:** `TestUserStoreDuplicateIDIsNotEmailTaken`
- **Observed:**
  ```text
  --- FAIL: TestUserStoreDuplicateIDIsNotEmailTaken (0.18s)
      users_test.go:83: err = auth: email already registered, want a plain error: the email is free, the ID is not
  ```
- **Why:** the `users` table has two unique constraints, the primary key on `id` and `UNIQUE` on `email`, and both raise SQLSTATE `23505`. Without the name check, a duplicate ID reaches the client as `409 email is already registered` for an email nobody has used. Random 128-bit IDs practically never collide, so this would only appear through a bug, such as code that reuses an ID. The wrong message would then send the debugging in the wrong direction.

## 19. The bcrypt cost has a floor

- **Safeguard:** `loadConfig` refuses a `GOFLOW_BCRYPT_COST` below 10.
- **Removed:** the `cfg.BcryptCost < minBcryptCost ||` half of the range check, so only "above 14" was refused.
- **Caught by:** `TestLoadConfigRejectsBadSettings` (3 subtests)
- **Observed:**
  ```text
  --- FAIL: TestLoadConfigRejectsBadSettings/cost_below_10 (0.00s)
      config_test.go:69: loadConfig succeeded, want an error
  --- FAIL: TestLoadConfigRejectsBadSettings/bcrypt_minimum (0.00s)
      config_test.go:69: loadConfig succeeded, want an error
  --- FAIL: TestLoadConfigRejectsBadSettings/every_problem_reported (0.00s)
      config_test.go:73: error "GOFLOW_DATABASE_URL is required" does not mention "got 3"
  ```
- **Why:** without the floor, a test setting copied into production (`GOFLOW_BCRYPT_COST=4`) starts the server normally, and every password hashed from then on is about 240 times cheaper to crack: 1.8 ms per guess instead of 446 ms on the development laptop. Nothing looks wrong. Logins just get faster. The bad hashes also stay weak after the setting is fixed, until each user's password is hashed again.

## 20. Unknown emails take as long as wrong passwords

- **Safeguard:** when an email isn't registered, login still compares the password against a dummy bcrypt hash made at the server's cost.
- **Removed:** the `h.hasher.Compare(h.dummy.get(h.hasher), req.Password)` line.
- **Caught by:** `TestLoginTimingHidesUnknownEmails`
- **Observed:**
  ```text
  --- FAIL: TestLoginTimingHidesUnknownEmails (0.06s)
      login_test.go:189: unknown email took 45.552µs, wrong password 28.189995ms: the difference reveals which emails exist
  ```
- **Why:** the error message stayed identical, but the response time didn't. An unknown email answered in 46 µs, a registered one in 28 ms (cost 8 in the test; about half a second at cost 12). Anyone can time a list of emails with curl, learn who has an account, and then aim password guessing or phishing at exactly those people. Same message is not enough; same work is needed.

## 21. Every job query filters by owner

- **Safeguard:** `JobStore.Get` puts the caller's user ID in the WHERE clause: `WHERE id = $1 AND user_id = $2`.
- **Removed:** the owner filter, leaving `WHERE id = $1`.
- **Caught by:** `TestJobStoreKeepsUsersApart` and `TestServerEndToEnd`. The API handler tests still passed.
- **Observed:**
  ```text
  --- FAIL: TestJobStoreKeepsUsersApart
      jobs_test.go:135: bob reading alice's job: err = <nil>, want job.ErrNotFound
  --- FAIL: TestServerEndToEnd
      main_test.go:172: get as another user: status 200, body {"id":"…","title":"e2e job",…}
  ```
- **Why:** the route still required a session, so only signed-in users got through. But being signed in is authentication, not authorization: any signed-in user could read any job by its ID. This is number one on OWASP's API Security list, Broken Object Level Authorization. Random 128-bit IDs are hard to guess, but IDs leak through links, logs and screenshots, so they are not a lock. Because the owner check lives in the SQL, there is one place to get it right, and no handler can forget it.

## 22. A password change ends every other session

- **Safeguard:** the change-password handler calls `UserStore.ChangePassword`, which stores the new hash and deletes the user's other sessions in one transaction.
- **Removed:** the handler called the older `UpdatePasswordHash` instead. Both methods exist, so this compiles and looks reasonable.
- **Caught by:** `TestChangePassword` and `TestAccountSecurityEndToEnd`. The database tests still passed.
- **Observed:**
  ```text
  --- FAIL: TestChangePassword (0.01s)
      account_test.go:64: sessions_ended = 0, want 1 (the tablet)
      account_test.go:71: another session survived the password change: status 200
  --- FAIL: TestAccountSecurityEndToEnd (0.05s)
      session_test.go:106: tablet after password change: status 200, want 401
  ```
- **Why:** the password changed and the old one stopped working, so from the user's side everything looked fine. But people change a password because they think someone else got in, and that someone was still signed in on the "stolen tablet" with a valid session for up to 24 hours. A password change has to end the other sessions, or it only locks the front door while the intruder is already inside.

## 23. The CLI only sends a saved token to the API that issued it

- **Safeguard:** `credentials.File.TokenFor` returns the saved token only when `GOFLOW_API_URL` matches the API it came from.
- **Removed:** the `c.APIURL != apiURL` check, so only the expiry was checked.
- **Caught by:** `TestTokenFor`
- **Observed:**
  ```text
  --- FAIL: TestTokenFor
      credentials_test.go:150: the token was offered to a different API
  ```
- **Why:** `GOFLOW_API_URL` is just an environment variable. A shared script, a copied `.env` file or a typo can point it at another server, and the CLI would then send your session token to that server in the first request. Whoever runs it could act as you until the session expires. Remembering which API issued the token, and sending it nowhere else, keeps a wrong setting from turning into a stolen session.

## 24. A remote database needs TLS

- **Safeguard:** `loadConfig` refuses a `GOFLOW_DATABASE_URL` on another machine unless it asks for TLS (`sslmode=verify-full`, `verify-ca` or `require`).
- **Removed:** the `checkDatabaseTLS` call.
- **Caught by:** `TestLoadConfigRequiresTLSForRemoteDatabases`
- **Observed:**
  ```text
  --- FAIL: TestLoadConfigRequiresTLSForRemoteDatabases
      config_test.go:134: postgres://u:pw@db.example.com/db: err = <nil>, want ok = false
      config_test.go:134: postgres://u:pw@db.example.com/db?sslmode=disable: err = <nil>, want ok = false
      config_test.go:134: postgres://u:pw@db.example.com/db?sslmode=prefer: err = <nil>, want ok = false
      config_test.go:134: not a url: err = <nil>, want ok = false
  ```
- **Why:** without TLS, the database password and every row, including password hashes and session token hashes, cross the internet in plain text. `sslmode=prefer` looks safe but quietly falls back to plain text if TLS fails. Refusing to start is louder than a silent downgrade: a wrong URL is found at deploy time, not after the data has leaked.


## 25. Only a real queue goes into the interface

- **Safeguard:** `run` puts the queue into `api.Deps` only when there is one: `if q != nil { deps.Queue = q }`.
- **Removed:** `deps.Queue = q` on every start, so a server without `GOFLOW_REDIS_URL` stores a nil `*queue.Queue` in the `JobQueue` interface.
- **Caught by:** `TestServerEndToEnd` and `TestJobsSurviveRestart`, which run without Redis. `TestCreatedJobsReachTheQueue` still passed (it has Redis), and so did every `internal/api` test (they build `Deps` with a fake queue or none).
- **Observed:**
  ```text
  --- FAIL: TestServerEndToEnd (0.05s)
      main_test.go:177: readyz: status 500, body {"error":"internal error"}
  --- FAIL: TestJobsSurviveRestart (0.09s)
      main_test.go:210: create: status 500, body {"error":"internal error"}
  ```
- **Why:** an interface value holds a type and a value. A nil `*queue.Queue` stored in it is `(*queue.Queue, nil)`, which is not `== nil`, so the handler's `h.queue != nil` check passed and `PingContext` and `Enqueue` ran on a nil pointer. The panic was recovered into a `500`. Every server without Redis, including the hosted API on Render, would have failed every readiness check and every new job. Render checks `/healthz`, which doesn't touch the queue, so the deploy would still have shown **Live**.

## 26. The job and its outbox row share one transaction

- **Safeguard:** `JobStore.Add` inserts the job with `tx.ExecContext`, the same transaction as its `job_outbox` row.
- **Removed:** `s.db.ExecContext` for the job insert, so the job is committed on its own before the outbox insert runs.
- **Caught by:** `TestAddIsAllOrNothing`, and, differently, `TestJobStoreConcurrentAdds`.
- **Observed:**
  ```text
  --- FAIL: TestAddIsAllOrNothing (0.10s)
      outbox_test.go:76: Get after the failed Add: err = <nil>, want job.ErrNotFound: the job was saved without its outbox row

  go test -timeout 30s -run TestJobStoreConcurrentAdds ./internal/database/
  panic: test timed out after 30s
          running tests:
                  TestJobStoreConcurrentAdds (30s)
  ```
- **Why:** one word brought back two bugs. First, the dual write: with the outbox insert failing, the job was already committed and would never be queued. Second, a connection-pool deadlock: each `Add` held one pooled connection for its open transaction and asked the pool for a second one for the job insert. The pool has 10 connections; with enough concurrent `Add` calls, every connection is held by a transaction waiting for another, and nobody ever finishes. Inside a transaction, every statement has to go through `tx`. The concurrent test only finished because of `-timeout`.

## 27. A taken job ID moves, it isn't popped

- **Safeguard:** `queue.Take` uses `BLMOVE`, which moves the ID from `goflow:jobs:pending` to `goflow:jobs:processing` in one step. Only `Ack`, after the outcome is saved, removes it.
- **Removed:** `BRPOP` instead, which takes the ID out of Redis entirely.
- **Caught by:** `TestTakeKeepsTheIDUntilAck` and `TestRecoverPutsUnfinishedIDsFirst`. Every `internal/worker` test still passed: they use an in-memory queue.
- **Observed:**
  ```text
  --- FAIL: TestTakeKeepsTheIDUntilAck (0.01s)
      queue_test.go:128: processing list = [], want [older]: a taken ID must not exist only in memory
  --- FAIL: TestRecoverPutsUnfinishedIDsFirst (0.01s)
      queue_test.go:166: Recover = 0, <nil>; want 2, nil
  ```
- **Why:** with `BRPOP`, between taking an ID and finishing the job the ID exists only in the worker's memory. A crash, a deploy or Ctrl+C in that window loses it: the job stays `processing` in PostgreSQL forever and no list holds its ID, so nothing will ever run or retry it. It's the dual-write problem again, on the consumer side. Moving the ID keeps it in exactly one Redis list at every moment.

## 28. Only one worker can claim a job

- **Safeguard:** `WorkStore.Claim` changes a job to `processing` only from `pending` or `queued`: `WHERE id = $1 AND status IN ('pending', 'queued')`.
- **Removed:** `'processing'` added back to that list, as it was in Task 24, where it let a single worker resume a job after a crash.
- **Caught by:** `TestClaimRefusesAProcessingJob`, and `TestClaimHasExactlyOneWinner`, which releases two goroutines at the same moment against real PostgreSQL, 50 rounds.
- **Observed:**
  ```text
  --- FAIL: TestClaimRefusesAProcessingJob (0.11s)
      work_test.go:71: second Claim of a processing job = true, want false: the job would run twice
  --- FAIL: TestClaimHasExactlyOneWinner (0.25s)
      work_test.go:121: round 0: 2 goroutines won the claim, want exactly 1
  ```
- **Why:** with a pool, a duplicate ID (at-least-once delivery) can be taken by two workers at once. PostgreSQL locks the row for the first `UPDATE`; the second waits, then re-checks the `WHERE` clause against the committed row. If `processing` still matches, the second claim also wins, and the job runs twice at the same time. The race failed in the very first round. A Go mutex couldn't prevent this across processes; the condition in the `UPDATE` does. Resuming a crashed job now happens once, at startup (`ResetProcessing`), instead of in every claim.

## 29. SIGTERM stops new claims, not running jobs

- **Safeguard:** `Pool.Run` gives running jobs their own context, `context.WithCancel(context.WithoutCancel(ctx))`. `SIGTERM` cancels only `ctx`, which stops workers from taking new jobs; running jobs are cancelled only after `DrainTimeout`.
- **Removed:** jobs run under the stop context (`p.process(stop, ...)`), so `SIGTERM` reaches them directly.
- **Caught by:** `TestStopLetsTheActiveJobFinish` and `TestDrainTimeoutCancelsAndKeepsTheJob`.
- **Observed:**
  ```text
  --- FAIL: TestStopLetsTheActiveJobFinish (0.02s)
      worker_test.go:293: the active job's context was cancelled (context canceled): SIGTERM must not cancel running jobs
  --- FAIL: TestDrainTimeoutCancelsAndKeepsTheJob (0.00s)
      worker_test.go:320: Run returned after 68.307µs, before the 50ms drain timeout
  ```
- **Why:** every deploy sends `SIGTERM`. With one context, every running job would be cut off the moment a deploy started, even one a second from finishing, and then run again from the start after the restart: wasted work, and twice the side effects for anything not idempotent. The drain timeout never applied: `Run` returned 68 µs after the stop. Stopping new work and stopping current work are different decisions, so they need different contexts.

## 30. The relay doesn't poll while healthy

- **Safeguard:** the relay checks the outbox at start, when woken by a new job, and on a retry timer only after a failed pass (1 s, doubling to 5 minutes). While all is well it sets no timer, so it doesn't query the database between jobs.
- **Removed:** a timer in the healthy branch too, so the relay checks the outbox again after every pass, as the 30-second ticker of Task 23 did, only faster.
- **Caught by:** `TestRelayDoesNotPollWhileHealthy`, which counts outbox passes over 100 ms with nothing to do.
- **Observed:**
  ```text
  --- FAIL: TestRelayDoesNotPollWhileHealthy (0.10s)
      relay_test.go:189: relay made 84 passes with nothing to do, want 1 (the one at start)
  ```
- **Why:** every pass is a database query, and nothing else catches this: jobs still arrive, every other test passes, and the cost shows up only on the bill. Neon's free compute suspends after 5 idle minutes and has 100 compute-hours a month. Even Task 23's 30-second tick never lets it reach 5 idle minutes: at the smallest size that is about 180 compute-hours a month, so the database would be suspended for the rest of the month after about 2.5 weeks. Work that only matters after a failure belongs on a retry timer; work that covers lost data (the reconciler) can run hourly.

## 31. The API starts when Redis is down

- **Safeguard:** the API creates its Redis client with `queue.New`, which doesn't connect, and treats a failed startup ping as a warning (`queue not reachable yet`). The relay, the reconciler and the worker pool all retry on their own.
- **Removed:** returning the ping error from `run`, so the API exits when Redis doesn't answer at startup, as it did before Task 28.
- **Caught by:** `TestAPIStartsWhenRedisIsDown`, which starts the API with `GOFLOW_REDIS_URL` pointing at a port where nothing listens.
- **Observed:**
  ```text
  --- FAIL: TestAPIStartsWhenRedisIsDown (1.74s)
      queue_test.go:113: server failed to start: queue: ping: dial tcp 127.0.0.1:1: connect: connection refused
  ```
- **Why:** this is the failed Render deploy of 3 November, reproduced on a laptop. A Blueprint sync created the Key Value and redeployed the API at the same moment; the new API pinged Redis before it accepted connections and exited, so the deploy failed. Exiting protected nothing: job creation never needed Redis (the outbox), and every Redis user already retried. A dependency the program can work without shouldn't be able to stop it from starting. The database is different: without it the API can't serve anything, so it still exits.

## 32. A retry is recorded in PostgreSQL before Redis schedules it

- **Safeguard:** `Pool.retry` calls `Store.Retry` first (the job becomes `retrying` with `next_attempt_at` and `last_error`, committed), and only then `Queue.Schedule` (the ID goes into the delayed set). If the PostgreSQL write fails, nothing is scheduled and the ID stays in the processing list.
- **Removed:** `Queue.Schedule` called before `Store.Retry`.
- **Caught by:** `TestRetryIsRecordedBeforeItIsScheduled`, which records the order of the two calls and then makes the PostgreSQL write fail.
- **Observed:**
  ```text
  --- FAIL: TestRetryIsRecordedBeforeItIsScheduled (0.00s)
      worker_test.go:424: calls = [redis:schedule ok postgres:retry ok redis:schedule ok], want [postgres:retry ok redis:schedule ok]: PostgreSQL first, then Redis
  ```
- **Why:** the same two-systems problem as the dual write, now inside the worker. Scheduling first means that if the PostgreSQL write then fails, Redis holds a retry the source of truth never recorded: the job is still `processing` in PostgreSQL while its ID will come back from the delayed set. Recording first means the worst case is the reverse, a retry PostgreSQL knows about but Redis doesn't, and that one is safe: the reconciler finds `retrying` jobs that are overdue and sends them again. Write to the system of record first; let the other system be the one that can be repaired.

## 33. Every attempt has a deadline

- **Safeguard:** `Pool.runHandler` runs the handler under `context.WithTimeout(ctx, p.JobTimeout)` (15 s in production). When the deadline passes, the attempt fails with `timed out after 15s` and is retried like any other failure.
- **Removed:** the deadline. The handler ran with the pool's job context only, which ends at shutdown and never before.
- **Caught by:** `TestJobTimeoutRetriesAHangingJob`: one worker, a job that waits for its context, and a second job behind it.
- **Observed:**
  ```text
  --- FAIL: TestJobTimeoutRetriesAHangingJob (6.00s)
      worker_test.go:659: after 5s: stuck timed out and retrying, next completed
  ```
- **Why:** a handler waiting on something that never answers (a server that accepts the connection and then says nothing) holds its worker forever. On Render there are 2 workers, so 2 such jobs stop every other job: the test shows it with 1 worker, where `next` never ran. Nothing failed, so nothing was retried or logged, and the job stayed `processing` until the next restart. With the deadline, a hung job uses up its attempts and ends `dead`: live on Render, `hang` went `retrying` after 15 s each time and was `dead` 3/3 (DEPLOYMENT.md). A deadline only works if the handler passes `ctx` on: Go can't stop a goroutine from outside.

## 34. A reused Idempotency-Key returns the first job

- **Safeguard:** when `JobStore.Add` returns `job.ErrDuplicateKey`, `createJob` calls `replayCreate`: it reads the existing job with `GetByIdempotencyKey` and answers `200` with it and `Idempotent-Replayed: true`.
- **Removed:** that branch (`if false && errors.Is(err, job.ErrDuplicateKey)`), so the error went to `storeError` like any other.
- **Caught by:** `TestIdempotentCreateUnderConcurrency` (20 concurrent HTTP requests with one key, real PostgreSQL) and three handler tests.
- **Observed:**
  ```text
  --- FAIL: TestIdempotentCreateUnderConcurrency (0.07s)
      idempotency_test.go:65: request 0: status 500, want 201 or 200
      ...                                    (requests 1-7 and 9-19 the same)
      idempotency_test.go:68: request 8 got job "2ec2e1f9711c1d6bcb4e9001699f920f", request 0 got ""
      idempotency_test.go:72: 1 created, 0 replayed; want 1 and 19
  (which request wins, and the job ID, change every run)
  --- FAIL: TestCreateWithTheSameKeyReturnsTheFirstJob (0.00s)
      idempotency_test.go:35: repeated create: status 500, body {"error":"internal error"}
  ```
- **Why:** the data stayed correct even when broken: one job, because the unique index on `(user_id, idempotency_key)` refused the other 19 `INSERT`s. That is the half that must live in the database: a "look the key up first, insert if missing" check in Go lets concurrent requests all see "missing". The other half is the answer. A client sends the same key again exactly because it doesn't know what happened; a `500` tells it "something broke, try again", and a client that keeps trying gets `500` forever while its job runs. The loser of the race has to get the winner's job, the same answer as if it had been first.

## 35. An event reaches only the job's owner

- **Safeguard:** `Hub.Deliver(userID, msg)` hands a message only to `h.streams[userID]`, the open streams of the user in the event's envelope. The envelope's `user_id` comes from the job row as committed (`RETURNING`), never from a client.
- **Removed:** the lookup by owner. `Deliver` looped over every stream of every user.
- **Caught by:** `TestHubDeliversOnlyToTheOwner`, `TestListenRoutesMessagesToTheOwner`, and `TestLiveEventsEndToEnd` (two users, real PostgreSQL and Redis, workers in the API).
- **Observed:**
  ```text
  --- FAIL: TestHubDeliversOnlyToTheOwner (0.00s)
      hub_test.go:60: bob received "alice's job", want nothing
  --- FAIL: TestListenRoutesMessagesToTheOwner (0.00s)
      listen_test.go:58: bob received "{\"type\":\"deleted\",\"id\":\"j1\"}", want nothing
  --- FAIL: TestLiveEventsEndToEnd (2.09s)
      live_test.go:166: bob received alice's job: {"type":"changed","job":{"id":"911484f2d69e2e6d276cb2ab9d3be8dd","title":"live e2e","status":"pending",...}}
  ```
- **Why:** case 21 again, on a new path. Every job query filters by owner in SQL, so the REST API can't leak another user's job. Live updates bypass those queries: one Redis channel carries every user's events to every API instance, and the hub is the only place that can tell them apart. Without the lookup, anyone with an account opens a stream and watches every other user's job titles and statuses as they happen. The e2e test is what makes this hold end to end: it checks the routing with two real users, not just the hub in isolation.

## 36. Every change to a job raises its version

- **Safeguard:** every `UPDATE jobs` sets `version = version + 1` in the same statement (migration 0009). Live-update clients keep an event only if its `version` is higher than their copy's.
- **Removed:** `version = version + 1` from `Claim`'s `UPDATE` (the move to `processing`).
- **Caught by:** `TestEveryChangeRaisesTheVersion` (the whole lifecycle, step by step), `TestEveryJobUpdateBumpsTheVersion` (reads the package's source: every `UPDATE jobs` must raise the version), `TestReadsReturnTheVersion`, and `TestLiveEventsEndToEnd`.
- **Observed:**
  ```text
  --- FAIL: TestEveryChangeRaisesTheVersion (0.44s)
      version_test.go:73: after Claim: version 3, want 4
  --- FAIL: TestEveryJobUpdateBumpsTheVersion (0.00s)
      version_test.go:112: work.go: an UPDATE of jobs doesn't raise the version:
          UPDATE jobs SET status = 'processing', attempts = attempts + 1, next_attempt_at = NULL, ...
  --- FAIL: TestLiveEventsEndToEnd (2.16s)
      live_test.go:157: alice's view went pending → queued → completed
  ```
- **Why:** the end-to-end line is what a user would see. The `processing` event carried the same version as the event before it, so the client took it for a late copy and dropped it: the job seemed to jump from waiting to done. (Which events arrive changes from run to run: another run read `pending → completed`. `processing` is the one that's always lost.) Nothing crashed and the database was right, but the screen lied. A version only orders events if every change raises it, which is why one test reads the source: it fails for a statement written next year, not just the eight that exist today. Timestamps can't replace it: `now()` is when a transaction started, so the transaction that commits second can carry the earlier time.

## 37. Job titles are shown as text, never as HTML

- **Safeguard:** the dashboard builds every element with `createElement` and puts server text in with `textContent`, so a job title is only ever characters. The page is also served with `script-src 'self'`, which refuses inline code.
- **Removed:** the title cell set with `innerHTML: job.title` instead of `textContent`.
- **Caught by:** `TestScriptNeverTurnsTextIntoHTML`, which reads `app.js` and fails on `innerHTML`, `outerHTML`, `insertAdjacentHTML`, `document.write`, `eval` and `new Function`.
- **Observed:**
  ```text
  --- FAIL: TestScriptNeverTurnsTextIntoHTML (0.00s)
      web_test.go:108: app.js uses innerHTML
  ```
  Then in a headless Chromium, with the broken page and a job titled `<img src=x onerror=alert(1)>`:
  ```text
  img elements in table: 1
  error: Failed to load resource: the server responded with a status of 404 (Not Found)
  error: Executing inline event handler violates the following Content Security Policy directive 'script-src 'self''. ... The action has been blocked.
  ```
- **Why:** a job title is user input, and here it became markup: the browser created a real `<img>` and requested `/x` from our server. The attacker's code in `onerror` didn't run only because the second layer, the Content-Security-Policy, refused it. With `'unsafe-inline'` in the policy, it would have run with full access to `sessionStorage` and the 24-hour token. One layer failed and the other held; neither should be the only one. Escaping is the fix, the policy is the seatbelt. The test runs without a browser, so `check.sh` catches the mistake before anyone deploys it.

## 38. Logged header values are capped

- **Safeguard:** the `client ip sources` diagnostic (`GOFLOW_LOG_IP_HEADERS=on`) logs each forwarding header through `truncate(..., maxLoggedHeader)`: at most 200 bytes and a `...(cut)` marker.
- **Removed:** the cap. Each header value was logged in full.
- **Caught by:** `TestIPSourcesAreCapped`, which sends a 100,000-character `X-Forwarded-For`.
- **Observed:**
  ```text
  --- FAIL: TestIPSourcesAreCapped (0.00s)
      middleware_test.go:188: logged 100000 characters, want at most 208 and a ...(cut) marker
  ```
- **Why:** these headers come from the client, and Go's server accepts up to 1 MB of them per request. Without the cap, every request could write a megabyte of attacker-chosen text into the logs: a cheap way to fill a free plan's log storage and bury the lines that matter. Anything logged from a request needs a size limit, the same reason the request log never records query strings or bodies.

## 39. Unknown emails count against the login limit too

- **Safeguard:** `login` counts the per-email limit right after normalizing the email and **before** looking the user up, so a registered email and one nobody owns run into the limit at the same attempt with the same answer.
- **Removed:** the per-email check moved after a successful `GetByEmail`, so only registered emails were counted.
- **Caught by:** `TestUnknownEmailsAreLimitedLikeRealOnes`.
- **Observed:**
  ```text
  --- FAIL: TestUnknownEmailsAreLimitedLikeRealOnes (0.02s)
      limits_test.go:100: 11th attempt: registered 429 {"error":"too many attempts; try again in 900 seconds"}
          , unknown 401 {"error":"invalid email or password"}
          ; must be identical
  ```
- **Why:** the limit became an oracle. Send 11 wrong passwords for any email: `429` means someone has an account with it, `401` means nobody does. Task 17 made every login failure look and take the same time precisely so attackers can't list accounts (case 20); a limit counted in the wrong place undid that in eleven requests. The moved line still "worked": real accounts were protected, and every test about guessing passwords passed. Only a test comparing the two answers side by side notices.

## 40. Requests are counted by route, not by path

- **Safeguard:** `recordMetrics` labels each request with `r.Pattern`, the route the mux matched (`GET /api/v1/jobs/{id}`), and puts every request that matched nothing under `unmatched`.
- **Removed:** the label taken from `r.URL.Path`, the path as the client sent it.
- **Caught by:** `TestRequestsAreCountedByRoutePattern`.
- **Observed:**
  ```text
  --- FAIL: TestRequestsAreCountedByRoutePattern (0.01s)
      metrics_test.go:58: metrics lack goflow_http_requests_total{code="200",route="GET /api/v1/jobs/{id}"} 3
      metrics_test.go:58: metrics lack goflow_http_requests_total{code="404",route="unmatched"} 50
      ...
      metrics_test.go:63: metrics contain a path or ID: "69efb80df3c1ef797e858680bf1fc655"
      metrics_test.go:63: metrics contain a path or ID: "/random/"
      metrics_test.go:63: metrics contain a path or ID: "does-not-exist"
  ```
- **Why:** every distinct label value is a separate time series, kept in memory until the process restarts. With paths as labels, each job ID is a new series, and so is every URL anyone makes up: 50 made-up paths in the test were 50 series. An attacker needs no account to send a million different paths, and the server would hold a million counters and histograms. A hosted collector would refuse them past its series limit (about 10,000 on Grafana Cloud's free plan). The route pattern has a fixed number of values: one per route in the code, plus `unmatched`. Every label must come from a small, fixed set the code decides, never from the request.

## 41. An unreadable queue is reported as unknown, not empty

- **Safeguard:** the queue collector asks Redis for the list sizes when `/metrics` is read, and if Redis doesn't answer within a second it sends no `goflow_queue_jobs` lines at all.
- **Removed:** the early return. On an error the collector reported 0 for every list.
- **Caught by:** `TestQueueSizesAreMissingWhenRedisFails`.
- **Observed:**
  ```text
  --- FAIL: TestQueueSizesAreMissingWhenRedisFails (0.00s)
      goflow_test.go:76: queue sizes reported while Redis was down:
          goflow_queue_jobs{list="delayed"} 0
          goflow_queue_jobs{list="pending"} 0
          goflow_queue_jobs{list="processing"} 0
  ```
- **Why:** zero is a claim, "nothing is waiting", and during a Redis outage it's exactly the wrong one. Jobs are still being created and saved to the outbox; nothing reaches Redis. A graph or an alert on queue depth would show a calm, empty queue at the moment the system is stuck. A missing value shows up as a gap, which is what a monitoring system needs to say "no data" and alert on that instead. The same rule as the dashboard's dot in Phase 10's requirement: never report a healthy-looking state you haven't measured.

## 42. Only a canary that came back proves delivery

- **Safeguard:** `events.Watch` publishes a canary every 2 seconds and ignores whether `PUBLISH` succeeded. Only `Listen` receiving the hub's own canary through the subscription counts as "delivery works".
- **Removed:** that rule. A successful `PUBLISH` counted as a canary that came back.
- **Caught by:** `TestAPublishThatNeverArrivesIsAPause` and `TestOnlyTheHubsOwnCanariesCount`. The e2e test `TestLiveDeliveryPausesWhileRedisIsAway` still passed: with Redis unreachable, `PUBLISH` fails too, so the broken rule happened to give the right answer there.
- **Observed:**
  ```text
  --- FAIL: TestAPublishThatNeverArrivesIsAPause (1.00s)
      health_test.go:155: no pause within 1s: PUBLISH succeeded but no canary came back, and delivery still counts as working
  --- FAIL: TestOnlyTheHubsOwnCanariesCount (1.00s)
      health_test.go:178: no pause within 1s: only another hub's canaries came back, and delivery still counts as working
  ```
- **Why:** `PUBLISH` succeeding means Redis took the message. It says nothing about whether this API's subscription is alive: a half-open subscriber connection, or a subscription that never came back after a reconnect, still lets every `PUBLISH` succeed while no event reaches the hub. That's exactly the failure the check exists for, the dot saying `live` over a list that has stopped moving. Measure at the end of the path, where the result is used, not at the step you happen to control. It's also why the fakes break each half of the path on its own: a test that only cuts everything at once (like the e2e one) can't tell the right rule from a wrong one that agrees with it in that one case.

## 43. The image's binaries are static

- **Safeguard:** `ENV CGO_ENABLED=0` in the Dockerfile's build stage.
- **Removed:** that line, so Go builds with its default. The `golang` image has a C compiler, so the default is CGO on.
- **Caught by:** `TestImageIsStaticAndRunsAsNonroot`, which reads the Dockerfile (check.sh can't run Docker). The image itself still builds without complaint.
- **Observed:**
  ```text
  --- FAIL: TestImageIsStaticAndRunsAsNonroot (0.00s)
      image_test.go:57: Dockerfile builds without CGO_ENABLED=0: the binary would need a C library the final image doesn't have
  ```
  The same build outside Docker, and both binaries started in an empty root directory, the way distroless `static` has no C library:
  ```text
  $ file api-cgo api-static
  api-cgo:    ELF 64-bit LSB executable, x86-64, dynamically linked, interpreter /lib64/ld-linux-x86-64.so.2
  api-static: ELF 64-bit LSB executable, x86-64, statically linked
  $ chroot emptyroot /api-cgo
  chroot: failed to run command '/api-cgo': No such file or directory
  $ chroot emptyroot /api-static
  level=ERROR msg="invalid configuration" err="GOFLOW_DATABASE_URL is required"
  ```
  In the real image, `docker run` stops with `exec /usr/local/bin/api: no such file or directory`.
- **Why:** with CGO on, Go's DNS resolver and user lookup call the system C library, so the binary is linked against it and names a loader, `/lib64/ld-linux-x86-64.so.2`, that the kernel must start first. distroless `static` has neither. The kernel reports the missing loader as "no such file or directory", about a file that is plainly there, which sends people looking in the wrong place. The static binary started and got as far as its own settings check. Nothing failed at build time: the mistake shows up only when the container starts, which is why a test reads the Dockerfile.

## 44. Settings never enter the image

- **Safeguard:** the Dockerfile declares no `ARG` and sets no `GOFLOW_` variable with `ENV`. Settings reach the container when it starts.
- **Removed:** that rule, the convenient way. Two lines in the final stage turn a build argument into an image setting:
  ```dockerfile
  ARG GOFLOW_METRICS_TOKEN
  ENV GOFLOW_METRICS_TOKEN=$GOFLOW_METRICS_TOKEN
  ```
- **Caught by:** `TestImageHoldsNoSettingsOrSecrets`, which reads the Dockerfile. The image builds and runs fine either way.
- **Observed:**
  ```text
  --- FAIL: TestImageHoldsNoSettingsOrSecrets (0.00s)
      image_test.go:90: Dockerfile declares "ARG GOFLOW_METRICS_TOKEN": build arguments end up in the image's history
      image_test.go:93: Dockerfile sets "ENV GOFLOW_METRICS_TOKEN=$GOFLOW_METRICS_TOKEN": settings come from the environment at run time
  ```
  Built locally with a made-up value (`--build-arg GOFLOW_METRICS_TOKEN=a-fake-token-for-case-44`), `docker inspect --format '{{json .Config.Env}}'` lists it among the image's settings, where anyone who can pull the image can read it.
- **Why:** on Render this needs no `--build-arg`: Render passes every environment variable of the service to the build as a build argument. With these two lines, each deploy would copy the real metrics token into the image's configuration and history. Nothing would look wrong: the token would even work. An image is a file that gets copied, cached and shared; a secret in it is as good as published to everyone who ever gets a copy. Settings belong to the running container, not to the image.

## 45. Prometheus sends the token the API expects

- **Safeguard:** the development metrics token appears twice, in `compose.yaml` (the API's `GOFLOW_METRICS_TOKEN`) and in `monitoring/prometheus.yml` (what Prometheus sends), and a test keeps the two equal.
- **Removed:** the agreement. The token was changed in `prometheus.yml` only, as happens when one of two copies is edited.
- **Caught by:** `TestPrometheusUsesTheAPIsMetricsToken`, which reads both files.
- **Observed:**
  ```text
  --- FAIL: TestPrometheusUsesTheAPIsMetricsToken (0.00s)
      monitoring_test.go:61: Prometheus sends "local-development-metrics-token-renamed-here", the API expects "local-development-metrics-token-not-a-secret": every scrape would get 401
  ```
  With the stack running, Prometheus's target page (`http://localhost:9090/targets`) shows `goflow-api` as down with a 401 error, and every Grafana panel says "No data".
- **Why:** nothing else complains. Prometheus keeps running, Grafana keeps drawing empty graphs, and the API answers the wrong token with the same `401` it gives anyone. Empty graphs look like a quiet system. Two copies of one value drift apart; when a value must be in two files, a test that compares them is the cheapest guard.

## 46. Only the current lease can finish a job

- **Safeguard:** `Complete` changes a job only `WHERE lease_token = $token`: the token from the claim that is still the job's.
- **Removed:** that condition, in `Complete` only. Any token was accepted while the job was `processing`.
- **Caught by:** `TestAStaleHolderCanChangeNothing` (PostgreSQL) and `TestAFrozenWorkerCannotOverwriteItsReplacement` (two worker pools on real PostgreSQL and Redis).
- **Observed:**
  ```text
  --- FAIL: TestAStaleHolderCanChangeNothing (0.17s)
      lease_test.go:76: A's Complete = <nil>, want ErrLeaseLost
      lease_test.go:80: after A's attempts: status completed, want processing (B's)
  --- FAIL: TestAFrozenWorkerCannotOverwriteItsReplacement (6.40s)
      leases_test.go:209: A's late Complete = <nil>, want ErrLeaseLost: a worker whose lease ran out finished the job B is running
  ```
- **Why:** worker A froze, its lease ran out, the reaper took the job back and worker B claimed it. When A woke up, the job was `processing` again, which is all the old check looked at. So A marked it `completed` while B was still working: users saw a finished job that was in fact still running, and B's own result (a failure, maybe) then had nowhere to go. A status says what is happening to a job; only the token says *whose* attempt it is. The other three fenced writes (`Renew`, `Retry`, `Bury`) kept their check, and the tests for them still passed: each write needs its own guard.

## 47. A full check needs both test URLs

- **Safeguard:** `scripts/check.sh` exits before running anything when `GOFLOW_TEST_DATABASE_URL` or `GOFLOW_TEST_REDIS_URL` is unset or empty, and names the missing ones. `GOFLOW_QUICK_CHECK=1` runs anyway and ends with `QUICK CHECK PASSED`, never `ALL CHECKS PASSED`.
- **Removed:** the `exit 1` after the message, so the script warned and carried on.
- **Caught by:** `TestCheckRefusesToSkipTheDatabaseTests`, which runs `check.sh` with only the variables each case gives it and a `PATH` with nothing in it: past the URL check, the script stops at `gofmt`, so the test never runs the suite inside the suite.
- **Observed:**
  ```text
  --- FAIL: TestCheckRefusesToSkipTheDatabaseTests (0.01s)
      --- FAIL: TestCheckRefusesToSkipTheDatabaseTests/neither (0.00s)
          checkscript_test.go:50: exit code 127, want 1
          checkscript_test.go:53: check.sh started the checks without every URL:
              check.sh: not set: GOFLOW_TEST_DATABASE_URL GOFLOW_TEST_REDIS_URL
              The tests that need them would be skipped, and a skipped test looks like a pass.
              Set them (DEVELOPMENT.md, Environment), or run a quick check that skips them:
                GOFLOW_QUICK_CHECK=1 ./scripts/check.sh
              ==> gofmt
              scripts/check.sh: line 28: gofmt: command not found
  ```
  The same for the other four cases (no Redis, no PostgreSQL, an empty Redis URL, `GOFLOW_QUICK_CHECK=yes`).
- **Why:** a warning is a line in the middle of a long output that ends with `ALL CHECKS PASSED`. It is exactly what went wrong for months (see Environment incidents): every Redis test skipped, each package printed `ok`, and the check looked whole. A rule that only warns gets read once; a rule that stops gets obeyed. The quick check is still there, but it has to be asked for, and its last line says what it was.

## 48. Test clients close their idle connections before the server stops

- **Safeguard:** every end-to-end test in `cmd/api` gets its client from `testClient`, which has its own connection pool and closes its idle connections when the test ends, before the server stops.
- **Removed:** the `t.Cleanup(c.CloseIdleConnections)` line in `testClient`.
- **Caught by:** `TestStoppingTheServerDoesNotWaitForSpareConnections`. It makes the client dial a connection it never uses, on purpose: request B is sent while A's response is still open, so the client dials a second connection, and the test slows that dial by 300 ms; A's body is then read, B takes A's connection, and the slow dial lands in the pool unused. Stopping the server must take under 2 s.
- **Observed:**
  ```text
  --- FAIL: TestStoppingTheServerDoesNotWaitForSpareConnections (5.65s)
      shutdown_test.go:80: stopping the server took 5.228s, want under 2s: it waited for a connection the client dialed and never used
  ```
  Nine runs with the line removed, nine failures (5.19 to 5.31 s); twenty runs with it, twenty passes.
- **Why:** when a response body is closed, its connection goes back to the client's pool a moment later. A request sent in that moment finds the pool empty and dials a new connection; one of the two then sits unused. The server has accepted it but never read a request on it, and `Server.Shutdown` treats such a connection as busy until it is 5 seconds old (net/http, Go issue 22682), checked with whole-second clocks and a polling interval of up to 500 ms: 5.2 to 5.4 s. That was the "session tests sometimes take 5.4 s" seen since Phase 5. Found in Task 51 with per-test times from `go test -json` (`TestSessionEndToEnd`: 12 slow runs in 60, all 5.31 to 5.38 s) and a goroutine dump taken during a slow run: `Server.Shutdown` waiting, one server connection still in `readRequest`, one idle client connection. Nothing was wrong with sessions. A timeout raised or lowered at random would have hidden it.
- **The first guard didn't guard.** The first version of the test waited for the race to happen by itself: twenty rounds of ordinary requests. In the sandbox the break-it failed it every time; on the development laptop the break-it **passed** (`ok 2.643s`). Same code, a faster or differently loaded machine, and the race never came up in twenty rounds. A test for a timing bug has to create the timing, not hope for it. The break-it on a second machine is what showed it.

## 49. Test servers' workers don't wait out the production take

- **Safeguard:** `testConfig` sets `TakeTimeout: testTakeTimeout` (1 s), and the API passes it to its worker pool; the pools `leases_test.go` builds by hand set it too. Production never sets it: `loadConfig` leaves it zero, the pool then uses `DefaultTakeTimeout` (2 s), and `TestLoadConfigDefaults` and `TestTakeWaitsThePoolsTakeTimeout` hold both to those values.
- **Removed:** `TakeTimeout: testTakeTimeout` in `testConfig`, so test servers' workers wait 2 s per take, as in production.
- **Caught by:** `TestTestServersDoNotWaitOutTheProductionTake`: a server with four idle workers, stopped 100 ms after it starts, must stop in under 1.5 s. It checks the test configuration, not a shutdown guarantee.
- **Observed:**
  ```text
  --- FAIL: TestTestServersDoNotWaitOutTheProductionTake (2.11s)
      shutdown_test.go:111: stopping a test server with idle workers took 1.989s, want under 1.5s: its workers waited out the rest of a 2s take
  ```
  Ten runs with the line removed: 1.98 to 1.99 s. Ten with it: 0.96 to 0.99 s. The workers start their first take at about the time the 100 ms wait ends, so stopping waits out nearly a whole take either way.
- **Why:** an idle worker waits in Redis's `BLMOVE` until its take timeout runs out, and go-redis doesn't interrupt that wait when the context is cancelled. In production that delays a deploy's shutdown by up to 2 s, which nobody notices, so it stays. A test server stops at the end of every test, and timing each one (Task 52) showed every server with workers spending about 2 s on that wait: some 15 s of `cmd/api`'s 40. With 1 s, `cmd/api` takes 32.3 to 32.8 s in the sandbox (39 to 42 s before).
- **Why not 100 ms:** that was the plan. go-redis rounds any blocking timeout under 1 s up to 1 s (its `formatSec`, v9.23.0) and logs a warning each time, so 100 ms behaved as 1 s, and a 1-second limit on the stop passed at 0.74 to 0.79 s: by luck. Redis itself accepts `BLMOVE ... 0.1`; sending that directly would have changed production Redis handling and run into the 2-second read deadline GoFlow sets, so it wasn't done.

## 50. A race test gets the connections its callers race on

- **Safeguard:** in `internal/database`, every test's database copy has 3 connections, and a test that waits for one fails. The tests whose callers are meant to overlap ask for one connection per caller with `withConns`: 20 for concurrent adds with one idempotency key, 10 for concurrent reruns, 5 for concurrent migrations. They stay sequential. The case 26 test queues 50 callers for production's 10 connections on purpose and says so with `expectConnWaits`.
- **Removed:** `withConns(f.db, n)` in `TestConcurrentAddsWithOneKeyHaveOneWinner`, so its 20 inserts shared the default 3 connections.
- **Caught by:** the check in `createTestDB`'s cleanup, which reads the pool's `WaitCount`.
- **Observed:**
  ```text
  --- FAIL: TestConcurrentAddsWithOneKeyHaveOneWinner (0.14s)
      testdb_test.go:157: this test waited 17 times (138ms in all) for one of its 3 database connections: it needs more at once. Give it enough with withConns, or its concurrent callers queue instead of racing
  ```
- **Why:** capping each copy at 3 connections is what lets 77 tests share PostgreSQL's 100 connections while they run in parallel. But a race test whose 20 callers queue for 3 connections runs them at most 3 at a time: it still passes, and it no longer tests what it says. The test never complains; only the pool's statistics show it. Before the change, a probe that capped every copy at 3 and printed each pool's `WaitCount` found 4 tests waiting: these three, and the case 26 test, which waits on purpose. Measured peaks while the package ran: 7 connections with 2 tests at a time, 16 with 8.
- **Measured on the development laptop (10 November 2026):** `go test -race -count=1 ./internal/database/` took 16.9, 17.2 and 16.9 s before the change, and 5.8, 5.4 and 5.4 s after (5.6 s inside `check.sh`): about three times faster. The break-it failed there with `waited 17 times (304ms in all)`.

## 51. Every test has its own database, queue keys and events channel

- **Safeguard:** in `cmd/api`, every test gets its own copy of a migrated template database (`testDatabaseURL`; `TestMain` builds the template), and `testConfig` names the test's Redis queue keys and events channel after that copy: `goflow:test:<database>:jobs:*` and `goflow:test:<database>:events`. The servers of one test share them, like the processes of one deployment; two tests never do. Production leaves the two new settings (`RedisKeyPrefix`, `EventsChannel`) empty and keeps `goflow:jobs:*` and `goflow:events`; `TestLoadConfigDefaults`, `TestDefaultKeysAreTheProductionNames` and `TestAnotherChannelMovesEventsSubscriptionAndCanaries` hold them there.
- **Removed:** the per-test prefix in `testConfig`: every test server used the queue keys `goflow:test:shared:jobs:*`, while each test kept its own events channel.
- **Caught by:** `TestTwoTestServersShareNoJobsAndNoEvents`: two servers side by side, five jobs each; every job must finish on its own server on the first attempt, and each server's events channel must carry its own jobs and none of the other's.
- **Observed:** five runs, five failures:
  ```text
  isolation_test.go:116: server A's job 8e573a7b42e5de70ebd56175835071c0 still queued after 10s: the other server's workers took its ID from a shared queue
  ```
  The job never ran anywhere. Server B's worker took its ID, found no such job in B's database, treated it as finished elsewhere and acknowledged it: the ID was gone from Redis, and the job stayed `queued` in A's database.
- **The channel on its own:** with the prefixes kept apart and one events channel for both servers instead, the queue part passed and the events part failed: `server A's job b0cf6ec2... appeared 4 times on the other server's events channel`. Keys and Pub/Sub channels are separate namespaces in Redis; a key prefix doesn't move a channel, so each is set, and checked, on its own.
- **Why it matters now:** until this task, the tests in `cmd/api` all shared the `goflow_test` database and the production key names, and ran one at a time, so nothing crossed. Run two at once (Task 55) and each server's relay, workers and lease reaper would act on the other test's jobs.

## 52. Timing tests run alone

- **Safeguard:** in `cmd/api`, every test starts with `parallelTest(t)` or `sequentialTest(t)`. The seven in `timingTests` (two shutdown limits, the 300 ms lease race, the two Redis-outage delivery tests, shutdown with open streams, and the several-processes test whose servers must start inside 600 ms jobs) use `sequentialTest`, which fails the test if any parallel test started or was still running while it ran. `TestExactlyTheTimingTestsRunAlone` reads the package's source and checks that exactly those seven start with `sequentialTest` and every other test with `parallelTest`.
- **Removed:** nothing taken away: `t.Parallel()` added right after `sequentialTest(t)` in `TestShortRedisDropIsOnlyAResync`, so the test keeps its mark, passes the source check, and runs with the parallel tests.
- **Caught by:** `sequentialTest`'s cleanup. The test's own checks passed every time; only the overlap check failed:
  ```text
  --- FAIL: TestShortRedisDropIsOnlyAResync (2.18s)
      parallel_test.go:56: TestShortRedisDropIsOnlyAResync ran alongside parallel tests (38 started while it ran, 0 still running at its end): its timing can't be trusted
  ```
  Three runs, three failures, and no other test failed.
- **Why:** a test that asserts "under 1.5 s" or "paused within 1 s" measures the machine as well as the code. Next to 38 other tests it can fail for no reason, or, worse, pass without testing what it says: the several-processes test would start its second server after the first one's jobs had finished, and prove nothing. A comment saying "don't parallelize this" doesn't stop anyone; a test that notices the overlap does. Go runs every sequential test before the first parallel one, so a marked test that keeps its mark is never next to the others.
- **Measured on the development laptop (10 November 2026):** `cmd/api` took 25.3 to 25.9 s inside `check.sh`, down from 40.9 s with every test sequential. Peak PostgreSQL connections during the whole check, with `internal/database` running alongside: 35 (sampled about three times a second; the sandbox measured 41 with `-p=8 -parallel=8`), against a limit of 100, so test servers keep their production pool of 10. The break-it failed there with `38 started while it ran, 5 still running at its end`, and nothing else failed. Copying the test template took 60 ms and dropping it 26 ms.

## 53. The load generator reports jobs that never finished

- **Safeguard:** when a run's wait is over, `loadgen.Run` lists every job it created that is neither completed nor dead under `Unfinished`, by ID. The rate (completed jobs divided by the time from the first create to the last completion) and the percentiles use completed jobs only, and the command exits 1 when anything is unfinished, dead or failed to be created.
- **Removed:** the loop that adds still-open jobs to `Unfinished`.
- **Caught by:** `TestLoadgenReportsTheJobThatNeverFinishes`: a real test server, 20 jobs, and a worker pool that finishes every job at once except the one titled `lost`, which it holds until the test ends: accepted, claimed, never completed.
- **Observed:**
  ```text
  --- FAIL: TestLoadgenReportsTheJobThatNeverFinishes (3.32s)
      loadgen_test.go:84: report lists 0 unfinished jobs [], want the 1 that never finished: a job missing from the result makes the run look complete
  ```
- **Why:** without the loop the report still said 20 created and 19 completed, but nothing named the missing job, and the command exited 0: a script would have recorded the run as a clean result, with a rate that looks right because it only counts what finished. A load test that drops what it can't measure overstates the system. A job that never finishes is the most important line in the report.

## 54. A benchmark fails when its operation is refused

- **Safeguard:** `BenchmarkClaimAndComplete` checks that every `Claim` wins and every `Complete` is accepted, and stops with `b.Fatalf` otherwise. `BenchmarkRelayPass` checks that every pass relays exactly 100 rows and leaves none behind.
- **Removed:** nothing in the benchmark. The break-it changes `Claim` to return a lease token PostgreSQL never stored, so every `Complete` is refused.
- **Caught by:** the benchmark itself.
- **Observed:**
  ```text
  --- FAIL: BenchmarkClaimAndComplete
      bench_test.go:75: complete 1 of 1 refused: database: complete job cdf4d328e18195caa3037e1f537a91da: lease lost: the job is not processing under this lease (a benchmark of writes that didn't happen measures nothing)
  ```
- **Why:** a refused `Complete` returns quickly. A benchmark that ignored the error would have reported a faster time than the working code, for jobs that were never completed. The numbers would have looked like an improvement. Benchmarks measure only what they check succeeded.

## 55. A CI action runs from a tag

- **Safeguard:** `TestCIWorkflowPinsEveryActionAndOnlyReads` reads `.github/workflows/ci.yml` and fails unless every `uses:` names a full 40-character commit SHA. It also checks `permissions: contents: read`, no write access, `persist-credentials: false` on each checkout, no `secrets.`, no `pull_request_target`, no `@latest`, the images `compose.yaml` runs, and the Dockerfile's Go minor version in both jobs.
- **Removed:** the break-it changes the check job's `actions/setup-go` from its SHA to the tag `v7`. The workflow still works, which is the point.
- **Caught by:** `TestCIWorkflowPinsEveryActionAndOnlyReads`.
- **Observed:**
  ```text
  --- FAIL: TestCIWorkflowPinsEveryActionAndOnlyReads (0.00s)
      ci_test.go:27: action actions/setup-go@v7 isn't pinned to a full commit SHA: whoever controls its tag controls what runs here
  ```
- **Why:** a tag is a name its owner can move. Pinned to `v7`, the workflow would run whatever `v7` points to on the day of the run, with this repository checked out, without a single change here. That has happened to real projects: in March 2025 the tags of `tj-actions/changed-files` were moved to a commit that printed CI secrets into public logs. A SHA can't be moved; changing it is a change to this file, reviewed like any other.

## 56. Render deploys without waiting for CI

- **Safeguard:** `render.yaml` sets `autoDeployTrigger: checksPass`, and `TestRenderRunsTheImage` fails unless it does.
- **Removed:** the break-it sets it back to `commit`, GoFlow's setting before Task 60.
- **Caught by:** `TestRenderRunsTheImage`.
- **Observed:**
  ```text
  --- FAIL: TestRenderRunsTheImage (0.00s)
      image_test.go:123: render.yaml's goflow-api doesn't wait for CI: want autoDeployTrigger: checksPass, or a commit that fails CI still reaches production
  ```
- **Why:** with `commit`, Render deploys every commit on `main` the moment it lands, while CI is still running on it. Branch protection keeps failing pull requests out, but the squash-merged commit is new code nobody has tested yet; if it fails, production already runs it. The setting lives in a file anyone can change in a pull request without noticing, and nothing else would complain.

## 57. A CHECK that compares with NULL lets a webhook without a URL in

- **Safeguard:** migration 0011's `jobs_payload_matches_type` requires a webhook payload's `url` to be a string with `jsonb_typeof(payload -> 'url') IS NOT DISTINCT FROM 'string'`.
- **Removed:** the break-it writes `= 'string'` instead, which reads the same.
- **Caught by:** `TestPayloadMustMatchTheType`, which inserts bad rows with SQL and expects each to be refused.
- **Observed:**
  ```text
  --- FAIL: TestPayloadMustMatchTheType (0.31s)
      webhook_test.go:117: webhook without url: inserted, want a CHECK violation
  ```
- **Why:** found while writing Task 63, not planted. Without a `url` key, `jsonb_typeof` returns NULL, `NULL = 'string'` is NULL, and PostgreSQL only rejects a row when a CHECK is false: NULL passes. A webhook with a numeric URL was refused, so the constraint looked right; only the missing key slipped through. In SQL, a comparison that can meet NULL needs `IS [NOT] DISTINCT FROM` or `coalesce`, and a constraint needs a test with the column missing, not just wrong.

## 58. The dialer trusts the good half of a DNS answer

- **Safeguard:** `egress`'s dialer resolves a name once and refuses it if any of its addresses isn't `Allowed`, before connecting to anything (Daniel's condition for Task 64).
- **Removed:** the break-it skips a blocked address instead of refusing the name, so the dialer connects to whatever is left.
- **Caught by:** `TestDialerRefusesANameIfAnyAddressIsBlocked`, `TestDialerChecksEveryConnection`, `TestDialerRefusesAddressesAndPortsWithoutLookingUp`.
- **Observed:**
  ```text
  --- FAIL: TestDialerRefusesANameIfAnyAddressIsBlocked (0.00s)
      egress_test.go:98: err = <nil>, want a *BlockedError
  --- FAIL: TestDialerChecksEveryConnection (0.00s)
      egress_test.go:134: second connection: err <nil>, dialed [93.184.216.34:443 127.0.0.1:443]; want blocked with no second dial
  --- FAIL: TestDialerRefusesAddressesAndPortsWithoutLookingUp (0.00s)
      egress_test.go:148: 127.0.0.1:443: err <nil>, dialed [127.0.0.1:443], lookups 0; want blocked before any lookup or dial
      egress_test.go:148: [::1]:443: err <nil>, dialed [[::1]:443], lookups 0; want blocked before any lookup or dial
      egress_test.go:148: [::ffff:127.0.0.1]:443: err <nil>, dialed [127.0.0.1:443], lookups 0; want blocked before any lookup or dial
      egress_test.go:148: 169.254.169.254:443: err <nil>, dialed [169.254.169.254:443], lookups 0; want blocked before any lookup or dial
      egress_test.go:148: 10.0.0.1:443: err <nil>, dialed [10.0.0.1:443], lookups 0; want blocked before any lookup or dial
  ```
  (The development laptop, 14 November 2026. The third test wasn't in the plan's expected output: skipping a blocked IP literal also skips the check, and the dialer connects straight to it.)
- **Why:** skipping looks safer than it is. The fake dialer has no socket check, so the second test shows what the code above the socket does on its own: it dialed `127.0.0.1:443`, the rebinding answer. In production the socket's `Control` check would still refuse that address, but a safeguard that only works because another one catches its mistakes is one safeguard, not two. And a name that answers with a public and a private address is either broken or an attack: connecting to the public one hides it.

## 59. The worker containers lose the secrets key

- **Safeguard:** `compose.yaml` gives the worker containers the API's `GOFLOW_SECRETS_KEY` (the YAML anchor `*secrets-key`), and `render.yaml` lets Render generate it (Task 65a).
- **Removed:** the break-it deletes the workers' line.
- **Caught by:** `TestSecretsKeyIsGeneratedOnRenderAndSharedInCompose`.
- **Observed:**
  ```text
  --- FAIL: TestSecretsKeyIsGeneratedOnRenderAndSharedInCompose (0.00s)
      secretskey_test.go:31: compose.yaml's workers don't use the API's GOFLOW_SECRETS_KEY (*secrets-key)
  ```
- **Why:** the API encrypts signing secrets and the workers decrypt them to sign. Since Task 65b a worker without the key refuses to start; with a different key it would start and fail every webhook with an unreadable secret. A file nobody runs in CI is still configuration that must agree with itself.

## 60. A signing secret that isn't bound to its owner

- **Safeguard:** `SecretStore` encrypts each signing secret with the owner's user ID as AES-GCM's additional authenticated data (`secretContext`).
- **Removed:** the break-it drops the user ID from the context; the secret is still encrypted with the same key.
- **Caught by:** `TestACopiedSecretDoesNotDecryptForAnotherUser`, which copies alice's encrypted row onto bob's with SQL.
- **Observed:**
  ```text
  --- FAIL: TestACopiedSecretDoesNotDecryptForAnotherUser (0.22s)
      webhooks_test.go:117: bob's Signing after the copy = [whsec_4RVXNJyy...], <nil>; want secrets.ErrTampered, not alice's secret
  ```
  (Sandbox run, the secret shortened here. The test's secrets are random and thrown away.)
- **Why:** every other test still passed. Encryption alone kept the secret unreadable to anyone without the key, but someone who could write to the database (not read the key) could give bob's account alice's secret: bob's deliveries would carry alice's signature, which alice's receivers accept. The answer to the Task 65 question: encryption protects what the secret is, the bound ID protects whose it is.

## 61. The dashboard shows a webhook's whole URL

- **Safeguard:** `app.js` reads a webhook job's URL in one place, `hostOf(job.webhook.url)`, and shows only the host (Daniel's condition for Task 66).
- **Removed:** the break-it shows `job.webhook.url` itself after the title.
- **Caught by:** `TestScriptShowsOnlyTheWebhookHost`.
- **Observed:**
  ```text
  --- FAIL: TestScriptShowsOnlyTheWebhookHost (0.00s)
      web_test.go:125: app.js doesn't show a webhook through hostOf(job.webhook.url): the whole URL may be on the page
  ```
  (Sandbox run.)
- **Why:** a webhook URL often carries its receiver's token in the path or query (`?token=...`). On the page it ends up in screenshots and screen shares, the places this project already keeps secrets out of. The API still returns the URL to its owner; the rule is about what the page displays. A browser check in the sandbox before this change: with a URL ending `?token=SECRET123`, the page showed `hooks.example.com` and no part of the path, query or body.

## 62. The delivery metrics were never switched on

- **Safeguard:** `cmd/api` gives its webhook deliverer the metrics (`deliverer.Observe = m.ObserveWebhook`), and since Task 66b `TestWebhookIsDeliveredSignedRetriedAndRecorded` reads `/metrics` after its two attempts.
- **Removed:** the break-it deletes that line. Nothing else changes: `Observe` is optional, so the code builds and every other test passes.
- **Caught by:** `TestWebhookIsDeliveredSignedRetriedAndRecorded`.
- **Observed:**
  ```text
  --- FAIL: TestWebhookIsDeliveredSignedRetriedAndRecorded (3.19s)
      webhook_test.go:118: /metrics (200) lacks goflow_webhook_delivery_duration_seconds_count{outcome="retry"} 1
      webhook_test.go:118: /metrics (200) lacks goflow_webhook_delivery_duration_seconds_count{outcome="delivered"} 1
  ```
  (Sandbox run.)
- **Why:** not planted: it happened. Task 66's commit step listed `git add internal ...` without `cmd`, so the one-line change in `cmd/api/main.go` stayed in the working tree. CI checked what was pushed, which built and passed: the metric existed, its own unit test passed, and nothing asked whether the running API fed it. PR #80 merged with webhook delivery metrics that would always read zero. Two lessons: a unit test of a part doesn't show the parts are connected, and `git status` after a commit must be clean (`M cmd/api/main.go` was on screen, and `gh pr create` warned "1 uncommitted change").

## 63. The receiver accepts a replayed delivery

- **Safeguard:** `cmd/receiver` refuses a delivery whose `webhook-timestamp` is more than 5 minutes from its clock, after the signature check.
- **Removed:** the break-it deletes the timestamp check; the signature check stays.
- **Caught by:** `TestTheFourChecks`.
- **Observed:**
  ```text
  --- FAIL: TestTheFourChecks (0.00s)
      main_test.go:64: signed 6 minutes ago: 200, want 400 (a replay)
      main_test.go:67: signed 6 minutes in the future: 200, want 400
  ```
  (Sandbox run.)
- **Why:** a signature proves who sent a request, not when. Anyone who saw one delivery (a log, a proxy, a stolen capture) could send the same bytes again a week later, and the signature would still verify. The timestamp is inside what is signed, so it can't be changed without breaking the signature; checking it limits a replay to a 5-minute window, and the `webhook-id` check closes that window for anything already processed.

## 64. The backup is written unencrypted

- **Safeguard:** `scripts/backup.sh` pipes `pg_dump` straight into `gpg --symmetric`, so the dump never exists unencrypted on disk; `TestBackupIsEncryptedBeforeItTouchesTheDisk` reads the script and fails if any `pg_dump` output goes anywhere but `gpg`.
- **Removed:** the break-it writes the dump to the output file directly on the `GOFLOW_PG_TOOLS=local` path; the Docker path still encrypts.
- **Caught by:** `TestBackupIsEncryptedBeforeItTouchesTheDisk`.
- **Observed:**
  ```text
  --- FAIL: TestBackupIsEncryptedBeforeItTouchesTheDisk (0.00s)
      uptime_test.go:45: backup.sh lacks "</dev/null | gpg \"${gpg_args[@]}\""
      uptime_test.go:50: backup.sh has 2 pg_dump calls and 1 into gpg; want each dump piped into gpg
      uptime_test.go:53: backup.sh redirects pg_dump into a file
  ```
  (Sandbox run.)
- **Why:** a script run by hand once a week isn't exercised by CI, and the broken path still "works": it writes a file, prints a size and a SHA-256, and restores fine. That file would hold every user's email, password hash and webhook URL in plain form, in a folder that gets copied to other disks. Reading the script in a test is weaker than running it, but running it needs Neon and Docker; this catches the change that matters.

## 65. A cut-off dump is restored and committed

- **Safeguard:** `scripts/restore-filter.awk` reads the whole SQL dump before `restore-drill.sh` sends any of it to PostgreSQL, and refuses a dump without pg_dump's closing line, `-- PostgreSQL database dump complete`. It prints nothing for a refused dump, so `psql` is never started.
- **Removed:** the break-it deletes the closing-line check; the other checks stay.
- **Caught by:** `TestRestoreFilterRefusesACutOffDump` (awk only, runs everywhere) and `TestACutOffDumpRestoresNothing` (needs `psql`; skipped without it). The second loads into a database the test creates for itself, `goflow_restore_drill_test_<random>`, and drops at the end, never `goflow`, `goflow_test` or `goflow_restore_drill`.
- **Observed:**
  ```text
  --- FAIL: TestRestoreFilterRefusesACutOffDump (0.00s)
      restore_test.go:128: the filter passed a dump with no "dump complete" trailer
      restore_test.go:131: the filter printed 649 bytes of SQL for a refused dump; it must print none
  --- FAIL: TestACutOffDumpRestoresNothing (0.13s)
      restore_test.go:261: the filter passed a cut-off dump; loading it as restore-drill.sh would
      restore_test.go:265: a cut-off dump was committed: 3 tables restored
  ```
  (Sandbox run, PostgreSQL 16, mawk and gawk.)
- **Why:** `psql --single-transaction` wraps its input in `BEGIN` and `COMMIT`, and the `COMMIT` comes when the input ends, however it ends. A stream cut short (gpg or `pg_restore` dying, a pipe broken) still ends, so psql commits the tables and rows that arrived. `TestPsqlCommitsACutOffDump` shows it: three tables, data, and none of the primary key, index or foreign key. `pipefail` in the script also stops the drill when a stage exits with an error, but only where the error reaches the script: the restore typed by hand on 14 November ran in zsh without `pipefail`, so a gpg failure halfway through would have been committed. The closing line is the one thing a complete dump always has and a cut-off one never does.

## 66. A relay whose claim ran out finishes another's work

- **Safeguard:** the relay (Task 72) claims outbox rows with a token and a deadline, commits, sends with no lock held, then deletes only the rows that still carry its own token. A pass that hung past its 30-second claim finds the rows taken over by another pass and leaves them alone.
- **Removed:** the break-it makes the last step delete every claimed row, whoever claimed it.
- **Caught by:** `TestAnExpiredRelayClaimIsSentAgainAndNotStolenBack`.
- **Observed:**
  ```text
  --- FAIL: TestAnExpiredRelayClaimIsSentAgainAndNotStolenBack (0.20s)
      relaylock_test.go:138: first relay after losing its claim = 1, <nil>; want 0, nil: it must finish nothing
      relaylock_test.go:141: after the first relay returned: 0 outbox rows, want 1: an expired claim deleted another relay's row
      relaylock_test.go:144: status after the first relay returned = queued, want pending: an expired claim marked the job
      relaylock_test.go:149: second relay = 0, <nil>; want 1, nil
  ```
  (Sandbox run.)
- **Why:** the hung pass marks the job `queued` while the pass that took over hasn't sent its ID yet. If that second send then fails, the job is `queued` with its ID nowhere and its outbox row gone: nothing sends it until the hourly reconciler, 10 to 70 minutes later.
- **Before the fix (Task 71, red first):** the tests were written for the new behaviour and run against the old code on the development laptop on 14 November 2026. Holding locks across the Redis call made a delete and a claim each wait out the request's 3-second deadline, and go-redis ignored the context's deadline:
  ```text
  --- FAIL: TestDeleteDoesNotWaitForARelaySend (3.17s)
      relaylock_test.go:96: Delete while the relay waited for Redis took 3.003s, err database: delete job ccc755cc9b767b126ac0f7eebd3e8323: timeout: context deadline exceeded; want under 1s: the relay holds the job's outbox row locked while it talks to Redis
  --- FAIL: TestAWorkerClaimsWhileTheReconcilerSends (3.18s)
      relaylock_test.go:241: Claim while the reconciler waited for Redis took 3.001s: won false, err database: claim job 00f7d5b66505c5f4a7a4be9e74158933: timeout: context deadline exceeded; want won in under 1s: the reconciler holds the job's row locked while it talks to Redis
      relaylock_test.go:264: the reconciler overwrote a newer state: updated_at 2026-11-14 22:20:28.263414 +0100 WAT → 2026-11-14 23:20:28.26593 +0100 WAT, version 2 → 3; want both unchanged
  --- FAIL: TestAnExpiredRelayClaimIsSentAgainAndNotStolenBack (5.25s)
      relaylock_test.go:132: after 5s: a second relay never re-sent the job whose claim ran out (the first relay still holds it)
  --- FAIL: TestEnqueueStopsAtItsDeadline (2.00s)
      context_test.go:70: Enqueue with a 500ms deadline returned after 2s; want under 1s: the context's deadline doesn't reach the Redis call (only ReadTimeout stops it)
  --- FAIL: TestEnqueueStopsWhenCancelled (2.00s)
      context_test.go:93: Enqueue cancelled after 200ms returned after 2s; want under 1s: cancelling doesn't reach the Redis call
  --- FAIL: TestEachRelaySendHasItsOwnDeadline (0.00s)
      relay_test.go:348: a send was given 10s; want about 2s of its own (-1: no deadline)
  ```
  (Two more failed only because `job_outbox.claimed_until` didn't exist yet.) The claim test mattered most: the old reconciler locked `jobs` rows, the ones workers claim all day, not only outbox rows. Turning on `ContextTimeoutEnabled` fixed the deadline but not the cancel test: go-redis honours a deadline, not a plain cancellation, so `Enqueue` now returns on cancellation itself.

## 67. The restore drill writes the age private key to disk

- **Safeguard:** `restore-drill.sh` reads an age private key at a hidden prompt and hands it to `age` through a pipe (`--identity <(printf ...)`). The key exists only in the script's memory, and is cleared once the dump is decrypted (Phase 18).
- **Removed:** the break-it saves the key to `~/.goflow-age-key` and points age at that file.
- **Caught by:** `TestRestoreDrillScriptRules`.
- **Observed:**
  ```text
  --- FAIL: TestRestoreDrillScriptRules (0.00s)
      restore_test.go:322: restore-drill.sh contains "> \"$" (writes the dump to disk, or ignores errors)
      restore_test.go:335: restore-drill.sh lacks "decrypt_() { age --decrypt --identity <(printf '%s\\n' \"$identity\") \"$file\"; }"
      restore_test.go:350: restore-drill.sh uses the age key in other ways than checking it and piping it to age (2 lines): [[ "$identity" =~ ^AGE-SECRET-KEY-1[0-9A-Z]{58}$ ]] || { unset identity; echo "stop: that isn't an age private key (one line, AGE-SECRET-KEY-1...)" >&2; exit 1; } | printf '%s\n' "$identity" > "$HOME/.goflow-age-key" # break-it: the key on disk
  ```
  (Sandbox run.)
- **Why:** the drill still works with the key in a file, so no run would ever notice. But that file is the one thing that opens every backup, sitting unencrypted in a home folder that gets synced, backed up and copied to new laptops, long after the drill is over. The whole point of public-key backups is that only the password manager holds it.

## 68. The job drawer fetches the full job

- **Safeguard:** the dashboard's details drawer (Task 76) is drawn from the list's copy of a job, which never has a webhook body. Its only requests are the job's attempts, retry and delete. `GET /api/v1/jobs/{id}` answers with the body, so the page never calls it.
- **Removed:** the break-it makes `openDrawer` "refresh" the job from `GET /api/v1/jobs/{id}`.
- **Caught by:** `TestDrawerNeverFetchesTheFullJob`.
- **Observed:**
  ```text
  --- FAIL: TestDrawerNeverFetchesTheFullJob (0.00s)
      web_test.go:198: app.js makes a GET the dashboard must not make: api("GET", "/jobs/" + encodeURIComponent(id)).then(apply).then(render); // break-it: refresh from the single-job endpoint
  ```
  (Sandbox run.)
- **Why:** nothing on the page changes. The answer has the same version as the list's copy, so `apply()` keeps the old one, and no test that looks at the screen would notice. But the body has crossed into the browser: it sits in the network panel, in memory, and in any extension that reads the page. A webhook body is the customer's payload, often with personal data in it. The dashboard's rule since Task 66 is that the browser sees a webhook's host and nothing else.

## 69. A failed login leaves the password on screen

- **Safeguard:** the dashboard's **Show** button turns the password field into plain text, and `login()` hides it again before anything else, so every attempt, right or wrong, ends with the password hidden; so does logout (Task 77).
- **Removed:** the break-it deletes the `setPasswordVisible(false)` line at the top of `login()`.
- **Caught by:** `TestPasswordIsShownOnlyWhileTyping`.
- **Observed:**
  ```text
  --- FAIL: TestPasswordIsShownOnlyWhileTyping (0.00s)
      web_test.go:362: login() doesn't hide the password before anything can return: a failed attempt would leave it on screen
  ```
  (Sandbox run.)
- **Why:** after a wrong password the page empties the field and puts the cursor back in it, so the next try is typed straight away, in plain text, though nobody pressed **Show** again. A successful login would also leave the field in text mode behind the dashboard, for whoever logs in next on that screen. Showing a password is fine when you choose to; staying shown is a surprise.

## 70. The owner reset ends no sessions

- **Safeguard:** `UserStore.ResetPassword` (Task 78) changes the hash and runs `DELETE FROM sessions WHERE user_id = $1`: every session of that account, in the same transaction.
- **Removed:** the break-it gives it `ChangePassword`'s rule, "every session except the caller's", `AND token_hash <> $2`, with no caller session to keep (nil). That comparison is with NULL, which is never true, so nothing is deleted.
- **Caught by:** `TestUserStoreResetPasswordEndsEverySession` and `TestResetChangesThePasswordAndEndsEverySession`.
- **Observed:**
  ```text
  --- FAIL: TestUserStoreResetPasswordEndsEverySession (0.40s)
      sessions_test.go:345: ended 0 sessions, want all 3
      sessions_test.go:349: a session survived the reset: err = <nil>
      sessions_test.go:353: 3 of dan's sessions left after the reset, want 0
  --- FAIL: TestResetChangesThePasswordAndEndsEverySession (0.65s)
      main_test.go:147: output lacks "password changed for dan@example.com (bcrypt cost 10); 3 sessions ended":
          account dan@example.com on 127.0.0.1: created 2026-11-17 20:35 UTC, 3 open sessions
          password changed for dan@example.com (bcrypt cost 10); 0 sessions ended. Log in again everywhere.
      main_test.go:161: 3 of dan's sessions survived the reset, want 0
  ```
  (Sandbox run; the three "survived" lines of the first test shortened to one.)
- **Why:** this is the mistake that's easiest to make, because reusing the existing, tested `ChangePassword` with "no session to keep" looks right and raises no error. The password changes and the tool says it's done; but the usual reason to reset a password is that someone else may have it, and every session they already opened would keep working for up to 24 hours. In SQL, anything compared with NULL is unknown, not true.

## 71. A click on Retry or Delete also opens the drawer

- **Safeguard:** a job's row opens its drawer when clicked (Task 79), but its click handler first returns if the click started on a button: `if (e.target.closest("button")) return;`.
- **Removed:** the break-it deletes that line.
- **Caught by:** `TestRowClickLeavesButtonsAlone`.
- **Observed:**
  ```text
  --- FAIL: TestRowClickLeavesButtonsAlone (0.00s)
      web_test.go:387: the row's click handler opens the drawer without first ignoring clicks on buttons: Retry, Delete and Copy ID would open it too
  ```
  (Sandbox run.)
- **Why:** a click on a button inside a row reaches the row as well (the event bubbles up), so every button press would do two things: Retry retries and the drawer slides over the table; Delete opens its confirm dialog with the drawer behind it; Copy ID copies and hides the list you were working in. Nothing breaks outright, which is why it would ship: it just feels wrong, every time.

## 72. Recovery loads over a database that isn't empty

- **Safeguard:** `scripts/recover.sh` (Task 81) counts the tables, views and sequences in the target's schema `public`, and any `schema_migrations` table, before it asks for the age key: `if [ "$objects" != 0 ] || [ "$migrations" != 0 ]; then` stop.
- **Removed:** the break-it turns that line into `if false; then`.
- **Caught by:** `TestRecoverRefusesANonEmptyTarget` and `TestRecoverScriptRules`.
- **Observed:**
  ```text
  --- FAIL: TestRecoverScriptRules (0.00s)
      recover_test.go:219: recover.sh lacks "if [ \"$objects\" != 0 ] || [ \"$migrations\" != 0 ]; then"
  --- FAIL: TestRecoverRefusesANonEmptyTarget (0.64s)
      recover_test.go:155: recover.sh didn't refuse a target with a table: err <nil>
  ```
  (Sandbox run.)
- **Why:** the target for that test holds one table that isn't GoFlow's, `stranger`, so nothing in the dump collides with it and the load succeeds: the backup lands beside data nobody checked. Against a database that is GoFlow's, the load would fail on the first `CREATE TABLE` and roll back, which looks like protection but isn't the rule, only luck. The rule matters because the URL is pasted at a hidden prompt: the one mistake nobody can see is pasting production's URL. With the check, that paste stops at "the target isn't empty" before any key is asked for.

## 73. Any API key passes every scope check

- **Safeguard:** `requireAuth(scope)` (Task 86) lets a `gfk_` key through only if it holds the route's scope: `if !s.key.Allows(scope)` answers `403` naming the scope. A route that names no scope keeps `requireSession`, closed to keys.
- **Removed:** the break-it changes the check to `if len(s.key.Scopes) == 0`: "does the key hold any scope?". Every stored key holds at least one, so every key may use every key route.
- **Caught by:** `TestAPIKeyScopesOnEveryRoute` and `TestAPIKeysNeverReachTheLog`.
- **Observed:**
  ```text
  --- FAIL: TestAPIKeyScopesOnEveryRoute (0.50s)
      apikeys_test.go:110: POST /api/v1/jobs with a read key: status 201, want 403 ({"id":"108c4b1a...","title":"made by a key",...})
      apikeys_test.go:110: GET /api/v1/jobs with a create key: status 200, want 403 ({"jobs":[...]})
      apikeys_test.go:110: GET /api/v1/jobs/4bdac609... with a create key: status 200, want 403 ({"id":"4bdac609...",...})
      apikeys_test.go:110: GET /api/v1/jobs/4bdac609.../attempts with a create key: status 200, want 403 ({"attempts":[]})
      apikeys_test.go:124: a create-only key reading attempts got {"attempts":[]}; want the jobs:read scope named
  --- FAIL: TestAPIKeysNeverReachTheLog (0.25s)
      apikeys_test.go:448: the log doesn't show the refusal by key ID; is the logger wired?
  ```
  (Sandbox run; the response bodies shortened.)
- **Why:** this is the shape the mistake would take in real code: a check that asks whether the key is "allowed to do things" instead of "allowed to do this". Nothing errors, every key still works, and the session paths are untouched, so every older test passes. The cost: a contact form's `jobs:create` key, readable from that site's server, would also read every job the account ever ran, webhook bodies included. Ownership still held (the jobs were the owner's own), which is why scope and ownership have separate tests.

## 74. Closing the key dialog leaves the key in the page

- **Safeguard:** `clearKeySecret` (Task 87) empties the read-only field that showed a new key, and the variable that held it, whenever the dialog closes: "I've saved it", Cancel or logout.
- **Removed:** the break-it deletes `$("key-secret").value = "";` from it.
- **Caught by:** `TestKeySecretIsClearedWhenTheDialogCloses`, and the browser check (`pw/keys87.js` in the sandbox).
- **Observed:**
  ```text
  --- FAIL: TestKeySecretIsClearedWhenTheDialogCloses (0.00s)
      web_test.go:536: clearKeySecret lacks "$(\"key-secret\").value = \"\";": the secret would stay in the page after the dialog closes
  ```
  and in Chromium:
  ```text
  FAIL after closing, the secret is nowhere in the page: #key-secret
  FAIL ... not even part of it
  FAIL 375 px: the secret is gone after closing
  ```
  (Sandbox run.)
- **Why:** nothing looks wrong. The dialog closes, the list shows the new key, and the field is hidden with it. But a hidden field is still in the page: any script running there (an extension with page access, or an injected script the policy failed to stop) can read `#key-secret` until the tab closes, and the next time the dialog opens, the old key would be there for a moment before the form resets. "Hidden" is not "gone"; the browser check reads every field, not what's on screen.

## 75. The live key check puts the key on curl's command line

- **Safeguard:** `scripts/key-check.sh` (Task 88) hands curl the `Authorization` header as a config file read from `/dev/fd` (`-K <(auth_config "$3")`), and the login body the same way (`--data-binary @<(...)`). The key, the password and the session token are in no process's arguments, which any user on the machine can read with `ps` while curl runs.
- **Removed:** the break-it changes the curl call that sends a body to `-H "Authorization: Bearer $3"`: the usual way to write it.
- **Caught by:** `TestKeyCheckScriptRules` and `TestKeyCheckKeepsSecretsOffCurlsCommandLine`.
- **Observed:**
  ```text
  --- FAIL: TestKeyCheckScriptRules (0.00s)
      keycheck_test.go:298: key-check.sh builds the Authorization header in 2 places, want 1
      keycheck_test.go:302: key-check.sh contains "-H \"Authorization"
      keycheck_test.go:311: key-check.sh calls curl without the header from /dev/fd: out=$(curl "${args[@]}" -H "Authorization: Bearer $3" -H 'Content-Type: application/json' --data-binary @<(printf '%s' "$4") "$base$2" 2>/dev/null) || out=""
  --- FAIL: TestKeyCheckKeepsSecretsOffCurlsCommandLine (0.44s)
      keycheck_test.go:253: curl's arguments held a secret or the email (gfk_4b...)
      keycheck_test.go:253: curl's arguments held a secret or the email (vq1Fas...)
      keycheck_test.go:253: curl's arguments held a secret or the email (Bearer...)
  ```
  (Sandbox run, a throwaway test key.)
- **Why:** every other test still passes, because the requests are the same: the server can't tell how the header reached curl. Only two things notice: the rules test, which reads the script, and a stand-in `curl` first on `PATH` that writes down every argument it was started with. That second test is the stronger one; it would also catch a secret on the command line written in a way the rules test doesn't know. The cost of the mistake is small on a one-person laptop and real anywhere else: `/proc/<pid>/cmdline` is readable by every local user, and process listings end up in logs and monitoring.

## 76. The contact form shows GoFlow's answer to the visitor

- **Safeguard:** `examples/contactform` (Task 89) answers every GoFlow failure with fixed words ("Your message couldn't be sent. Try again in a moment.") and never reads the body of a refusal. The status goes to the log; the text goes nowhere.
- **Removed:** the break-it does the "helpful" thing: it reads GoFlow's answer (up to 512 bytes) and adds it to the message: `... Try again in a moment. GoFlow said: {"error": ...}`.
- **Caught by:** `TestGoFlowFailuresShowFixedMessages`. The fake GoFlow's error bodies carry a marker string, and the visitor's page must never contain it.
- **Observed:**
  ```text
  --- FAIL: TestGoFlowFailuresShowFixedMessages (0.01s)
      --- FAIL: TestGoFlowFailuresShowFixedMessages/500 (0.00s)
          contactform_test.go:444: the visitor was shown GoFlow's own error text
      --- FAIL: TestGoFlowFailuresShowFixedMessages/403 (0.00s)
          contactform_test.go:444: the visitor was shown GoFlow's own error text
  ```
  (Sandbox run.) The `422` and `429` cases still pass: they have their own messages, so only the catch-all leaks.
- **Why:** the visitor is not the API's client; the backend is. GoFlow's errors are written for the account owner: a `403` names the key's missing scope, a `400` quotes which field of the job was wrong, and future versions may say more. Shown on a public page, they tell anyone which service runs behind the form, that a key is used and what it may do. The visitor can't act on any of it, so the right message is the same every time, and the detail belongs in the operator's log (status only here: GoFlow's text could quote the submitted data back).

## 77. The restore drill doesn't count every table

- **Safeguard:** `scripts/restore-drill.sh`, `scripts/recover.sh` and `scripts/count-rows.sh` count the rows of every table the migrations create (Task 90). `TestRowCountsCoverEveryTable` reads `internal/database/migrations/*.sql` for each `CREATE TABLE`, adds `schema_migrations`, and checks all three scripts' lists.
- **Removed:** the break-it puts the drill's list back to what it was before Task 90, without `api_keys`.
- **Caught by:** `TestRowCountsCoverEveryTable`.
- **Observed:**
  ```text
  --- FAIL: TestRowCountsCoverEveryTable (0.00s)
      rowcounts_test.go:58: scripts/restore-drill.sh doesn't count the rows of api_keys
  ```
  (Sandbox run.) With `count-rows.sh` as it was before Task 90, the same test also fails with `scripts/count-rows.sh doesn't count the rows of job_outbox`: production's counts never included the outbox, so a drill couldn't compare it either.
- **Why:** this is how the gap really happened. Migration 14 added `api_keys` in Task 86, and nothing tied the drill's list of tables to the migrations, so the December drill restored the table, checked its foreign key and indexes, and printed no count for it. Nobody would have noticed a backup with every key missing. The structure check compares the dump with the restored database; only the row counts compare the restore with production, so a table missing from them is a table no drill checks. A new migration now fails this test until the scripts count its table.

## 78. A receiver's Retry-After makes GoFlow retry sooner

- **Safeguard:** `worker.RetryDelay` (Task 91) waits the longer of the job's schedule and the wait a receiver asked for with `Retry-After` on a 429 or 503: `max(scheduled, min(asked, 24h))`. A receiver can make GoFlow wait longer, never shorter.
- **Removed:** the break-it uses the receiver's wait as it is: `min(asked, 24h)`.
- **Caught by:** `TestRetryDelayIsNeverShorterThanTheSchedule` and `TestEachTypeHasItsSchedule`.
- **Observed:**
  ```text
  --- FAIL: TestRetryDelayIsNeverShorterThanTheSchedule (0.00s)
      retrydelay_test.go:34: asked for less: RetryDelay = 1s, want 30m0s
      retrydelay_test.go:34: schedule longer than the cap: RetryDelay = 24h0m0s, want 30h0m0s
  --- FAIL: TestEachTypeHasItsSchedule (0.00s)
      retrydelay_test.go:73: hook-asks-less is due in 1s, want 1h0m0s
  ```
  (Sandbox run.)
- **Why:** "honour Retry-After" sounds like "do what the receiver says", and in the common case it is the same: a receiver asking for 120 s on attempt 1 gets 120 s either way. The difference shows only when a receiver asks for less than the schedule, which is exactly when it is struggling: an overloaded server answering `Retry-After: 1` to everything would be called every second instead of every 30 minutes, by every job aimed at it. The header is the receiver's request for more time, so it can only add.

## 79. The capacity test counts its warm-up

- **Safeguard:** a paced loadgen run (Task 93) puts a job in the measured cohort only if its scheduled create time falls inside the measurement window: `inCohort = !due.Before(windowStart)`. Warm-up jobs run, but never reach the numbers.
- **Removed:** the break-it makes every job part of the cohort: `inCohort = true`.
- **Caught by:** `TestPacedRunKeepsItsSchedule` and `TestWarmupJobsAreNotInTheCohort`.
- **Observed:**
  ```text
  --- FAIL: TestPacedRunKeepsItsSchedule (0.58s)
      paced_test.go:80: 30 creates, 30 in the window; want 30 and 20
  --- FAIL: TestWarmupJobsAreNotInTheCohort (1.08s)
      paced_test.go:104: cohort 30 scheduled, 20 completed, ratio 0.667, 10 unfinished; want 20, 20, 1 and 0: warm-up jobs counted
  ```
  (Sandbox run.)
- **Why:** the warm-up exists because the first seconds of a run aren't the steady state: connections are opened, the pool fills, the queue starts empty. Counted, they move the result in whichever direction the start-up happens to go, and differently from run to run, which is exactly the noise the median of three runs is meant to see through. The test's warm-up jobs never finish on purpose, so counting them shows at once. Membership is decided by the scheduled time, not the time the create was sent, so a slow API can't push a job across the line either.

## Experiment: the naive dual write loses a job

Not a removed safeguard but the design of Task 22, run live on 2 November 2026 to see the failure Task 23 fixes. `POST /api/v1/jobs` saved the job in PostgreSQL, then pushed its ID to Redis, with nothing tying the two together.

- **Steps:** create a job, stop Redis (`docker stop goflow-redis`), create another, list jobs, start Redis, read the list.
- **Observed:**
  ```text
  2676a8c2fc57deea9b627d89b7f76ed7                      # "queued fine", 201 in 5 ms
  1                                                     # LLEN goflow:jobs:pending
  error: create: internal error (HTTP 500)              # "lost in between", Redis stopped
  7a7a19b4304aae6b6f01468fa8d46b4a  pending  2026-11-02 22:19:03  lost in between
  2676a8c2fc57deea9b627d89b7f76ed7                      # LRANGE after Redis restarted
  ```
  Server log for the failed request, after 1.74 s of retries:
  ```text
  level=ERROR msg="internal error" err="queue: enqueue 7a7a19b4304aae6b6f01468fa8d46b4a: dial tcp 127.0.0.1:6379: connect: connection refused"
  ```
- **Why it matters:** the client was told the job failed, but it exists. A retry would create a second copy. The saved one is never queued, and nothing in the system notices: it stays `pending` forever, like the two jobs created before the queue existed. Two writes to two systems can't succeed or fail together. Task 23 writes the job and an outbox row in one PostgreSQL transaction and lets a relay deliver the ID to Redis later.
- **Also seen:** go-redis logged its retries with its own logger (`redis: 2026/11/02 22:19:03 pool.go:770: ... failed to dial after 5 attempts`), outside GoFlow's structured logs and without a request ID.

## Experiment: the outbox survives a Redis outage

Task 23, run live on 2 November 2026 on the database left behind by the dual-write experiment.

- **On start**, migration 6 gave the four jobs still `pending` an outbox row, and the relay queued them at once:
  ```text
  msg="migrations applied" versions=[6]
  msg="relay: jobs queued" count=4
  ```
  Redis then held `2676a8c2fc57deea9b627d89b7f76ed7` **twice**. Task 22 had pushed it but never marked it `queued`, so the backfill queued it again. That is at-least-once delivery, seen live: workers (Phase 6) must handle the same job twice.
- **With Redis stopped**, `goflow job create survives an outage` succeeded (`201` in 2.7 ms), the job was `pending`, and its row waited in `job_outbox`:
  ```text
   id |              job_id              |          created_at
    5 | 88cb882b2242e5a7a4a9de53f9cfd358 | 2026-11-02 21:39:00.73624+00
  ```
- **When Redis came back**, the relay queued it: `msg="relay: jobs queued" count=1`, 0.3 s after the create. The relay's push had been retrying inside go-redis (about 1.7 s of dial retries) when Redis started, so the retry succeeded and no "will retry" warning was logged. A longer outage would leave the row for the next 30-second tick.
- **Compared with the dual write:** same outage, but the request succeeded and the job reached the queue by itself.

## Experiment: a worker stopped mid-job

Task 24, run live on 3 November 2026 with the API and one worker.

- **The backlog:** the worker completed the six jobs left from the earlier experiments, 5 s each, and skipped the duplicate ID: `worker: skipping, already finished or deleted job_id=2676a8c2fc57deea9b627d89b7f76ed7`. At-least-once delivery, but the job ran once.
- **The crash:** a job was created, and the worker was sent SIGINT 2 s into its 5 s of work:
  ```text
  00:03:23.030 worker: stopped mid-job; it will run again after restart job_id=1627a0c861d907904df6884e9f6d772e
  --- processing list:
  1627a0c861d907904df6884e9f6d772e
  1627a0c861d907904df6884e9f6d772e  processing  2026-11-03 00:03:20  crash for real
  ```
- **The restart:**
  ```text
  00:03:26.818 worker: unfinished jobs put back in the queue count=1
  00:03:31.827 worker: job completed job_id=1627a0c861d907904df6884e9f6d772e duration=5.006s
  1627a0c861d907904df6884e9f6d772e  completed  2026-11-03 00:03:20  crash for real
  ```
- **Timing note:** two earlier attempts pressed Ctrl+C by hand after the job had already completed (5 s and 30 s too late), and one ran with the API stopped. The shell timed it reliably: `./bin/worker & W=$!`, then `sleep 2; kill -INT $W`.

## Experiment: a worker killed with SIGKILL

Task 49, run live on 9 November 2026 with the Compose stack: the API with two workers of its own, and three worker containers with two each, sharing one PostgreSQL and one Valkey. Steps in [DEVELOPMENT.md](DEVELOPMENT.md#crash-test-kill-a-worker-mid-job). The question: does a killed worker's job come back only after PostgreSQL says its lease ran out, and does nobody touch the jobs that are still running?

- **The claims:** eight `sleep:12s` jobs, created at once and claimed within 60 ms, two per container and two by the API. The two that matter:
  ```text
  worker-3  | 13:43:35.316Z msg="worker: job claimed" worker=1 job_id=dab52c659a953c300af989cb53bd82be attempt=1 max_attempts=3 lease_expires=2026-11-09T13:44:05.314Z
  worker-3  | 13:43:35.328Z msg="worker: job claimed" worker=0 job_id=c2c5efed09a34eb17e653e11251a5639 attempt=1 max_attempts=3 lease_expires=2026-11-09T13:44:05.325Z
  ```
- **The kill:** `docker kill goflow-worker-3` (SIGKILL) about 3 s into both jobs. No drain, no last write.
- **The wait,** sampled from PostgreSQL every 2 s (time, job, status, attempts, deadline, seconds left; a selection):
  ```text
  13:43:44 dab52c65 processing 1 13:44:05.314 21
  13:43:47 1e964f7d processing 1 13:44:15.292 28
  13:43:47 dab52c65 processing 1 13:44:05.314 18
  13:44:04 c2c5efed processing 1 13:44:05.325 1
  13:44:04 dab52c65 processing 1 13:44:05.314 1
  13:44:06 c2c5efed processing 2 13:44:35.894 29
  13:44:06 dab52c65 processing 2 13:44:35.889 29
  ```
  At 13:43:47 the heartbeat moved the deadlines of the six jobs on live workers (`1e964f7d` among them) to 13:44:15; they finished on attempt 1 by 13:43:49. The killed worker's two kept 13:44:05, because no process was left to renew them, and were still on attempt 1 with 1 s left.
- **The recovery:**
  ```text
  api-1     | 13:44:05.887Z msg="lease reaper: lease ran out; job sent to run again" job_id=dab52c659a953c300af989cb53bd82be
  api-1     | 13:44:05.891Z msg="lease reaper: lease ran out; job sent to run again" job_id=c2c5efed09a34eb17e653e11251a5639
  worker-1  | 13:44:05.893Z msg="worker: job claimed" worker=1 job_id=dab52c659a953c300af989cb53bd82be attempt=2 max_attempts=3 lease_expires=2026-11-09T13:44:35.889Z
  api-1     | 13:44:05.896Z msg="worker: job claimed" worker=0 job_id=c2c5efed09a34eb17e653e11251a5639 attempt=2 max_attempts=3 lease_expires=2026-11-09T13:44:35.894Z
  worker-1  | 13:44:17.898Z msg="worker: job completed" worker=1 job_id=dab52c659a953c300af989cb53bd82be attempt=2 max_attempts=3 duration=12.001s
  api-1     | 13:44:17.901Z msg="worker: job completed" worker=0 job_id=c2c5efed09a34eb17e653e11251a5639 attempt=2 max_attempts=3 duration=12s
  ```
  Taken back 0.57 s after PostgreSQL's deadline, never before it, and run as attempt 2 by `worker-1` and the API. Final count: six jobs completed on attempt 1, two on attempt 2. `docker compose up -d` then started `worker-3` again.
- **What it shows, and what it doesn't:** the lease decided when the jobs came back, and the token decided whose result counted. But `worker-3` had already done 3 s of each job before it died, and attempt 2 did all 12 s again. With a job that sends an email, that would be two emails. Fencing protects the record, not the world outside: side effects need their own idempotency key ([Handler contract](ARCHITECTURE.md#handler-contract)).
- **Compared with Task 24:** then, one worker and a SIGINT; the job came back when that same worker restarted, by resetting every `processing` job, which was only safe with one process. Now another process picks the job up, and a restart touches nobody else's work.
---

## What tests did not catch

- **A sleeping free receiver refuses deliveries with 429 (found by the contact form's live run, 27 November 2026).** The webhook tests and the live delivery of Task 67 all met a receiver that was awake. In Task 89 the receiver on Render had had no request since it started at 14:14 UTC: all five attempts of a contact form job were answered `429` in 9 to 112 ms, the receiver's log has no line for any of them, and the job was dead 22 seconds after it was made. GoFlow behaved as designed (a 429 is retried with backoff), but five attempts with backoff starting at 2 s cover well under a minute. Opening `/healthz` woke the receiver; **Retry** delivered it on the first attempt (`200`, 58 ms). Not fixed: the receiver is an example on a free plan. Lesson: "it delivered" was proven against a receiver that happened to be up; how long a webhook job keeps trying is a decision about the receiver's worst day, not its best.
- **The backup didn't restore outside Neon (found by the first restore drill, 14 November 2026).** `backup.sh` ran, the file decrypted, and every test passed. `restore-drill.sh` then stopped at once: `pg_restore: error: could not execute query: ERROR:  unrecognized parameter "pg_attver"`, on `ALTER TABLE ONLY public.jobs ALTER COLUMN type SET (pg_attver=34043088);` and the same for `payload`. Neon's PostgreSQL stores a column option stock PostgreSQL doesn't know, and `pg_dump` writes it out. The error showed only those two, because `pg_restore` stops at the first failure; the Task 69b drill printed all of them: **18**, on every column created by migrations 0011 and 0012 (`jobs.type`, `jobs.payload`, and all 8 columns of `webhook_attempts` and of `webhook_secrets`), none on older columns. A filter that expected exactly two lines would have refused that dump; this one matches the line's shape, not a count. `pg_restore` treats those lines and `CREATE TABLE jobs` as one entry, so `jobs` and everything after it failed; `--exit-on-error` stopped there instead of leaving a half-restored database that looked fine. No documentation of `pg_attver` was found. The sandbox tests used stock PostgreSQL on both sides, so they couldn't see it. Fixed in Task 69b: the drill removes exactly those lines, prints them, and refuses any other column option. Lesson: a backup is a guess until it has been restored somewhere other than where it came from.
- **The backup workflow wasn't valid YAML (found on its first manual run, 21 November 2026).** `goflow-backups`' 12 workflow tests (Task 75) read `backup.yml` as text and all passed. But two steps were written `run: curl ... || echo "warning: the /start ping failed; ..."`, and in YAML an unquoted `: ` starts a new key, so the whole file was invalid. GitHub doesn't fail on such a file; it ignores it: no schedule ever ran, and `gh workflow run` answered `HTTP 422: Workflow does not have 'workflow_dispatch' trigger`. `actionlint` points at the line at once. Fixed in `goflow-backups` Task 83: both commands are blocks (`run: |`), and a test fails on any unquoted value containing `: `. Lesson: a test that reads a config file as text proves the text, not that the program it's for can read it.
- **The age private key was never saved (found by the first restore drill of a real backup, 21 November 2026).** On 16 November the key pair was made, and a check passed that was meant to show the private key was in the password manager. It wasn't there five days later, and backups made with its public key can't be opened by anyone. Every automated check was green: the workflow encrypts with the public key, so nothing it does can notice the private one is gone. Only decrypting a real backup could. A new key pair was made with a script that shows the private key once, then refuses to continue until the same key is pasted back from the password manager, and the public key in the workflow was derived from that saved copy. Lesson: "saved" means read back from the vault later, not checked once at the moment it was typed; and a drill must use the real key on a real backup.
- **`GOFLOW_SECRETS_KEY` had one copy (found while planning Task 81, 21 November 2026).** Render generated it in Task 65a and nothing else held it. Every backup check passed, because none of them needs that key: it isn't in the dump, and only a running GoFlow reads it. Had Render been lost with the database, every restored webhook signing secret would have been unreadable, and the API refuses to start without them. On the night of the timed drill the key was still pasted from Render, not from the password manager; it was saved and checked by its key ID right after. Lesson: a restore needs every secret the data was encrypted with, not only the backup's own key; list them and test each from where it will be kept.
- **The relay holds outbox row locks while it waits for Redis (seen in Task 55, recorded in Task 56).** `OutboxStore.Relay` locks the outbox rows it picked (`FOR UPDATE SKIP LOCKED`) and keeps them locked while it sends their IDs to Redis, so two API instances never send the same IDs at once (Task 23). With Redis down, that send waits out go-redis's retries, and anything that deletes those rows waits too. Observed on the development laptop in `TestAPIStartsWhenRedisIsDown` with Redis refusing connections: the test's cleanup, `DELETE FROM users` (which cascades to the user's jobs and their outbox rows), waited about 1.7 s on `SELECT id, job_id FROM job_outbox ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED`, three times in a row in `pg_stat_activity`. **Risk, not observed:** if Redis stopped answering instead of refusing, each connection attempt could take up to its 2-second limit and the relay's pass up to its 10-second limit, longer than the 3 seconds a request gets for the database, so deleting a job not yet sent, or its account, could fail during such an outage. **Fixed in Phase 17 (Tasks 71–72; case 66):** the second fix, a relay that claims rows, commits and talks to Redis with no lock held. Measured first: with a Redis that accepts and never answers, a send took 2 s whatever its context said (only `ReadTimeout` stopped it), so a hang held the locks about 2 s per pass, not 10; the 10-second case needs connection attempts that time out, which couldn't be reproduced. The hourly reconciler had the same flaw on `jobs` rows, the ones workers claim.
- **`Lock` instead of `RLock` in `Get`:** every test passed. The code is correct but reads queue one at a time. Correctness tests can't measure throughput. That needs a benchmark (planned for Phase 13).
- **A cheap bcrypt cost:** setting `DefaultCost` to 4 passes every test, because tests use cost 4 on purpose. Production hashes would be about 240 times cheaper to crack. Fixed in Task 17: the cost comes from `GOFLOW_BCRYPT_COST`, the server refuses anything below 10, and `TestLoadConfigDefaults` expects a literal 12 (case 19).
- **Timing while the bcrypt cost is raised:** with `GOFLOW_BCRYPT_COST` raised from 12 to 13, two unknown emails took 0.91 s and 0.95 s, while a registered user whose hash was still at cost 12 took 0.47 s. Until every user has logged in once at the new cost, response time can still tell old accounts apart from unknown emails. Tests run at a single cost, so they cannot see this. Narrowed in Task 19: a successful login now re-hashes to the configured cost in both directions, so the gap lasts only until each user next logs in.
- **A successful `PUBLISH` counted as delivery (case 42):** the end-to-end test `TestLiveDeliveryPausesWhileRedisIsAway` passed with the broken rule. It cuts Redis completely, so the canary's `PUBLISH` fails too, and the wrong rule pauses at the same moment as the right one. Only the unit tests, which let `PUBLISH` succeed while the subscription delivers nothing, tell them apart. A test proves a rule only where the right and the wrong rule would give different answers.
- **Image rules checked as text:** `TestImageHoldsNoSettingsOrSecrets` (case 44) reads the Dockerfile. A secret under a name that doesn't start with `GOFLOW_`, a `RUN` step that writes one into a file, or a key file dropped into `internal/` (which `.dockerignore` lets in) would all pass it. Not reproduced; recorded so nobody reads the test as proof the image holds no secrets.

## Environment incidents

- **Tests migrated the development database.** `schema_migrations.applied_at` showed migration 1 applied 13 seconds before the API first started, matching the time `./scripts/check.sh` ran. The end-to-end test was using the development database URL. Fixed by giving tests their own database (`goflow_test`).
- **DNS timeouts on a phone hotspot stopped the API from starting.** Against Neon from a laptop on a phone's mobile hotspot, startup failed with `hostname resolving error: ... i/o timeout`. `getent ahosts` for the same host took 5.06 s once and 0.01 s later: most likely the hotspot dropped the first DNS query, and the API's 5-second startup ping ran out first. Worked around with `ipv4.dns-options "single-request-reopen,timeout:2,attempts:3"` on that connection only (Go reads these options from `/etc/resolv.conf`). The same hotspot makes the first request after a few idle minutes take 2–5 s ([DEPLOYMENT.md](DEPLOYMENT.md#measured-2-november-2026)).

- **A deploy failed because the API started before its queue.** On Render, one Blueprint sync created the Key Value instance and redeployed the API with its URL. The new instance logged `starting ... queue_enabled=true workers=2` twice and exited; the old one kept serving. A manual redeploy minutes later worked. The API exited when its startup Redis ping failed, even though everything that uses Redis retries on its own. Fixed in Task 28: an unreachable Redis is a warning at startup, not a fatal error ([DEPLOYMENT.md](DEPLOYMENT.md#queue-and-workers-task-27)).
- **The IP diagnostic stayed on in production for about 18 hours.** Task 37 turned `GOFLOW_LOG_IP_HEADERS` on in Render's dashboard on 4 November (22:53 UTC) for one experiment; its last step, "turn it off", wasn't done. Every request then logged the visitor's address and forwarding headers until 5 November, 16:46 UTC, when the startup warning (`GOFLOW_LOG_IP_HEADERS is on ... turn it off when the check is done`) was spotted while reading Task 45's logs. The warning was in every startup log the whole time; nobody reads startup logs unless something is wrong. Settings typed into the dashboard aren't in `render.yaml`, so no merge removes them. Lesson: a diagnostic that records personal data needs an end built in (a deadline after which it switches itself off), not only a warning; and a checklist item to remove it, checked before the task is called done.

- **The Redis tests skipped on the development laptop from Phase 5 until Task 48.** `GOFLOW_TEST_REDIS_URL` was never set in the laptop's shell, so every test that needs Redis called `t.Skip`. `go test` prints `ok` for a package whose tests skipped, and `./scripts/check.sh` ended with `ALL CHECKS PASSED` every time. Found during Task 48: `TestAFrozenWorkerCannotOverwriteItsReplacement` reported `ok` in 0.007 s, too fast for a test that waits for a 300 ms lease to run out. With the variable set (`redis://127.0.0.1:6379/1`, also added to `~/.zshrc`), the full suite passed and case 46's break-it failed as it should. The sandbox where the tasks are prepared always had both URLs, so every Redis test did run before each task was handed over; what the laptop's checks proved was less than they said. Fixed in Task 49: `check.sh` refuses to run without both URLs (case 47). Lesson: a skipped test is silence, and silence reads as success. Read `go test -v` for `SKIP` lines now and then, and look at test times that are too short to be real.

## Not yet reproduced

These safeguards have tests, but the failure hasn't been run and recorded yet:

- `store.Save` in the CLI's `create` command (expected: `TestCreateThenGet` fails, because each command is a separate process).
