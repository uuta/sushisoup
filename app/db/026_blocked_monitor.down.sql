BEGIN;
DROP TRIGGER run_status_history_capture_blocked ON run_status_history;
DROP FUNCTION capture_blocked_monitor_event();
DROP INDEX run_status_history_blocked_monitor_idx;
ALTER TABLE run_status_history DROP COLUMN pr_number, DROP COLUMN block_reason;
COMMIT;
