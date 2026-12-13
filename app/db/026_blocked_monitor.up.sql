BEGIN;

-- NULL marks history predating this feature. Never backfill old blocked runs.
ALTER TABLE run_status_history ADD COLUMN block_reason text;
ALTER TABLE run_status_history ADD COLUMN pr_number integer;

CREATE FUNCTION capture_blocked_monitor_event()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.new_status = 'blocked'
       AND NEW.previous_status IS DISTINCT FROM 'blocked'
       AND NEW.event_kind <> 'baseline' THEN
        SELECT COALESCE(r.block_reason, ''), r.pr_number
        INTO NEW.block_reason, NEW.pr_number
        FROM agent_runs r WHERE r.run_id = NEW.agent_run_id;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER run_status_history_capture_blocked
BEFORE INSERT ON run_status_history
FOR EACH ROW EXECUTE FUNCTION capture_blocked_monitor_event();

CREATE INDEX run_status_history_blocked_monitor_idx
ON run_status_history (history_id) WHERE block_reason IS NOT NULL;

COMMIT;
