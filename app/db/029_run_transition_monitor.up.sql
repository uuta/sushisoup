BEGIN;
-- No policy lives in the database: callers supply the table from transitions.go.
CREATE FUNCTION observe_run_transition(previous text, next_status text, policy jsonb)
RETURNS text LANGUAGE plpgsql AS $$
BEGIN
    IF previous IS DISTINCT FROM next_status
       AND NOT COALESCE((policy -> COALESCE(previous, '')) ? next_status, false) THEN
        RAISE LOG 'uuter unlisted run transition: % -> % (observation only)', previous, next_status;
    END IF;
    RETURN next_status;
END;
$$;
CREATE TABLE run_transition_monitor (activated_at timestamptz NOT NULL);
INSERT INTO run_transition_monitor VALUES (clock_timestamp());
COMMIT;
