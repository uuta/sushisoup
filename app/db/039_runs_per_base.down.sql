BEGIN;
-- Creating the original unique index fails atomically if an issue has siblings.
CREATE UNIQUE INDEX agent_runs_repository_issue_key
    ON agent_runs (repository_full_name, github_issue_number);
DROP INDEX agent_runs_repository_issue_base_key;
COMMIT;
