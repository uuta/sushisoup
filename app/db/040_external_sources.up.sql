BEGIN;
ALTER TABLE agent_runs ADD COLUMN source_repository text;
DROP INDEX agent_runs_repository_issue_base_key;
CREATE UNIQUE INDEX agent_runs_repository_issue_base_key
    ON agent_runs (repository_full_name, github_issue_number, parent_branch, source_repository)
    NULLS NOT DISTINCT;
COMMIT;
