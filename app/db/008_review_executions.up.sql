CREATE TABLE review_executions (
    execution_id uuid PRIMARY KEY,
    agent_run_id uuid NOT NULL REFERENCES agent_runs(run_id) ON DELETE CASCADE,
    generation bigint NOT NULL CHECK (generation > 0),
    head_sha text NOT NULL CHECK (head_sha ~ '^[0-9a-f]{40,64}$'),
    request_sha256 text NOT NULL CHECK (request_sha256 ~ '^[0-9a-f]{64}$'),
    state text NOT NULL CHECK (state IN
        ('queued', 'running', 'publishing', 'completed', 'failed', 'uncertain', 'obsolete')),
    owner_token uuid,
    artifact_relative_path text NOT NULL,
    result_sha256 text CHECK (result_sha256 ~ '^[0-9a-f]{64}$'),
    error_code text,
    enqueued_at timestamptz NOT NULL DEFAULT now(),
    started_at timestamptz,
    deadline_at timestamptz NOT NULL,
    completed_at timestamptz,
    consumed_at timestamptz,
    events jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(events) = 'object'),
    UNIQUE (agent_run_id, generation),
    CHECK (artifact_relative_path = 'tmp/review-executions/' || execution_id::text),
    CHECK (state NOT IN ('publishing', 'completed') OR result_sha256 IS NOT NULL)
);
CREATE INDEX review_executions_pending ON review_executions(agent_run_id, state);
-- Only claims created after this migration may opt in. Legacy metadata was
-- unrestricted and must not be interpreted as a new backend selection.
UPDATE agent_runs SET metadata = metadata || '{"review_backend":"tmux"}'::jsonb;
