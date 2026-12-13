-- Separate an unconfirmed watcher signal from a final user-decision block and
-- make PM rejection of that signal evidence-backed and externally visible.

BEGIN;

ALTER TABLE public.review_comments
    ADD COLUMN IF NOT EXISTS initial_watcher_verdict text NULL,
    ADD COLUMN IF NOT EXISTS user_question text NULL,
    ADD COLUMN IF NOT EXISTS rejection_reply_id int8 NULL,
    ADD COLUMN IF NOT EXISTS rejection_reply_body_hash text NULL;

-- Migration 004 deliberately grandfathered legacy rejected/blocking rows with
-- this NOT VALID constraint. PostgreSQL still checks such a row when ANY column
-- is updated, so temporarily remove the exact guard while backfilling the new
-- audit column, then restore it unchanged below. The surrounding transaction
-- makes the sequence atomic if any later DDL fails.
ALTER TABLE public.review_comments
    DROP CONSTRAINT IF EXISTS review_comments_blocking_not_rejectable_check;

-- Preserve history conservatively: an old needs_user_judgment row remains that
-- way. Nothing blocking is rewritten to rejected or needs_pm_validation.
UPDATE public.review_comments
SET initial_watcher_verdict = watcher_verdict
WHERE initial_watcher_verdict IS NULL;

ALTER TABLE public.review_comments
    ADD CONSTRAINT review_comments_blocking_not_rejectable_check
        CHECK (
            resolution_status <> 'rejected'
            OR watcher_verdict NOT IN ('valid_must_fix', 'needs_user_judgment')
        )
        NOT VALID;

ALTER TABLE public.review_comments
    ALTER COLUMN initial_watcher_verdict SET NOT NULL;

ALTER TABLE public.review_comments
    DROP CONSTRAINT IF EXISTS review_comments_watcher_verdict_check,
    DROP CONSTRAINT IF EXISTS review_comments_pm_decision_check,
    DROP CONSTRAINT IF EXISTS review_comments_initial_watcher_verdict_check;

ALTER TABLE public.review_comments
    ADD CONSTRAINT review_comments_watcher_verdict_check
        CHECK (watcher_verdict = ANY (ARRAY[
            'needs_pm_validation',
            'valid_must_fix',
            'valid_optional',
            'invalid',
            'needs_user_judgment'
        ])),
    ADD CONSTRAINT review_comments_initial_watcher_verdict_check
        CHECK (initial_watcher_verdict = ANY (ARRAY[
            'needs_pm_validation',
            'valid_must_fix',
            'valid_optional',
            'invalid',
            'needs_user_judgment'
        ])),
    -- needs_pm_validation is a watcher observation, never a PM decision.
    ADD CONSTRAINT review_comments_pm_decision_check
        CHECK (
            pm_decision IS NULL OR
            pm_decision = ANY (ARRAY[
                'valid_must_fix',
                'valid_optional',
                'invalid',
                'needs_user_judgment'
            ])
        );

CREATE OR REPLACE FUNCTION public.prevent_initial_review_comment_verdict_change()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.initial_watcher_verdict IS DISTINCT FROM OLD.initial_watcher_verdict THEN
        RAISE EXCEPTION 'initial_watcher_verdict is immutable';
    END IF;
    IF OLD.pm_decision = 'valid_must_fix'
       AND (
           NEW.pm_decision IS NULL
           OR NEW.pm_decision NOT IN ('valid_must_fix', 'needs_user_judgment')
       ) THEN
        RAISE EXCEPTION 'confirmed valid_must_fix cannot be downgraded';
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS review_comments_preserve_initial_watcher_verdict
    ON public.review_comments;
CREATE TRIGGER review_comments_preserve_initial_watcher_verdict
BEFORE UPDATE OF initial_watcher_verdict, pm_decision ON public.review_comments
FOR EACH ROW
EXECUTE FUNCTION public.prevent_initial_review_comment_verdict_change();

ALTER TABLE public.review_comments
    DROP CONSTRAINT IF EXISTS review_comments_pm_rejection_evidence_check,
    DROP CONSTRAINT IF EXISTS review_comments_user_judgment_question_check,
    DROP CONSTRAINT IF EXISTS review_comments_pm_must_fix_evidence_check;

-- NOT VALID preserves legacy rows exactly as written while making every new
-- insert/update fail closed. Existing blocking rows are never converted.
ALTER TABLE public.review_comments
    ADD CONSTRAINT review_comments_pm_must_fix_evidence_check
        CHECK (
            initial_watcher_verdict <> 'needs_pm_validation'
            OR resolution_status <> 'unresolved'
            OR pm_decision IS NULL
            OR (
                pm_decision = 'valid_must_fix'
                AND verification_summary IS NOT NULL
                AND btrim(verification_summary) <> ''
                AND jsonb_array_length(verification_refs) > 0
            )
        ) NOT VALID,
    ADD CONSTRAINT review_comments_pm_rejection_evidence_check
        CHECK (
            resolution_status <> 'rejected'
            OR initial_watcher_verdict <> 'needs_pm_validation'
            OR (
                pm_decision IS NOT NULL
                AND pm_decision IN ('invalid', 'valid_optional')
                AND verification_summary IS NOT NULL
                AND btrim(verification_summary) <> ''
                AND jsonb_array_length(verification_refs) > 0
                AND jsonb_path_exists(
                    verification_refs,
                    '$[*] ? (@.type() == "string" && @ != "")'
                )
                AND (
                    source <> 'inline_review'
                    OR (
                        rejection_reply_id IS NOT NULL
                        AND rejection_reply_id > 0
                        AND rejection_reply_body_hash IS NOT NULL
                        AND btrim(rejection_reply_body_hash) <> ''
                    )
                )
            )
        ) NOT VALID,
    ADD CONSTRAINT review_comments_user_judgment_question_check
        CHECK (
            resolution_status <> 'needs_user_judgment'
            OR initial_watcher_verdict <> 'needs_pm_validation'
            OR (
                pm_decision IS NOT NULL
                AND pm_decision = 'needs_user_judgment'
                AND user_question IS NOT NULL
                AND btrim(user_question) <> ''
            )
        ) NOT VALID;

COMMIT;
