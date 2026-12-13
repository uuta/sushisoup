-- Follows Engineer submissions (012) and the five-round review budget (013).
BEGIN;

-- Append-only workflow observations.  agent_runs remains the only workflow
-- control table; these rows are written transactionally by a local trigger.
CREATE TABLE run_status_history (
    history_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    agent_run_id uuid NOT NULL REFERENCES agent_runs(run_id),
    -- clock_timestamp(), rather than transaction-start now(), preserves the
    -- actual serialization order when a concurrent UPDATE waits on this run.
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    previous_status text,
    new_status text NOT NULL,
    previous_orchestration_generation uuid,
    new_orchestration_generation uuid NOT NULL,
    event_kind text NOT NULL CHECK (
        event_kind IN ('initial', 'transition', 'reclaim', 'baseline')
    ),
    CHECK (previous_status IS NULL OR previous_status IN (
        'claimed', 'pm_started', 'engineering', 'reviewing', 'fixing',
        'pr_open', 'pr_watching', 'ready_to_merge', 'blocked', 'done', 'cancelled'
    )),
    CHECK (new_status IN (
        'claimed', 'pm_started', 'engineering', 'reviewing', 'fixing',
        'pr_open', 'pr_watching', 'ready_to_merge', 'blocked', 'done', 'cancelled'
    )),
    CHECK (
        (event_kind IN ('initial', 'baseline')
            AND previous_status IS NULL
            AND previous_orchestration_generation IS NULL)
        OR (event_kind = 'transition'
            AND previous_status IS DISTINCT FROM new_status
            AND previous_orchestration_generation = new_orchestration_generation)
        OR (event_kind = 'reclaim'
            AND previous_status IS NOT NULL
            AND previous_orchestration_generation IS DISTINCT FROM
                new_orchestration_generation)
    )
);

CREATE INDEX run_status_history_run_recorded_idx
    ON run_status_history (agent_run_id, recorded_at, history_id);

CREATE INDEX run_status_history_ready_to_merge_idx
    ON run_status_history (agent_run_id, recorded_at)
    WHERE new_status = 'ready_to_merge';

-- Exclude lifecycle writers through trigger installation and baseline capture.
-- golang-migrate applies this file transactionally, so writers either commit
-- before this lock (and are represented by the baseline) or after the trigger
-- is active; there is no unobserved interval between the two.
LOCK TABLE agent_runs IN SHARE ROW EXCLUSIVE MODE;

CREATE FUNCTION record_agent_run_status_history()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    old_generation uuid;
    new_generation uuid;
BEGIN
    new_generation := (NEW.metadata->>'orchestration_generation')::uuid;
    IF TG_OP = 'INSERT' THEN
        INSERT INTO run_status_history (
            agent_run_id, previous_status, new_status,
            previous_orchestration_generation, new_orchestration_generation,
            event_kind
        ) VALUES (
            NEW.run_id, NULL, NEW.status, NULL, new_generation, 'initial'
        );
        RETURN NEW;
    END IF;

    old_generation := (OLD.metadata->>'orchestration_generation')::uuid;
    -- One UPDATE produces at most one observation.  A generation change wins
    -- and is a reclaim event even when status changes in the same statement;
    -- both status values remain recorded, so no transition information is lost.
    IF old_generation IS DISTINCT FROM new_generation THEN
        INSERT INTO run_status_history (
            agent_run_id, previous_status, new_status,
            previous_orchestration_generation, new_orchestration_generation,
            event_kind
        ) VALUES (
            NEW.run_id, OLD.status, NEW.status, old_generation, new_generation,
            'reclaim'
        );
    ELSIF OLD.status IS DISTINCT FROM NEW.status THEN
        INSERT INTO run_status_history (
            agent_run_id, previous_status, new_status,
            previous_orchestration_generation, new_orchestration_generation,
            event_kind
        ) VALUES (
            NEW.run_id, OLD.status, NEW.status, old_generation, new_generation,
            'transition'
        );
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER agent_runs_record_status_history
AFTER INSERT OR UPDATE ON agent_runs
FOR EACH ROW EXECUTE FUNCTION record_agent_run_status_history();

-- Existing unresolved rows begin at one honest observation point.  The
-- baseline kind is provenance that tells duration readers all earlier time is
-- unknown; created_at/updated_at are deliberately not reused as transitions.
INSERT INTO run_status_history (
    agent_run_id, recorded_at, previous_status, new_status,
    previous_orchestration_generation, new_orchestration_generation, event_kind
)
SELECT run_id, clock_timestamp(), NULL, status, NULL,
       (metadata->>'orchestration_generation')::uuid, 'baseline'
FROM agent_runs
WHERE status NOT IN ('done', 'cancelled');

CREATE FUNCTION reject_run_status_history_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'run_status_history is append-only';
END;
$$;

CREATE TRIGGER run_status_history_append_only
BEFORE UPDATE OR DELETE ON run_status_history
FOR EACH ROW EXECUTE FUNCTION reject_run_status_history_mutation();

CREATE TRIGGER run_status_history_no_truncate
BEFORE TRUNCATE ON run_status_history
FOR EACH STATEMENT EXECUTE FUNCTION reject_run_status_history_mutation();

-- Delivery state is observational and intentionally separate from agent_runs.
CREATE TABLE monitor_notifications (
    notification_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    deduplication_key text NOT NULL UNIQUE CHECK (btrim(deduplication_key) <> ''),
    agent_run_id uuid NOT NULL REFERENCES agent_runs(run_id),
    orchestration_generation uuid NOT NULL,
    status_episode_id bigint REFERENCES run_status_history(history_id),
    rule text NOT NULL CHECK (btrim(rule) <> ''),
    threshold_level text NOT NULL CHECK (btrim(threshold_level) <> ''),
    threshold_seconds integer NOT NULL CHECK (threshold_seconds > 0),
    observed_seconds bigint NOT NULL CHECK (observed_seconds >= 0),
    partial boolean NOT NULL,
    message text NOT NULL CHECK (btrim(message) <> ''),
    runner_id text NOT NULL CHECK (btrim(runner_id) <> ''),
    machine_id text NOT NULL CHECK (btrim(machine_id) <> ''),
    delivery_state text NOT NULL DEFAULT 'pending' CHECK (
        delivery_state IN ('pending', 'sending', 'delivered', 'uncertain')
    ),
    attempt_count integer NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    first_attempted_at timestamptz,
    last_attempted_at timestamptz,
    delivered_at timestamptz,
    last_error text,
    created_at timestamptz NOT NULL DEFAULT now(),
    CHECK ((delivery_state = 'delivered') = (delivered_at IS NOT NULL)),
    CHECK (delivered_at IS NULL OR last_error IS NULL)
);

CREATE INDEX monitor_notifications_run_idx
    ON monitor_notifications (agent_run_id, created_at);
CREATE INDEX monitor_notifications_retry_idx
    ON monitor_notifications (runner_id, machine_id, last_attempted_at)
    WHERE delivery_state = 'pending';

COMMIT;
