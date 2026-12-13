BEGIN;

ALTER TABLE public.review_comments
    DROP CONSTRAINT IF EXISTS review_comments_pm_rejection_evidence_check,
    DROP CONSTRAINT IF EXISTS review_comments_user_judgment_question_check,
    DROP CONSTRAINT IF EXISTS review_comments_pm_must_fix_evidence_check,
    DROP CONSTRAINT IF EXISTS review_comments_initial_watcher_verdict_check;

DROP TRIGGER IF EXISTS review_comments_preserve_initial_watcher_verdict
    ON public.review_comments;
DROP FUNCTION IF EXISTS public.prevent_initial_review_comment_verdict_change();

ALTER TABLE public.review_comments
    DROP CONSTRAINT IF EXISTS review_comments_watcher_verdict_check,
    DROP CONSTRAINT IF EXISTS review_comments_pm_decision_check;

-- Restore the old conservative vocabulary without turning any blocking row
-- into a rejection. A new awaiting-validation rejection becomes unresolved
-- user judgment on rollback.
UPDATE public.review_comments
SET resolution_status = 'unresolved',
    resolved_at = NULL,
    pm_decision = NULL,
    addressed_by_commit_sha = NULL,
    verification_summary = NULL,
    verification_refs = '[]'::jsonb
WHERE watcher_verdict = 'needs_pm_validation'
  AND resolution_status = 'rejected';

UPDATE public.review_comments
SET watcher_verdict = 'needs_user_judgment'
WHERE watcher_verdict = 'needs_pm_validation';

ALTER TABLE public.review_comments
    ADD CONSTRAINT review_comments_watcher_verdict_check
        CHECK (watcher_verdict = ANY (ARRAY[
            'valid_must_fix', 'valid_optional', 'invalid', 'needs_user_judgment'
        ])) NOT VALID,
    ADD CONSTRAINT review_comments_pm_decision_check
        CHECK (
            pm_decision IS NULL OR pm_decision = ANY (ARRAY[
                'valid_must_fix', 'valid_optional', 'invalid', 'needs_user_judgment'
            ])
        ) NOT VALID;

ALTER TABLE public.review_comments
    DROP COLUMN IF EXISTS rejection_reply_body_hash,
    DROP COLUMN IF EXISTS rejection_reply_id,
    DROP COLUMN IF EXISTS user_question,
    DROP COLUMN IF EXISTS initial_watcher_verdict;

COMMIT;
