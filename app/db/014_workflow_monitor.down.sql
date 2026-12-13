BEGIN;

DROP TABLE IF EXISTS monitor_notifications;
DROP TRIGGER IF EXISTS run_status_history_no_truncate ON run_status_history;
DROP TRIGGER IF EXISTS run_status_history_append_only ON run_status_history;
DROP FUNCTION IF EXISTS reject_run_status_history_mutation();
DROP TRIGGER IF EXISTS agent_runs_record_status_history ON agent_runs;
DROP FUNCTION IF EXISTS record_agent_run_status_history();
DROP TABLE IF EXISTS run_status_history;

COMMIT;
