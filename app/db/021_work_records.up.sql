CREATE TABLE work_records (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    producer text NOT NULL,
    repository text NOT NULL,
    issue_number integer NOT NULL,
    pr_number integer,
    base_sha text,
    head_sha text,
    agent_run_id uuid UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE issue_snapshots (
    work_record_id uuid NOT NULL REFERENCES work_records(id),
    run_generation uuid NOT NULL,
    title text NOT NULL,
    body text NOT NULL,
    labels jsonb NOT NULL CHECK (jsonb_typeof(labels) = 'array'),
    state text NOT NULL,
    last_edited_at timestamptz,
    captured_at timestamptz NOT NULL DEFAULT now(),
    payload_sha256 text NOT NULL CHECK (payload_sha256 ~ '^[0-9a-f]{64}$'),
    PRIMARY KEY (work_record_id, run_generation)
);

CREATE FUNCTION reject_issue_snapshot_change()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'issue snapshots are immutable';
END;
$$;

CREATE TRIGGER issue_snapshots_immutable
BEFORE UPDATE OR DELETE ON issue_snapshots
FOR EACH ROW EXECUTE FUNCTION reject_issue_snapshot_change();
