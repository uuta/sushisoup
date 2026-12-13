BEGIN;

ALTER TABLE public.review_comments
    DROP CONSTRAINT IF EXISTS review_comments_pm_rejection_evidence_check;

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
                    )
                )
            )
        ) NOT VALID;

ALTER TABLE public.review_comments
    DROP CONSTRAINT IF EXISTS review_comments_superseded_pm_decision_check,
    DROP COLUMN IF EXISTS superseded_pm_decision,
    DROP COLUMN IF EXISTS rejection_reply_author_login;

COMMIT;
