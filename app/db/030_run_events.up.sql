BEGIN;
CREATE TABLE run_events (
    event_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    agent_run_id uuid NOT NULL REFERENCES agent_runs(run_id),
    kind text NOT NULL CHECK (btrim(kind) <> ''),
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    actor text NOT NULL CHECK (btrim(actor) <> ''),
    generation uuid NOT NULL,
    payload jsonb NOT NULL
);
CREATE INDEX run_events_run_kind_recorded_idx
    ON run_events (agent_run_id, kind, recorded_at DESC, event_id DESC);
CREATE FUNCTION reject_run_events_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'run_events is append-only';
END;
$$;
CREATE TRIGGER run_events_append_only
BEFORE UPDATE OR DELETE ON run_events
FOR EACH ROW EXECUTE FUNCTION reject_run_events_mutation();
CREATE TRIGGER run_events_no_truncate
BEFORE TRUNCATE ON run_events
FOR EACH STATEMENT EXECUTE FUNCTION reject_run_events_mutation();
COMMIT;
