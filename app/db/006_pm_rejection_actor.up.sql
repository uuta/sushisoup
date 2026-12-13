-- Bind inline rejection evidence to the authenticated PM GitHub actor.

BEGIN;

ALTER TABLE public.review_comments
    ADD COLUMN IF NOT EXISTS rejection_reply_author_login text NULL,
    ADD COLUMN IF NOT EXISTS superseded_pm_decision text NULL;

ALTER TABLE public.review_comments
    ADD CONSTRAINT review_comments_superseded_pm_decision_check
        CHECK (
            superseded_pm_decision IS NULL
            OR superseded_pm_decision IN ('invalid', 'valid_optional')
        );

ALTER TABLE public.review_comments
    DROP CONSTRAINT IF EXISTS review_comments_pm_rejection_evidence_check;

-- NOT VALID preserves pre-006 decisions for conservative read-time
-- reconciliation while requiring every new/updated inline rejection to carry
-- the author identity verified against GitHub by the PM recorder.
ALTER TABLE public.review_comments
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
                        AND rejection_reply_author_login IS NOT NULL
                        AND btrim(rejection_reply_author_login) <> ''
                    )
                )
            )
        ) NOT VALID;

COMMIT;
