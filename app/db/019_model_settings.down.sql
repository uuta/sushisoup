ALTER TABLE agent_runs DROP COLUMN engineer_effort, DROP COLUMN engineer_model, DROP COLUMN engineer_engine;
ALTER TABLE pm_step_executions DROP COLUMN effort, DROP COLUMN model, DROP COLUMN engine;
DROP TABLE model_role_settings;
DROP TABLE model_catalog;
