package store

import (
	"fmt"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// The reviewed request must still authorize this preparation. Used at claim,
// before queuing a correction, and when resuming a stopped correction.
const prFormatRequest = `(
  SELECT e.request_sha256 FROM review_executions e JOIN review_results rr USING (execution_id)
  WHERE e.execution_id=s.source_review_execution_id AND e.agent_run_id=r.run_id
    AND r.metadata->>'review_execution_id'=e.execution_id::text
    AND s.run_generation::text=r.metadata->>'orchestration_generation'
    AND e.head_sha=s.input->>'head_sha' AND e.state='completed'
    AND rr.applied_at IS NOT NULL AND rr.next_step='open_pr'
    AND (rr.status='clean' OR (` + residualReview + `))
    AND r.status IN ('reviewing','blocked') AND r.pr_number IS NULL
)`

// PMRejectPRFormat records the runner's diagnostic, never the rejected result.
// The request is the snapshot read when this model call was claimed.
func (s *Store) PMRejectPRFormat(id, owner, generation, request, reason string) error {
	_, err := s.conn.Exec(reviewContext, `UPDATE pm_step_executions
SET state='failed',error_code=$4,completed_at=now(),
    result=jsonb_build_object('pr_format_reason',$5::text,'review_request',$6::text)
WHERE step_execution_id=$1 AND owner_token=$2 AND run_generation=$3
  AND step_kind='pr_preparation' AND state='running' AND effect_state='pending'`,
		id, owner, generation, string(reviewprotocol.CodeInvalidFinalResult), reason, request)
	return err
}

func isPRFormatFailure(row *pyjson.Object) bool {
	return row.Get("step_kind") == "pr_preparation" && row.Get("state") == "failed" &&
		row.Get("effect_process_pid") == nil && row.Get("effect_process_completed_at") == nil &&
		reviewMember(row.Get("error_code"), string(reviewprotocol.CodeInvalidFinalResult), string(reviewprotocol.CodeRequestOrHeadChanged)) &&
		prFormatReason(row) != ""
}

func prFormatReason(row *pyjson.Object) string {
	reason, _ := reviewObject(row.Get("result")).Get("pr_format_reason").(string)
	return reason
}

func retryPRFormat(db reviewDB, row *pyjson.Object) error {
	id := pyjson.Str(row.Get("step_execution_id"))
	if row.Get("run_status") != "reviewing" {
		return retirePMFailure(db, id)
	}
	stage, err := reviewOne(db, `SELECT `+prFormatRequest+` AS current_request, EXISTS (
  SELECT 1 FROM pm_step_executions other WHERE other.agent_run_id=s.agent_run_id
    AND other.run_generation=s.run_generation AND other.step_kind=s.step_kind AND other.step_execution_id<>s.step_execution_id
    AND other.effect_state IN ('pending','applying')
) AS replacement, EXISTS (
  SELECT 1 FROM pm_step_executions other WHERE other.agent_run_id=s.agent_run_id
    AND other.step_kind=s.step_kind AND other.step_execution_id<>s.step_execution_id
    AND (other.dedupe_key=s.dedupe_key||':retry' OR (
      other.run_generation=s.run_generation AND other.parent_step_execution_id=s.parent_step_execution_id
      AND other.state='failed' AND other.effect_state='applied' AND other.result ? 'pr_format_reason'
    ))
) AS retry_used
FROM pm_step_executions s JOIN agent_runs r ON r.run_id=s.agent_run_id WHERE s.step_execution_id=$1`, id)
	if err != nil {
		return err
	}
	key := pyjson.Str(row.Get("dedupe_key"))
	stale := row.Get("error_code") == string(reviewprotocol.CodeRequestOrHeadChanged) ||
		stage.Get("current_request") == nil || stage.Get("current_request") != reviewObject(row.Get("result")).Get("review_request")
	if stage.Get("replacement") == true {
		return retirePMFailure(db, id)
	}
	if !stale && stage.Get("retry_used") != true {
		if _, err = copyPMStep(db, row, key+":retry"); err != nil {
			return err
		}
		return retirePMFailure(db, id)
	}
	reason := prFormatBlockReason(row)
	if stale {
		reason += prFormatStaleSuffix
	}
	if err = retirePMFailure(db, id); err != nil {
		return err
	}
	_, err = db.Exec(reviewContext, pmBlockEffectIfCurrent3SQL, reason, "{}", row.Get("run_id"), row.Get("run_generation"))
	return err
}

const prFormatStaleSuffix = " The reviewed HEAD or request could not be confirmed."

func prFormatBlockReason(row *pyjson.Object) string {
	return fmt.Sprintf("PR preparation %s was rejected: %s.", row.Get("step_execution_id"), prFormatReason(row))
}

func prFormatToResume(db reviewDB, run *pyjson.Object) (*pyjson.Object, error) {
	row, err := reviewOne(db, `SELECT s.*, `+prFormatRequest+` AS current_request
FROM pm_step_executions s JOIN agent_runs r ON r.run_id=s.agent_run_id
WHERE s.agent_run_id=$1 AND s.run_generation::text=r.metadata->>'orchestration_generation'
  AND s.step_kind='pr_preparation' AND s.state='failed' AND s.effect_state='applied'
  AND s.result ? 'pr_format_reason'
ORDER BY s.effect_applied_at DESC LIMIT 1`, run.Get("run_id"))
	if err != nil || row == nil || !isPRFormatFailure(row) {
		return nil, err
	}
	reason := prFormatBlockReason(row)
	if !reviewMember(run.Get("block_reason"), reason, reason+prFormatStaleSuffix) ||
		row.Get("current_request") == nil || row.Get("current_request") != reviewObject(row.Get("result")).Get("review_request") {
		return nil, nil
	}
	return row, nil
}

func copyPMStep(db reviewDB, row *pyjson.Object, key string) (string, error) {
	id, err := UUID()
	if err != nil {
		return "", err
	}
	// Copy input and nullable policy columns directly, including for old policies.
	tag, err := db.Exec(reviewContext, `INSERT INTO pm_step_executions
   (step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input,input_sha256,source_review_execution_id,parent_step_execution_id,engine,model,effort,state,deadline_at,result)
   SELECT $1::uuid,agent_run_id,run_generation,step_kind,$2,input,input_sha256,source_review_execution_id,parent_step_execution_id,engine,model,effort,'queued',now()+interval '900 seconds',
          CASE WHEN result ? 'pr_format_reason' THEN result END
   FROM pm_step_executions WHERE step_execution_id=$3 ON CONFLICT DO NOTHING`, id, key, row.Get("step_execution_id"))
	if err != nil || tag.RowsAffected() == 0 {
		return "", err
	}
	return id, nil
}

func retirePMFailure(db reviewDB, id string) error {
	tag, err := db.Exec(reviewContext, `UPDATE pm_step_executions SET effect_state='applied',effect_applied_at=now() WHERE step_execution_id=$1 AND effect_state='pending'`, id)
	if err == nil && tag.RowsAffected() != 1 {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "PM retry failure retirement changed")
	}
	return err
}
