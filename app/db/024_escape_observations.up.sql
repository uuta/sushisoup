CREATE TABLE escape_observations (
    work_record_id uuid NOT NULL REFERENCES work_records(id),
    kind text NOT NULL CHECK (kind IN ('revert','dropped_merge','issue_reopened','follow_up')),
    observed_at timestamptz NOT NULL,
    evidence_url text NOT NULL CHECK (length(evidence_url) > 0),
    evidence_commit_sha text CHECK (evidence_commit_sha ~ '^[0-9a-f]{40}$'),
    PRIMARY KEY (work_record_id, kind, evidence_url)
);

CREATE FUNCTION reject_escape_observation_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'escape observations are immutable';
END;
$$;
CREATE TRIGGER escape_observations_immutable BEFORE UPDATE OR DELETE ON escape_observations
FOR EACH ROW EXECUTE FUNCTION reject_escape_observation_change();
CREATE TRIGGER escape_observations_no_truncate BEFORE TRUNCATE ON escape_observations
FOR EACH STATEMENT EXECUTE FUNCTION reject_escape_observation_change();

CREATE FUNCTION guard_escape_observation_window() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE closed timestamptz;
BEGIN
    SELECT window_closed_at INTO closed FROM merge_records
    WHERE work_record_id = NEW.work_record_id FOR UPDATE;
    IF NOT FOUND OR closed IS NOT NULL THEN
        RAISE EXCEPTION 'escape observation requires an open merge window';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER escape_observations_open_window BEFORE INSERT ON escape_observations
FOR EACH ROW EXECUTE FUNCTION guard_escape_observation_window();
