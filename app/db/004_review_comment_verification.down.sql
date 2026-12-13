ALTER TABLE public.review_comments
    DROP CONSTRAINT IF EXISTS review_comments_blocking_not_rejectable_check;

ALTER TABLE public.review_comments
    DROP COLUMN IF EXISTS original_created_at;
