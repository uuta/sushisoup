BEGIN;
LOCK TABLE agent_runs IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM agent_runs WHERE source_repository IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot remove external source identity while external runs exist';
    END IF;
END;
$$;
DROP INDEX agent_runs_repository_issue_base_key;
CREATE UNIQUE INDEX agent_runs_repository_issue_base_key
    ON agent_runs (repository_full_name, github_issue_number, parent_branch);
ALTER TABLE agent_runs DROP COLUMN source_repository;
COMMIT;
