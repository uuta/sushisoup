ALTER TABLE pm_step_executions
    DROP CONSTRAINT pm_step_executions_step_kind_check,
    DROP CONSTRAINT pm_step_executions_check2;

ALTER TABLE pm_step_executions
    ADD CONSTRAINT pm_step_executions_step_kind_check CHECK (step_kind IN
        ('planning', 'review_selection', 'triage', 'fix_handoff', 'pr_preparation')),
    ADD CONSTRAINT pm_step_executions_parent_check CHECK (
        (step_kind = 'planning' AND source_review_execution_id IS NULL
                                AND parent_step_execution_id IS NULL)
        OR (step_kind = 'review_selection' AND parent_step_execution_id IS NOT NULL)
        OR (step_kind = 'triage' AND source_review_execution_id IS NOT NULL
                              AND parent_step_execution_id IS NULL)
        OR (step_kind IN ('fix_handoff', 'pr_preparation')
            AND source_review_execution_id IS NOT NULL
            AND parent_step_execution_id IS NOT NULL));

CREATE TABLE engineer_submissions (
    submission_id uuid PRIMARY KEY,
    agent_run_id uuid NOT NULL REFERENCES agent_runs(run_id),
    pm_step_execution_id uuid NOT NULL REFERENCES pm_step_executions(step_execution_id),
    run_generation uuid NOT NULL,
    base_sha text NOT NULL CHECK (base_sha ~ '^[0-9a-f]{40,64}$'),
    submitted_head_sha text NOT NULL CHECK (submitted_head_sha ~ '^[0-9a-f]{40,64}$'),
    result_kind text NOT NULL CHECK (result_kind IN
        ('candidate', 'blocked', 'failure', 'uncertainty')),
    verification_evidence jsonb NOT NULL CHECK (
        jsonb_typeof(verification_evidence) = 'object'
        AND verification_evidence <> '{}'::jsonb),
    details jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(details) = 'object'),
    payload_sha256 text NOT NULL CHECK (payload_sha256 ~ '^[0-9a-f]{64}$'),
    submitted_at timestamptz NOT NULL DEFAULT now(),
    acknowledged_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (agent_run_id, pm_step_execution_id, run_generation)
);

CREATE INDEX engineer_submissions_run_history
    ON engineer_submissions (agent_run_id, submitted_at);

CREATE FUNCTION reject_engineer_submission_change()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'engineer submissions are immutable evidence';
END;
$$;
CREATE TRIGGER engineer_submissions_immutable
BEFORE UPDATE OR DELETE ON engineer_submissions
FOR EACH ROW EXECUTE FUNCTION reject_engineer_submission_change();

ALTER TABLE review_executions
    ADD COLUMN candidate_submission_id uuid
        REFERENCES engineer_submissions(submission_id);
CREATE UNIQUE INDEX review_executions_candidate
    ON review_executions(candidate_submission_id)
    WHERE candidate_submission_id IS NOT NULL;

CREATE TABLE review_workflow_selections (
    selection_id uuid PRIMARY KEY,
    candidate_submission_id uuid NOT NULL UNIQUE
        REFERENCES engineer_submissions(submission_id),
    agent_run_id uuid NOT NULL REFERENCES agent_runs(run_id),
    pm_step_execution_id uuid NOT NULL UNIQUE
        REFERENCES pm_step_executions(step_execution_id),
    review_execution_id uuid NOT NULL UNIQUE,
    dedupe_key text NOT NULL CHECK (btrim(dedupe_key) <> ''),
    review_input jsonb NOT NULL CHECK (jsonb_typeof(review_input) = 'object'),
    input_sha256 text NOT NULL CHECK (input_sha256 ~ '^[0-9a-f]{64}$'),
    workflow_identifier text,
    workflow_version text,
    workflow_configuration jsonb CHECK (
        workflow_configuration IS NULL OR jsonb_typeof(workflow_configuration) = 'object'),
    selected_at timestamptz,
    dispatched_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (agent_run_id, dedupe_key),
    CHECK ((workflow_identifier IS NULL) = (selected_at IS NULL)),
    CHECK ((workflow_version IS NULL) = (selected_at IS NULL)),
    CHECK ((workflow_configuration IS NULL) = (selected_at IS NULL)),
    CHECK (dispatched_at IS NULL OR selected_at IS NOT NULL)
);

CREATE INDEX review_workflow_selections_pending
    ON review_workflow_selections (agent_run_id, selected_at, dispatched_at);

CREATE FUNCTION fence_review_workflow_selection_change()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (OLD.selection_id, OLD.candidate_submission_id, OLD.agent_run_id,
        OLD.pm_step_execution_id, OLD.review_execution_id, OLD.dedupe_key,
        OLD.review_input, OLD.input_sha256, OLD.created_at) IS DISTINCT FROM
       (NEW.selection_id, NEW.candidate_submission_id, NEW.agent_run_id,
        NEW.pm_step_execution_id, NEW.review_execution_id, NEW.dedupe_key,
        NEW.review_input, NEW.input_sha256, NEW.created_at) THEN
        RAISE EXCEPTION 'review selection identity and input are immutable';
    END IF;
    IF OLD.selected_at IS NOT NULL AND
       (OLD.workflow_identifier, OLD.workflow_version,
        OLD.workflow_configuration, OLD.selected_at) IS DISTINCT FROM
       (NEW.workflow_identifier, NEW.workflow_version,
        NEW.workflow_configuration, NEW.selected_at) THEN
        RAISE EXCEPTION 'selected review workflow is immutable';
    END IF;
    IF OLD.dispatched_at IS NOT NULL
       AND OLD.dispatched_at IS DISTINCT FROM NEW.dispatched_at THEN
        RAISE EXCEPTION 'review dispatch acknowledgment is immutable';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER review_workflow_selections_immutable
BEFORE UPDATE OR DELETE ON review_workflow_selections
FOR EACH ROW EXECUTE FUNCTION fence_review_workflow_selection_change();
