ALTER TABLE agent_runs
    ADD COLUMN local_review_budget_cycle integer NOT NULL DEFAULT 1,
    ADD COLUMN local_review_fix_rounds_used integer NOT NULL DEFAULT 0,
    ADD CONSTRAINT agent_runs_local_review_budget_check CHECK (
        local_review_budget_cycle > 0
        AND local_review_fix_rounds_used BETWEEN 0 AND 3
    );

-- A local archive cannot be consulted safely during schema rollout. Existing
-- non-interactive runs therefore start fail-closed at the cap; a verified
-- human recovery may open a fresh DB cycle. Runs claimed after this migration
-- receive the column default of zero.
UPDATE agent_runs
SET local_review_fix_rounds_used = 3
WHERE metadata->>'review_backend' = 'noninteractive';

CREATE TABLE review_results (
    execution_id uuid PRIMARY KEY REFERENCES review_executions(execution_id) ON DELETE CASCADE,
    review_mode text NOT NULL CHECK (review_mode IN ('initial', 'follow_up')),
    status text NOT NULL CHECK (status IN ('clean', 'fix_required', 'blocked')),
    blocker_kind text CHECK (blocker_kind IN ('verification', 'product', 'permission', 'budget')),
    summary text NOT NULL,
    result_sha256 text NOT NULL CHECK (result_sha256 ~ '^[0-9a-f]{64}$'),
    reviewed_diff_bytes bigint NOT NULL CHECK (reviewed_diff_bytes >= 0),
    total_input_bytes bigint NOT NULL CHECK (total_input_bytes >= 0),
    model_call_count integer NOT NULL CHECK (model_call_count >= 0),
    floor_model_calls integer NOT NULL CHECK (floor_model_calls >= 0),
    optional_model_calls integer NOT NULL CHECK (optional_model_calls >= 0),
    manager_model_calls integer NOT NULL CHECK (manager_model_calls >= 0),
    queue_wait_seconds double precision NOT NULL CHECK (queue_wait_seconds >= 0),
    floor_runtime_seconds double precision NOT NULL CHECK (floor_runtime_seconds >= 0),
    optional_runtime_seconds double precision NOT NULL CHECK (optional_runtime_seconds >= 0),
    manager_runtime_seconds double precision NOT NULL CHECK (manager_runtime_seconds >= 0),
    total_runtime_seconds double precision NOT NULL CHECK (total_runtime_seconds >= 0),
    accepted_at timestamptz NOT NULL DEFAULT now(),
    applied_at timestamptz,
    next_step text NOT NULL DEFAULT 'pending' CHECK (next_step IN
        ('pending', 'fix', 'open_pr', 'blocked', 'stale')),
    budget_cycle integer,
    fix_rounds_used integer,
    CHECK ((status = 'blocked') = (blocker_kind IS NOT NULL)),
    CHECK ((budget_cycle IS NULL) = (fix_rounds_used IS NULL)),
    CHECK (budget_cycle IS NULL OR budget_cycle > 0),
    CHECK (fix_rounds_used IS NULL OR fix_rounds_used BETWEEN 0 AND 3)
);

CREATE TABLE review_result_lenses (
    execution_id uuid NOT NULL REFERENCES review_results(execution_id) ON DELETE CASCADE,
    lens text NOT NULL CHECK (btrim(lens) <> ''),
    tier text NOT NULL CHECK (tier IN ('floor', 'optional')),
    launch_state text NOT NULL CHECK (launch_state IN ('launched', 'skipped')),
    reason text NOT NULL CHECK (btrim(reason) <> ''),
    input_bytes bigint CHECK (input_bytes IS NULL OR input_bytes >= 0),
    PRIMARY KEY (execution_id, lens)
);

CREATE TABLE review_result_verifications (
    execution_id uuid NOT NULL REFERENCES review_results(execution_id) ON DELETE CASCADE,
    ordinal integer NOT NULL CHECK (ordinal >= 0),
    verification text NOT NULL,
    PRIMARY KEY (execution_id, ordinal)
);

CREATE TABLE review_finding_dispositions (
    execution_id uuid NOT NULL REFERENCES review_results(execution_id) ON DELETE CASCADE,
    candidate_id text NOT NULL CHECK (candidate_id ~ '^sha256:[0-9a-f]{64}$'),
    source_lenses text[] NOT NULL CHECK (cardinality(source_lenses) > 0),
    disposition text NOT NULL CHECK (disposition IN
        ('accepted_must_fix', 'accepted_optional', 'rejected', 'escalated')),
    reason text NOT NULL CHECK (btrim(reason) <> ''),
    result_finding_sha256 text CHECK (result_finding_sha256 ~ '^sha256:[0-9a-f]{64}$'),
    finding_ordinal integer,
    finding_id text,
    title text,
    description text,
    location text,
    severity text,
    evidence text,
    contract text,
    result_finding_id text,
    result_title text,
    result_description text,
    result_location text,
    result_severity text,
    result_evidence text,
    result_contract text,
    PRIMARY KEY (execution_id, candidate_id),
    CHECK ((disposition IN ('accepted_must_fix', 'accepted_optional')) =
           (result_finding_sha256 IS NOT NULL)),
    CHECK ((result_finding_sha256 IS NULL) = (finding_ordinal IS NULL)),
    CHECK ((result_finding_sha256 IS NULL) = (result_finding_id IS NULL)),
    CHECK (finding_ordinal IS NULL OR finding_ordinal >= 0)
);

CREATE INDEX review_results_current_step_idx
    ON review_results (next_step, applied_at);
