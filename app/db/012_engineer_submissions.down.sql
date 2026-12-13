DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM review_workflow_selections)
       OR EXISTS (SELECT 1 FROM engineer_submissions) THEN
        RAISE EXCEPTION
            'refusing to remove durable Engineer submission/review selection history';
    END IF;
END;
$$;

DROP TRIGGER IF EXISTS review_workflow_selections_immutable
    ON review_workflow_selections;
DROP FUNCTION IF EXISTS fence_review_workflow_selection_change();
DROP TRIGGER IF EXISTS engineer_submissions_immutable ON engineer_submissions;
DROP FUNCTION IF EXISTS reject_engineer_submission_change();
DROP TABLE IF EXISTS review_workflow_selections;
DROP INDEX IF EXISTS review_executions_candidate;
ALTER TABLE review_executions DROP COLUMN IF EXISTS candidate_submission_id;
DROP TABLE IF EXISTS engineer_submissions;

ALTER TABLE pm_step_executions
    DROP CONSTRAINT IF EXISTS pm_step_executions_parent_check,
    DROP CONSTRAINT IF EXISTS pm_step_executions_step_kind_check;

ALTER TABLE pm_step_executions
    ADD CONSTRAINT pm_step_executions_step_kind_check CHECK (step_kind IN
        ('planning', 'triage', 'fix_handoff', 'pr_preparation')),
    ADD CONSTRAINT pm_step_executions_check2 CHECK (
        (step_kind = 'planning' AND source_review_execution_id IS NULL
                                AND parent_step_execution_id IS NULL)
        OR (step_kind = 'triage' AND source_review_execution_id IS NOT NULL
                              AND parent_step_execution_id IS NULL)
        OR (step_kind IN ('fix_handoff', 'pr_preparation')
            AND source_review_execution_id IS NOT NULL
            AND parent_step_execution_id IS NOT NULL));
