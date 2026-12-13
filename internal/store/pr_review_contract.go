package store

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"time"
)

// ResetPRReviewContract consumes each changed body once, fenced against the
// observed run and claim generation. Missing claim evidence never grants budget.
func (s *Store) ResetPRReviewContract(run *WatcherRun, body, edited string) (*WatcherRun, error) {
	if edited == "" {
		return nil, nil
	}
	at, err := time.Parse(time.RFC3339Nano, edited)
	if err != nil {
		return nil, err
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ReplaceAll(body, "\r\n", "\n"))))
	return reviewTyped[WatcherRun](s.conn, `UPDATE agent_runs a
 SET pr_review_fix_rounds=0,
     `+transitionAssignment("a.status", "CASE WHEN a.status='blocked' THEN 'ready' ELSE a.status END")+`,
     block_reason=NULL,
     metadata=(a.metadata - 'pr_review_fix_limit_reason') || jsonb_build_object(
       'pr_review_contract',jsonb_build_object('body_sha256',$1::text,'last_edited_at',$2::timestamptz,
       'previous_rounds',a.pr_review_fix_rounds,'comment_pending',true))
 FROM LATERAL (SELECT i.body,i.captured_at FROM issue_snapshots i
   JOIN work_records w ON w.id=i.work_record_id
   WHERE w.agent_run_id=$3::uuid ORDER BY i.captured_at LIMIT 1) baseline
 WHERE a.run_id=$3::uuid AND a.status=$4 AND a.pr_number=$5
   AND a.branch_name=$6
   AND a.metadata->>'orchestration_generation'=$7
   AND (a.status IN ('pr_open','pr_watching','ready_to_merge') OR
        (a.status='blocked' AND a.block_reason=a.metadata->>'pr_review_fix_limit_reason'))
   AND COALESCE(a.metadata->'pr_review_contract'->>'comment_pending','false') <> 'true'
   AND COALESCE(a.metadata->'pr_watcher_delivery'->>'state','') NOT IN ('pending','uncertain')
   AND $2::timestamptz > COALESCE((a.metadata->'pr_review_contract'->>'last_edited_at')::timestamptz,baseline.captured_at)
   AND $1::text <> COALESCE(a.metadata->'pr_review_contract'->>'body_sha256',encode(sha256(convert_to(baseline.body,'UTF8')),'hex'))
 RETURNING a.*`, hash, at, run.RunID, run.Status, run.PRNumber, run.Branch, run.Metadata.Generation)
}

// Acknowledge only the obligation actually delivered, preserving a newer reset.
func (s *Store) AcknowledgePRReviewContractComment(run *WatcherRun) (*WatcherRun, error) {
	contract := run.Metadata.ReviewContract
	if contract == nil || len(contract.saved) == 0 {
		return nil, nil
	}
	raw := []byte(contract.saved)
	return reviewTyped[WatcherRun](s.conn, `UPDATE agent_runs SET metadata=jsonb_set(metadata,
 '{pr_review_contract,comment_pending}','false'::jsonb)
 WHERE run_id=$1::uuid AND metadata->>'orchestration_generation'=$2
 AND metadata->'pr_review_contract'=$3::jsonb
 AND metadata->'pr_review_contract'->>'comment_pending'='true'
 RETURNING agent_runs.*, EXISTS(SELECT 1 FROM work_records w WHERE w.agent_run_id=agent_runs.run_id) AS has_work_record`, run.RunID, run.Metadata.Generation, raw)
}
