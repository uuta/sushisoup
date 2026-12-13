BEGIN;
LOCK TABLE agent_runs IN SHARE ROW EXCLUSIVE MODE;
-- A down/up cycle can archive a key again; restore the latest archived value.
WITH latest AS (
    SELECT DISTINCT ON (agent_run_id, payload->>'key')
           agent_run_id, payload->>'key' AS key, payload->'value' AS value
    FROM run_events
    WHERE kind = 'legacy_metadata' AND actor = '032_legacy_metadata'
    ORDER BY agent_run_id, payload->>'key', recorded_at DESC, event_id DESC
), restored AS (
    SELECT agent_run_id, jsonb_object_agg(key, value) AS metadata
    FROM latest GROUP BY agent_run_id
)
UPDATE agent_runs r SET metadata = r.metadata || restored.metadata
FROM restored WHERE r.run_id = restored.agent_run_id;
-- run_events remains append-only, including after rollback.
COMMIT;
