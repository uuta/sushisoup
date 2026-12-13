BEGIN;

-- Notification provenance, not workflow control. Existing history is untouched.
ALTER TABLE agent_runs ADD COLUMN block_source text;
ALTER TABLE run_status_history ADD COLUMN block_source text;

CREATE FUNCTION clear_inactive_block_source()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status <> 'blocked' THEN
        NEW.block_source := NULL;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER agent_runs_clear_inactive_block_source
BEFORE INSERT OR UPDATE ON agent_runs
FOR EACH ROW EXECUTE FUNCTION clear_inactive_block_source();

CREATE FUNCTION capture_blocked_monitor_source()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.new_status = 'blocked'
       AND NEW.previous_status IS DISTINCT FROM 'blocked'
       AND NEW.event_kind <> 'baseline' THEN
        SELECT r.block_source INTO NEW.block_source
        FROM agent_runs r WHERE r.run_id = NEW.agent_run_id;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER run_status_history_capture_blocked_source
BEFORE INSERT ON run_status_history
FOR EACH ROW EXECUTE FUNCTION capture_blocked_monitor_source();

COMMIT;
