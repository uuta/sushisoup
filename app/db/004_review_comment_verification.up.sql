-- Make a review comment's resolution verifiable against GitHub, not self-reported.
--
-- Two gaps this closes (see uuta/uuter#10):
--
-- 1. `first_seen_at` is the WATCHER's first observation of a comment, not the
--    time the reviewer wrote it. Verifying that an `addressed` commit postdates
--    the review needs the comment's real GitHub `created_at`, so capture it in
--    `original_created_at`. It is NULL for rows written before this migration;
--    readers must fall back to `first_seen_at`, which is always >= the true
--    creation time and therefore errs toward a STRICTER gate (the safe direction).
--
-- 2. `rejected` made a row neither `unresolved` nor `needs_user_judgment`, so it
--    dropped out of every blocking set and the PM could self-clear a comment the
--    watcher had judged blocking with no fix at all. A comment whose
--    `watcher_verdict` is `valid_must_fix` or `needs_user_judgment` may now only
--    be `addressed` (machine-verified) or escalated to a human via
--    `resolution_status = 'needs_user_judgment'` (which blocks). `valid_optional`
--    and `invalid` comments stay PM-rejectable: the watcher already judged them
--    non-blocking.

ALTER TABLE public.review_comments
    ADD COLUMN IF NOT EXISTS original_created_at timestamptz NULL;

ALTER TABLE public.review_comments
    DROP CONSTRAINT IF EXISTS review_comments_blocking_not_rejectable_check;

-- NOT VALID: enforced for every INSERT/UPDATE from here on, but does not fail the
-- migration on a live DB that already holds a legacy `rejected` row on a blocking
-- verdict (exactly the incident this migration exists to prevent). Rewriting such
-- historical rows is a data decision for a human, not a schema migration.
ALTER TABLE public.review_comments
    ADD CONSTRAINT review_comments_blocking_not_rejectable_check
        CHECK (
            resolution_status <> 'rejected'
            OR watcher_verdict NOT IN ('valid_must_fix', 'needs_user_judgment')
        )
        NOT VALID;
