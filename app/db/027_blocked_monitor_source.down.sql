BEGIN;
DROP TRIGGER run_status_history_capture_blocked_source ON run_status_history;
DROP FUNCTION capture_blocked_monitor_source();
DROP TRIGGER agent_runs_clear_inactive_block_source ON agent_runs;
DROP FUNCTION clear_inactive_block_source();
ALTER TABLE run_status_history DROP COLUMN block_source;
ALTER TABLE agent_runs DROP COLUMN block_source;
COMMIT;
