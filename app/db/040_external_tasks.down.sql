BEGIN;
LOCK TABLE agent_runs IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM agent_runs WHERE source_repository <> '') THEN
        RAISE EXCEPTION 'cannot downgrade while external runs exist';
    END IF;
END
$$;
CREATE UNIQUE INDEX agent_runs_repository_issue_base_key
    ON agent_runs (repository_full_name, github_issue_number, parent_branch);
DROP INDEX agent_runs_repository_source_issue_base_key;
ALTER TABLE agent_runs DROP CONSTRAINT agent_runs_approved_task_check,
    DROP COLUMN source_repository, DROP COLUMN approved_task;
COMMIT;
