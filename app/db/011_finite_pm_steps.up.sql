-- Rows which existed before this migration keep their original persistent-PM
-- contract. New claims write finite_steps explicitly through acquire_claim.
UPDATE agent_runs
SET metadata = metadata || jsonb_build_object(
    'orchestration_mode', 'legacy_pm',
    'orchestration_generation', gen_random_uuid()::text
);

ALTER TABLE agent_runs ADD CONSTRAINT agent_runs_orchestration_mode_check
    CHECK ((metadata->>'orchestration_mode' IN ('legacy_pm', 'finite_steps')) IS TRUE);

ALTER TABLE agent_runs ADD CONSTRAINT agent_runs_orchestration_generation_check
    CHECK ((COALESCE(metadata->>'orchestration_generation', '')
        ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$') IS TRUE);

CREATE FUNCTION reject_agent_run_orchestration_mode_change()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.metadata->>'orchestration_mode'
       IS DISTINCT FROM NEW.metadata->>'orchestration_mode' THEN
        RAISE EXCEPTION 'agent_runs orchestration_mode is immutable within a run';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER agent_runs_orchestration_mode_immutable
BEFORE UPDATE ON agent_runs
FOR EACH ROW EXECUTE FUNCTION reject_agent_run_orchestration_mode_change();

CREATE TABLE pm_step_executions (
    step_execution_id uuid PRIMARY KEY,
    agent_run_id uuid NOT NULL REFERENCES agent_runs(run_id) ON DELETE CASCADE,
    run_generation uuid NOT NULL,
    step_kind text NOT NULL CHECK (step_kind IN
        ('planning', 'triage', 'fix_handoff', 'pr_preparation')),
    source_review_execution_id uuid REFERENCES review_executions(execution_id),
    parent_step_execution_id uuid REFERENCES pm_step_executions(step_execution_id),
    dedupe_key text NOT NULL CHECK (btrim(dedupe_key) <> ''),
    input_sha256 text NOT NULL CHECK (input_sha256 ~ '^[0-9a-f]{64}$'),
    input jsonb NOT NULL CHECK (jsonb_typeof(input) = 'object'),
    state text NOT NULL CHECK (state IN
        ('queued', 'running', 'completed', 'failed', 'uncertain')),
    owner_token uuid,
    process_pid integer CHECK (process_pid IS NULL OR process_pid > 0),
    process_group_id integer CHECK (process_group_id IS NULL OR process_group_id > 0),
    deadline_at timestamptz NOT NULL,
    enqueued_at timestamptz NOT NULL DEFAULT now(),
    started_at timestamptz,
    completed_at timestamptz,
    result jsonb CHECK (result IS NULL OR jsonb_typeof(result) = 'object'),
    result_sha256 text CHECK (result_sha256 ~ '^[0-9a-f]{64}$'),
    error_code text,
    effect_state text NOT NULL DEFAULT 'pending' CHECK (effect_state IN
        ('pending', 'applying', 'applied', 'uncertain')),
    effect_started_at timestamptz,
    effect_applied_at timestamptz,
    effect_process_pid integer CHECK (effect_process_pid IS NULL OR effect_process_pid > 0),
    effect_process_group_id integer CHECK (
        effect_process_group_id IS NULL OR effect_process_group_id > 0),
    effect_deadline_at timestamptz,
    effect_process_completed_at timestamptz,
    UNIQUE (agent_run_id, step_kind, dedupe_key),
    CHECK ((process_pid IS NULL) = (process_group_id IS NULL)),
    CHECK ((effect_process_pid IS NULL) = (effect_process_group_id IS NULL)),
    CHECK ((step_kind = 'planning' AND source_review_execution_id IS NULL
                                  AND parent_step_execution_id IS NULL)
        OR (step_kind = 'triage' AND source_review_execution_id IS NOT NULL
                                AND parent_step_execution_id IS NULL)
        OR (step_kind IN ('fix_handoff', 'pr_preparation')
            AND source_review_execution_id IS NOT NULL
            AND parent_step_execution_id IS NOT NULL)),
    CHECK (state <> 'completed' OR
        (result IS NOT NULL AND result_sha256 IS NOT NULL AND completed_at IS NOT NULL)),
    CHECK (effect_state = 'pending' OR state IN ('completed', 'failed', 'uncertain'))
);

CREATE INDEX pm_step_executions_pending
    ON pm_step_executions (state, deadline_at, enqueued_at);

CREATE FUNCTION reject_agent_run_change_during_finite_effect()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (OLD.status, OLD.runner_id, OLD.machine_id,
        OLD.metadata->>'orchestration_generation') IS DISTINCT FROM
       (NEW.status, NEW.runner_id, NEW.machine_id,
        NEW.metadata->>'orchestration_generation')
       AND EXISTS (
           SELECT 1 FROM pm_step_executions s
           WHERE s.agent_run_id=OLD.run_id
             AND s.run_generation::text=OLD.metadata->>'orchestration_generation'
             AND s.effect_state='applying'
       ) THEN
        RAISE EXCEPTION 'agent run lifecycle is fenced by an applying finite effect';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER agent_runs_finite_effect_fence
BEFORE UPDATE ON agent_runs
FOR EACH ROW EXECUTE FUNCTION reject_agent_run_change_during_finite_effect();
