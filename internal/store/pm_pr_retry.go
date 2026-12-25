package store

import (
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/redact"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

const invalidPMResult = string(reviewprotocol.CodeInvalidFinalResult)
const prDescriptionBlock = "PR preparation rejected the description: "
const prDescriptionFenceBlock = "PR preparation stopped because the reviewed HEAD or review request changed. Verify the current review before resuming."

// The authorization applies before any PR effect starts and can survive a
// format-only block. Give it the same review and triage fences as PR completion.
const currentPRRequest = `(SELECT e.request_sha256
FROM review_executions e JOIN review_results rr USING (execution_id)
JOIN pm_step_executions parent ON parent.step_execution_id=s.parent_step_execution_id
WHERE s.step_kind='pr_preparation' AND s.run_generation::text=r.metadata->>'orchestration_generation'
  AND r.pr_number IS NULL AND r.status IN ('reviewing','blocked')
  AND e.execution_id=s.source_review_execution_id AND e.agent_run_id=r.run_id
  AND r.metadata->>'review_execution_id'=e.execution_id::text
  AND e.state='completed' AND e.head_sha=s.input->>'head_sha'
  AND rr.next_step='open_pr' AND rr.applied_at IS NOT NULL
  AND (rr.status='clean' OR ` + residualReview + `)
  AND parent.agent_run_id=r.run_id AND parent.run_generation=s.run_generation
  AND parent.step_kind='triage' AND parent.effect_state='applied'
  AND parent.result->>'action'='prepare_pr' AND parent.source_review_execution_id=e.execution_id)`

const prFormatOrigin = `SELECT prior.result FROM pm_step_executions prior
WHERE prior.agent_run_id=s.agent_run_id AND prior.run_generation=s.run_generation
  AND prior.step_kind=s.step_kind AND prior.state='failed' AND prior.effect_state='applied'
  AND prior.error_code='` + invalidPMResult + `' AND prior.result ? 'rejection_reason'
  AND (s.dedupe_key=prior.dedupe_key||':retry'`

func (s *Store) PMRejectPRDescription(id, owner, generation, requestSHA, reason string) error {
	raw, err := reviewJSON(pyjson.O("rejection_reason", redact.Credentials(reason), "review_request_sha256", requestSHA))
	if err != nil {
		return err
	}
	_, err = reviewOne(s.conn, pmFail1SQL, "failed", invalidPMResult, id, owner, generation, raw)
	return err
}

func rejectedPRDescription(row *pyjson.Object) bool {
	return row.Get("step_kind") == "pr_preparation" && row.Get("state") == "failed" &&
		row.Get("error_code") == invalidPMResult && row.Get("effect_started_at") == nil &&
		row.Get("effect_process_pid") == nil && pyjson.Truthy(reviewObject(row.Get("result")).Get("rejection_reason"))
}

func retryPRDescription(db reviewDB, row *pyjson.Object) error {
	id := pyjson.Str(row.Get("step_execution_id"))
	result := reviewObject(row.Get("result"))
	fence, err := reviewOne(db, `SELECT `+currentPRRequest+` AS request_sha,
  EXISTS (`+prFormatOrigin+`)) AS retried,
  r.status='reviewing' AND r.pr_number IS NULL AS active,
  EXISTS (
    SELECT 1 FROM pm_step_executions p
    WHERE p.agent_run_id=s.agent_run_id AND p.run_generation=s.run_generation
      AND p.source_review_execution_id::text=r.metadata->>'review_execution_id'
      AND p.step_execution_id<>s.step_execution_id AND p.step_kind IN ('triage','pr_preparation')
      AND p.state IN ('queued','running','completed') AND p.effect_state IN ('pending','applying')
    UNION ALL
    SELECT 1 FROM review_executions e LEFT JOIN review_results rr USING (execution_id)
    WHERE e.agent_run_id=r.run_id AND e.execution_id::text=r.metadata->>'review_execution_id'
      AND e.execution_id<>s.source_review_execution_id
      AND (e.state IN ('queued','running','publishing') OR (e.state='completed' AND rr.applied_at IS NULL))
  ) AS replacement
FROM pm_step_executions s JOIN agent_runs r ON r.run_id=s.agent_run_id WHERE s.step_execution_id=$1`, id)
	if err != nil {
		return err
	}
	_, err = db.Exec(reviewContext, pmBlockEffectIfCurrent2SQL, "applied", invalidPMResult, "applied", id)
	if err != nil || fence.Get("active") != true {
		return err
	}
	var reason string
	switch {
	case fence.Get("request_sha") == nil || fence.Get("request_sha") != result.Get("review_request_sha256"):
		if fence.Get("replacement") == true {
			return nil
		}
		reason = prDescriptionFenceBlock
	case fence.Get("retried") == true:
		reason = prDescriptionBlock + pyjson.Str(result.Get("rejection_reason"))
	default:
		_, err = copyPMStep(db, id, pyjson.Str(row.Get("dedupe_key"))+":retry")
		return err
	}
	_, err = db.Exec(reviewContext, pmBlockEffectIfCurrent3SQL, reason, "{}", row.Get("agent_run_id"), row.Get("run_generation"))
	return err
}

func resumePRDescription(db reviewDB, run *pyjson.Object) (string, error) {
	row, err := reviewOne(db, `SELECT s.step_execution_id, `+currentPRRequest+` AS request_sha,
  s.result->>'review_request_sha256' AS original_request_sha
FROM pm_step_executions s JOIN agent_runs r ON r.run_id=s.agent_run_id
WHERE s.agent_run_id=$1 AND s.run_generation::text=r.metadata->>'orchestration_generation'
  AND s.step_kind='pr_preparation' AND s.state='failed' AND s.effect_state='applied'
  AND s.error_code=$2 AND s.effect_started_at IS NULL AND s.effect_process_pid IS NULL
  AND r.block_reason=$3||(s.result->>'rejection_reason')
  AND EXISTS (`+prFormatOrigin+`))
ORDER BY s.effect_applied_at DESC LIMIT 1`, run.Get("run_id"), invalidPMResult, prDescriptionBlock)
	if err != nil || row == nil {
		return "", err
	}
	// Changed review coordinates require the ordinary resume path.
	if row.Get("request_sha") == nil || row.Get("request_sha") != row.Get("original_request_sha") {
		return "", nil
	}
	id := pyjson.Str(row.Get("step_execution_id"))
	return copyPMStep(db, id, "resume:"+id)
}
