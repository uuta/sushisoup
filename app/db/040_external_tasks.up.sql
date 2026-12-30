BEGIN;
ALTER TABLE agent_runs
    ADD COLUMN source_repository text NOT NULL DEFAULT '',
    ADD COLUMN approved_task jsonb,
    ADD CONSTRAINT agent_runs_approved_task_check
        CHECK ((source_repository = '') = (approved_task IS NULL));
CREATE UNIQUE INDEX agent_runs_repository_source_issue_base_key
    ON agent_runs (repository_full_name, source_repository, github_issue_number, parent_branch);
DROP INDEX agent_runs_repository_issue_base_key;
COMMIT;
