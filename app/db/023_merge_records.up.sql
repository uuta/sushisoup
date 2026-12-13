CREATE TABLE merge_records (
    work_record_id uuid PRIMARY KEY REFERENCES work_records(id),
    merged_at timestamptz NOT NULL,
    merged_by text,
    merge_commit_sha text NOT NULL CHECK (merge_commit_sha ~ '^[0-9a-f]{40}$'),
    landing_shas text[] NOT NULL CHECK (cardinality(landing_shas) > 0),
    merge_method text NOT NULL CHECK (merge_method IN ('merge','squash','rebase')),
    base_branch text NOT NULL,
    observed_at timestamptz NOT NULL,
    escape_window_days integer NOT NULL DEFAULT 7 CHECK (escape_window_days > 0),
    window_ends_at timestamptz NOT NULL,
    window_closed_at timestamptz,
    CHECK (window_ends_at = merged_at + escape_window_days * interval '24 hours')
);

CREATE FUNCTION reject_merge_record_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF (to_jsonb(NEW) - 'window_closed_at') = (to_jsonb(OLD) - 'window_closed_at') THEN
            RETURN NEW;
        END IF;
    END IF;
    RAISE EXCEPTION 'merge records are immutable except window_closed_at';
END;
$$;
CREATE TRIGGER merge_records_immutable BEFORE UPDATE OR DELETE ON merge_records
FOR EACH ROW EXECUTE FUNCTION reject_merge_record_change();
CREATE TRIGGER merge_records_no_truncate BEFORE TRUNCATE ON merge_records
FOR EACH STATEMENT EXECUTE FUNCTION reject_merge_record_change();
