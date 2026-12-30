BEGIN;

CREATE UNIQUE INDEX agent_runs_repository_issue_base_key
    ON agent_runs (repository_full_name, github_issue_number, parent_branch);
DROP INDEX agent_runs_repository_issue_key;

COMMIT;
