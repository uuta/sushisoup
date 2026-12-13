-- Refuse downgrade if the fourth/fifth round has been used; never erase or
-- clamp recorded budgets to make old code appear safe.
BEGIN;
ALTER TABLE agent_runs DROP CONSTRAINT agent_runs_local_review_budget_check;
ALTER TABLE agent_runs ADD CONSTRAINT agent_runs_local_review_budget_check
    CHECK (local_review_budget_cycle > 0 AND local_review_fix_rounds_used BETWEEN 0 AND 3);
ALTER TABLE review_results DROP CONSTRAINT review_results_fix_rounds_used_check;
ALTER TABLE review_results ADD CONSTRAINT review_results_fix_rounds_used_check
    CHECK (fix_rounds_used IS NULL OR fix_rounds_used BETWEEN 0 AND 3);
COMMIT;
