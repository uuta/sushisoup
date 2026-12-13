DROP TRIGGER IF EXISTS agent_runs_finite_effect_fence ON agent_runs;
DROP FUNCTION IF EXISTS reject_agent_run_change_during_finite_effect();
DROP TABLE IF EXISTS public.pm_step_executions;
DROP TRIGGER IF EXISTS agent_runs_orchestration_mode_immutable ON agent_runs;
DROP FUNCTION IF EXISTS reject_agent_run_orchestration_mode_change();
ALTER TABLE agent_runs DROP CONSTRAINT IF EXISTS agent_runs_orchestration_mode_check;
ALTER TABLE agent_runs DROP CONSTRAINT IF EXISTS agent_runs_orchestration_generation_check;
UPDATE agent_runs SET metadata = metadata - 'orchestration_mode' - 'orchestration_generation';
