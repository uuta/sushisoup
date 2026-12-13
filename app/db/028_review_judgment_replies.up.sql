BEGIN;

ALTER TABLE review_comments
    ADD COLUMN user_question_reply_id bigint,
    ADD COLUMN runner_reply_ids jsonb NOT NULL DEFAULT '[]'::jsonb;

-- Historical questions have no trustworthy anchor. Do not guess one or update
-- grandfathered review rows; the existing verified rejection ID remains readable.
COMMIT;
