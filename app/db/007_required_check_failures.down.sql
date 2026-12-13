BEGIN;

DROP TABLE IF EXISTS public.required_check_failures;

ALTER TABLE public.agent_runs
    DROP CONSTRAINT IF EXISTS agent_runs_ci_retry_attempts_check,
    DROP CONSTRAINT IF EXISTS agent_runs_ci_fix_attempts_check,
    DROP COLUMN IF EXISTS ci_retry_attempts,
    DROP COLUMN IF EXISTS ci_fix_attempts;

COMMIT;
