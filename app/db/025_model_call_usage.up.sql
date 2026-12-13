CREATE TABLE model_call_usage (
    work_record_id uuid NOT NULL REFERENCES work_records(id),
    run_generation uuid NOT NULL,
    source text NOT NULL CHECK (source IN ('pm','review')),
    source_execution_id uuid NOT NULL,
    call_name text NOT NULL,
    attempt integer NOT NULL CHECK (attempt > 0),
    engine text NOT NULL CHECK (engine IN ('codex','claude')),
    model text NOT NULL,
    effort text NOT NULL,
    input_fresh bigint NOT NULL CHECK (input_fresh >= 0),
    cache_read bigint NOT NULL CHECK (cache_read >= 0),
    cache_write bigint NOT NULL CHECK (cache_write >= 0),
    output bigint NOT NULL CHECK (output >= 0),
    reasoning bigint CHECK (reasoning >= 0 AND reasoning <= output),
    outcome text NOT NULL CHECK (outcome IN ('completed','failed')),
    observed_at timestamptz NOT NULL,
    PRIMARY KEY (source,source_execution_id,call_name,attempt)
);
