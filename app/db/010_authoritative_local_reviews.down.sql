DROP TABLE review_finding_dispositions;
DROP TABLE review_result_verifications;
DROP TABLE review_result_lenses;
DROP TABLE review_results;
ALTER TABLE agent_runs
    DROP CONSTRAINT agent_runs_local_review_budget_check,
    DROP COLUMN local_review_fix_rounds_used,
    DROP COLUMN local_review_budget_cycle;
