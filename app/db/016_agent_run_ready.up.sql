BEGIN;

ALTER TABLE agent_runs DROP CONSTRAINT agent_runs_status_check;
ALTER TABLE agent_runs ADD CONSTRAINT agent_runs_status_check CHECK (status IN (
    'ready', 'claimed', 'pm_started', 'engineering', 'reviewing', 'fixing',
    'pr_open', 'pr_watching', 'ready_to_merge', 'blocked', 'done', 'cancelled'
));

ALTER TABLE run_status_history DROP CONSTRAINT run_status_history_previous_status_check;
ALTER TABLE run_status_history DROP CONSTRAINT run_status_history_new_status_check;
ALTER TABLE run_status_history ADD CONSTRAINT run_status_history_previous_status_check
    CHECK (previous_status IS NULL OR previous_status IN (
        'ready', 'claimed', 'pm_started', 'engineering', 'reviewing', 'fixing',
        'pr_open', 'pr_watching', 'ready_to_merge', 'blocked', 'done', 'cancelled'
    ));
ALTER TABLE run_status_history ADD CONSTRAINT run_status_history_new_status_check
    CHECK (new_status IN (
        'ready', 'claimed', 'pm_started', 'engineering', 'reviewing', 'fixing',
        'pr_open', 'pr_watching', 'ready_to_merge', 'blocked', 'done', 'cancelled'
    ));

COMMIT;
