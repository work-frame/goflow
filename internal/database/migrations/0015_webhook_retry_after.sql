-- Retry-After on webhook attempts (Task 91).
--
-- When a receiver answers 429 or 503 with a usable Retry-After, the wait it
-- asked for is kept with the attempt, in seconds, after GoFlow's 24-hour cap:
-- what GoFlow accepted. The wait it actually used is the longer of this and
-- the webhook schedule, and is the job's next_attempt_at. NULL when there
-- was no Retry-After to honour (another status, none sent, "0", malformed).
--
-- A nullable column with no default: adding it rewrites nothing, and the
-- code before it keeps working (its INSERT doesn't name the column).
ALTER TABLE webhook_attempts
    ADD COLUMN retry_after_s INT CHECK (retry_after_s BETWEEN 1 AND 86400);
