package store

import (
	"context"
	"encoding/json"
)

// RunEvidence performs one local, consistent read. No provider or GitHub client
// participates. Unavailable historical evidence stays null or empty.
func (s *Store) RunEvidence(ctx context.Context, runID string) (json.RawMessage, error) {
	var raw []byte
	err := s.conn.QueryRow(ctx, runEvidenceSQL, runID).Scan(&raw)
	return json.RawMessage(raw), err
}

const runEvidenceSQL = `WITH run AS (SELECT repository_full_name,github_issue_number,source_repository,parent_branch,status,block_reason FROM agent_runs WHERE run_id=$1), work AS (
    SELECT w.*,a.metadata->>'orchestration_generation' AS current_generation,
        COALESCE(a.metadata #> '{pr_watcher,review_comments}','{}'::jsonb) AS watcher_reconciliation
    FROM work_records w LEFT JOIN agent_runs a ON a.run_id=w.agent_run_id
    WHERE w.agent_run_id=$1
), generations AS (
    SELECT w.id,s.run_generation FROM work w JOIN issue_snapshots s ON s.work_record_id=w.id
    UNION SELECT w.id,p.run_generation FROM work w JOIN pm_step_executions p ON p.agent_run_id=w.agent_run_id
    UNION SELECT w.id,c.run_generation FROM work w JOIN engineer_submissions c ON c.agent_run_id=w.agent_run_id
    UNION SELECT w.id,u.run_generation FROM work w JOIN model_call_usage u ON u.work_record_id=w.id
    UNION SELECT w.id,w.current_generation::uuid FROM work w WHERE w.current_generation IS NOT NULL
), evidence AS (
    SELECT w.*,g.run_generation FROM work w JOIN generations g ON g.id=w.id
    UNION ALL SELECT w.*,NULL::uuid FROM work w WHERE NOT EXISTS (SELECT 1 FROM generations g WHERE g.id=w.id)
), documents AS (
SELECT w.id,w.run_generation,jsonb_build_object(
    'work_record_id',w.id,'run_generation',w.run_generation,
    'issue_snapshot',(SELECT to_jsonb(s) FROM issue_snapshots s WHERE s.work_record_id=w.id AND s.run_generation=w.run_generation),
    'issue_snapshot_hash',(SELECT s.payload_sha256 FROM issue_snapshots s WHERE s.work_record_id=w.id AND s.run_generation=w.run_generation),
    'base_sha',COALESCE(candidate.base_sha,pm.input->>'base_sha',CASE WHEN w.run_generation::text=w.current_generation OR w.agent_run_id IS NULL THEN w.base_sha END),
    'submitted_head_sha',candidate.submitted_head_sha,
    'merged_head_sha',(SELECT w.head_sha FROM merge_records m WHERE m.work_record_id=w.id),
    'merge_record',(SELECT to_jsonb(m) FROM merge_records m WHERE m.work_record_id=w.id),
    'findings_by_lens',COALESCE((SELECT jsonb_object_agg(lens,findings) FROM (
        SELECT lens,jsonb_agg(to_jsonb(d) || jsonb_build_object('resolution',d.disposition,'next_step',r.next_step) ORDER BY e.generation,d.candidate_id) AS findings
        FROM review_executions e JOIN engineer_submissions c ON c.submission_id=e.candidate_submission_id
        JOIN review_results r ON r.execution_id=e.execution_id
        JOIN review_finding_dispositions d ON d.execution_id=e.execution_id CROSS JOIN unnest(d.source_lenses) lens
        WHERE e.agent_run_id=w.agent_run_id AND c.run_generation=w.run_generation GROUP BY lens
    ) f),'{}'::jsonb),
    'planning_events',COALESCE((SELECT jsonb_agg(jsonb_build_object(
        'kind',event.kind,'actor',event.actor,'recorded_at',event.recorded_at,'payload',event.payload) ORDER BY event.event_id)
        FROM run_events event WHERE event.agent_run_id=w.agent_run_id AND event.generation=w.run_generation
          AND event.kind='planning_competition'),'[]'::jsonb),
    'local_review_events',COALESCE((SELECT jsonb_agg(jsonb_build_object(
        'kind',event.kind,'recorded_at',event.recorded_at,'payload',event.payload) ORDER BY event.event_id)
        FROM run_events event WHERE event.agent_run_id=w.agent_run_id AND event.generation=w.run_generation
          AND event.kind IN ('local_review_growth','local_review_rewrite_authorized','local_review_rewrite',
              'local_review_post_rewrite_fix','local_review_residual_reserved','local_review_residual_filed',
              'local_review_residual_not_attempted','local_review_restore_reserved','local_review_residual_pr_started',
              'local_review_residual_pr_reserved','local_review_residual_pr_verified')),'[]'::jsonb),
    'review_calls',COALESCE((SELECT jsonb_agg(jsonb_build_object('execution_id',e.execution_id,'head_sha',e.head_sha,'event',v.key,'call',v.value) ORDER BY e.generation,v.key)
        FROM review_executions e JOIN engineer_submissions c ON c.submission_id=e.candidate_submission_id
        CROSS JOIN jsonb_each(e.events) v
        WHERE e.agent_run_id=w.agent_run_id AND c.run_generation=w.run_generation AND v.value ? 'engine'),'[]'::jsonb),
    'watcher_findings',COALESCE((SELECT jsonb_agg(to_jsonb(rc) ORDER BY rc.first_seen_at,rc.comment_key) FROM review_comments rc
        WHERE rc.agent_run_id=w.agent_run_id),'[]'::jsonb),
    'watcher_reconciliation',w.watcher_reconciliation,
    'pm_watcher_disagreements',COALESCE((SELECT jsonb_agg(to_jsonb(rc) || jsonb_build_object('kind','verdict') ORDER BY rc.first_seen_at,rc.comment_key) FROM review_comments rc
        WHERE rc.agent_run_id=w.agent_run_id
        AND COALESCE(rc.pm_decision,rc.superseded_pm_decision) IS NOT NULL
        AND EXISTS (SELECT 1 FROM (VALUES (rc.initial_watcher_verdict),(rc.watcher_verdict)) v(verdict)
            WHERE v.verdict<>'needs_pm_validation'
            AND v.verdict<>COALESCE(rc.pm_decision,rc.superseded_pm_decision))),'[]'::jsonb)
        || COALESCE((SELECT jsonb_agg(entry || jsonb_build_object('kind',k.kind) ORDER BY k.kind,entry->>'comment_key')
            FROM (VALUES ('addressed_divergent'),('rejected_divergent')) k(kind)
            CROSS JOIN LATERAL jsonb_array_elements(COALESCE(w.watcher_reconciliation->k.kind,'[]'::jsonb)) entry),'[]'::jsonb),
    'token_totals',jsonb_build_object(
        'by_source',COALESCE((SELECT jsonb_agg(to_jsonb(t) ORDER BY source) FROM (
            SELECT source,sum(input_fresh) input_fresh,sum(cache_read) cache_read,sum(cache_write) cache_write,sum(output) output,sum(reasoning) reasoning
            FROM model_call_usage WHERE work_record_id=w.id AND run_generation=w.run_generation GROUP BY source
        ) t),'[]'::jsonb),
        'by_engine_model',COALESCE((SELECT jsonb_agg(to_jsonb(t) ORDER BY engine,model) FROM (
            SELECT engine,model,sum(input_fresh) input_fresh,sum(cache_read) cache_read,sum(cache_write) cache_write,sum(output) output,sum(reasoning) reasoning
            FROM model_call_usage WHERE work_record_id=w.id AND run_generation=w.run_generation GROUP BY engine,model
        ) t),'[]'::jsonb)),
    'escape_observations',COALESCE((SELECT jsonb_agg(to_jsonb(o) ORDER BY o.kind,o.evidence_url) FROM escape_observations o WHERE o.work_record_id=w.id AND o.kind<>'follow_up'),'[]'::jsonb),
    'follow_up',COALESCE((SELECT jsonb_agg(to_jsonb(o) ORDER BY o.evidence_url) FROM escape_observations o WHERE o.work_record_id=w.id AND o.kind='follow_up'),'[]'::jsonb),
    'window_closed',EXISTS(SELECT 1 FROM merge_records m WHERE m.work_record_id=w.id AND m.window_closed_at IS NOT NULL)
) AS document FROM evidence w
LEFT JOIN LATERAL (SELECT c.* FROM engineer_submissions c WHERE c.agent_run_id=w.agent_run_id AND c.run_generation=w.run_generation ORDER BY c.submitted_at DESC,c.submission_id DESC LIMIT 1) candidate ON true
LEFT JOIN LATERAL (SELECT p.input FROM pm_step_executions p WHERE p.agent_run_id=w.agent_run_id AND p.run_generation=w.run_generation ORDER BY p.enqueued_at DESC,p.step_execution_id DESC LIMIT 1) pm ON true
)
SELECT jsonb_build_object('repository',(SELECT repository_full_name FROM run),'issue_number',(SELECT github_issue_number FROM run),'run_id',$1::uuid,
 'source',(SELECT 'https://github.com/' || COALESCE(source_repository, repository_full_name) || '/issues/' || github_issue_number FROM run),
 'base',(SELECT parent_branch FROM run),'status',(SELECT status FROM run),'block_reason',(SELECT block_reason FROM run),
 'observations',COALESCE((SELECT jsonb_agg(e.payload ORDER BY e.event_id)
    FROM run_events e WHERE e.agent_run_id=$1 AND e.kind='` + RunEventObservationFiled + `'),'[]'::jsonb),
 'engineer_sessions',COALESCE((SELECT jsonb_agg(jsonb_build_object(
  'engine',e.payload->'engine','session_id',e.payload->'session_id',
  'step_execution_id',e.payload->'step_execution_id','recorded_at',e.recorded_at)
  ORDER BY e.recorded_at,e.event_id)
  FROM run_events e JOIN agent_runs a ON a.run_id=e.agent_run_id
  WHERE a.run_id=$1 AND e.kind='engineer_session_observed'),'[]'::jsonb),
 'generations',COALESCE(
    (SELECT jsonb_agg(document ORDER BY id,run_generation) FROM documents),
    jsonb_build_array(jsonb_build_object('work_record_id',NULL,'run_generation',NULL,'issue_snapshot',NULL,'issue_snapshot_hash',NULL,
    'base_sha',NULL,'submitted_head_sha',NULL,'merged_head_sha',NULL,'merge_record',NULL,'findings_by_lens','{}'::jsonb,'review_calls','[]'::jsonb,'local_review_events','[]'::jsonb,'planning_events','[]'::jsonb,
    'watcher_findings','[]'::jsonb,'watcher_reconciliation','{}'::jsonb,'pm_watcher_disagreements','[]'::jsonb,'token_totals',jsonb_build_object('by_source','[]'::jsonb,'by_engine_model','[]'::jsonb),
    'escape_observations','[]'::jsonb,'follow_up','[]'::jsonb,'window_closed',false))))`
