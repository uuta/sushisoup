BEGIN;

LOCK TABLE agent_runs IN SHARE MODE;
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM agent_runs
        GROUP BY repository_full_name, github_issue_number
        HAVING count(*) > 1
    ) THEN
        RAISE EXCEPTION 'cannot roll back migration 039 while an issue has several runs';
    END IF;
END
$$;

CREATE UNIQUE INDEX agent_runs_repository_issue_key
    ON agent_runs (repository_full_name, github_issue_number);
DROP INDEX agent_runs_repository_issue_base_key;

COMMIT;
