DROP TABLE IF EXISTS public.run_phases;

DROP INDEX IF EXISTS public.agent_runs_status_lease_idx;

ALTER TABLE public.agent_runs
    DROP CONSTRAINT IF EXISTS agent_runs_status_check,
    DROP CONSTRAINT IF EXISTS agent_runs_pr_status_number_check,
    DROP CONSTRAINT IF EXISTS agent_runs_block_reason_check;

ALTER TABLE public.agent_runs
    RENAME COLUMN status TO phase;

ALTER TABLE public.agent_runs
    ADD COLUMN engineer_pane text,
    ADD COLUMN reviewer_pane text,
    ALTER COLUMN phase SET DEFAULT 'claimed',
    ALTER COLUMN phase SET NOT NULL;

ALTER TABLE public.agent_runs
    ADD CONSTRAINT agent_runs_phase_check
        CHECK (phase IN (
            'claimed',
            'pm_started',
            'engineering',
            'reviewing',
            'fixing',
            'pr_open',
            'pr_watching',
            'ready_to_merge',
            'blocked',
            'done',
            'cancelled'
        )),
    ADD CONSTRAINT agent_runs_pr_phase_number_check
        CHECK (
            phase NOT IN ('pr_open', 'pr_watching', 'ready_to_merge')
            OR pr_number IS NOT NULL
        ),
    ADD CONSTRAINT agent_runs_block_reason_check
        CHECK (
            (phase <> 'blocked' AND (block_reason IS NULL OR btrim(block_reason) <> ''))
            OR (phase = 'blocked' AND block_reason IS NOT NULL AND btrim(block_reason) <> '')
        ),
    ADD CONSTRAINT agent_runs_engineer_pane_check
        CHECK (engineer_pane IS NULL OR btrim(engineer_pane) <> ''),
    ADD CONSTRAINT agent_runs_reviewer_pane_check
        CHECK (reviewer_pane IS NULL OR btrim(reviewer_pane) <> '');

CREATE INDEX agent_runs_phase_lease_idx
    ON public.agent_runs (phase, lease_until);
