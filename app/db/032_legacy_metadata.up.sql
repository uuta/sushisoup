BEGIN;
-- Keep runtime metadata writers from changing values between archive and removal.
LOCK TABLE agent_runs IN SHARE ROW EXCLUSIVE MODE;
WITH archived AS (
    INSERT INTO run_events (agent_run_id, kind, actor, generation, payload)
    SELECT r.run_id, 'legacy_metadata', '032_legacy_metadata',
           (r.metadata->>'orchestration_generation')::uuid,
           jsonb_build_object('key', entry.key, 'value', entry.value)
    FROM agent_runs r
    CROSS JOIN LATERAL jsonb_each(r.metadata) entry
    WHERE entry.key = ANY (ARRAY[
        'observations',
        'resume_delivery',
        'pr_review_comments',
        'supervisor_closeout',
        'local_review_fix_round_counter',
        'local_review_fix_round_resets',
        'local_review_recovery',
        'recovery',
        'operator_canary_completion',
        'manual_recovery',
        'supervisor_cancel',
        'cancelled_by',
        'local_review_legacy_union_reconciliations',
        'manual_recovery_2',
        'engineer_blocker',
        'conflict_resolution',
        'operator_resume',
        'operator_recovery',
        'local_review_loop_reset',
        'pm_manual_reconciliation',
        'manual_pr_watch_reconciliation',
        'human_recovery',
        'supervisor_continuation'
    ])
    RETURNING agent_run_id, payload->>'key' AS key
), moved AS (
    SELECT agent_run_id, array_agg(key) AS keys
    FROM archived GROUP BY agent_run_id
)
UPDATE agent_runs r SET metadata = r.metadata - moved.keys
FROM moved WHERE r.run_id = moved.agent_run_id;
COMMIT;
