package store

import (
	"slices"

	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

const localRepairLimit = 3

type MeasureReviewGrowth func(first, head string, locations []string) (gittext.RepairGrowth, error)

func (tx *ReviewTx) localReviewEvent(run *pyjson.Object, kind string, payload any) error {
	return appendRunEvent(reviewContext, tx.tx, pyjson.Str(run.Get("run_id")), kind, runEventKinds[kind],
		pyjson.Str(reviewObject(run.Get("metadata")).Get("orchestration_generation")), payload)
}

func (tx *ReviewTx) reviewGrowth(run, result, doc *pyjson.Object, measure MeasureReviewGrowth) (bool, error) {
	if result.Get("candidate_submission_id") == nil {
		return false, nil
	}
	first, err := reviewOne(tx.tx, `SELECT e.head_sha FROM review_executions e
JOIN engineer_submissions s ON s.submission_id=e.candidate_submission_id
JOIN review_results rr ON rr.execution_id=e.execution_id
WHERE e.agent_run_id=$1 AND s.agent_run_id=e.agent_run_id AND s.run_generation=$2
  AND e.state='completed' AND e.generation<$3
ORDER BY e.generation LIMIT 1`, run.Get("run_id"), reviewObject(run.Get("metadata")).Get("orchestration_generation"), result.Get("generation"))
	if first == nil || err != nil {
		return false, err
	}
	if measure == nil {
		return false, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "follow-up candidate requires runner repair growth before application")
	}
	findings := reviewArray(doc.Get("must_fix"))
	locations := make([]string, 0, len(findings))
	for _, finding := range findings {
		locations = append(locations, pyjson.Str(reviewObject(finding).Get("location")))
	}
	firstSHA, head := pyjson.Str(first.Get("head_sha")), pyjson.Str(result.Get("head_sha"))
	growth, err := measure(firstSHA, head, locations)
	if err != nil {
		return false, err
	}
	added := false
	for _, f := range growth.Findings {
		added = added || (f.InRepairAddedCode != nil && *f.InRepairAddedCode)
	}
	err = appendTypedRunEvent(reviewContext, tx.tx, pyjson.Str(run.Get("run_id")), RunEventReviewGrowth, runEventKinds[RunEventReviewGrowth],
		pyjson.Str(reviewObject(run.Get("metadata")).Get("orchestration_generation")), struct {
			ReviewExecutionID string `json:"review_execution_id"`
			FirstSubmission   string `json:"first_submission_sha"`
			HeadSHA           string `json:"head_sha"`
			gittext.RepairGrowth
		}{pyjson.Str(result.Get("execution_id")), firstSHA, head, growth})
	return added, err
}

const rewriteForRun = `w.agent_run_id=r.run_id AND w.generation::text=r.metadata->>'orchestration_generation' AND w.kind='local_review_rewrite'`

// The final candidate has to come from the applied fix handoff sourced by
// the Confirming Review. Its generation and head come from the submission.
const postRewriteCandidate = `EXISTS (
  SELECT 1 FROM engineer_submissions sub
  JOIN pm_step_executions fix ON fix.step_execution_id=sub.pm_step_execution_id
  JOIN run_events p ON p.agent_run_id=sub.agent_run_id AND p.generation=sub.run_generation
  WHERE sub.submission_id=e.candidate_submission_id AND sub.agent_run_id=r.run_id
    AND sub.run_generation=w.generation AND sub.submitted_head_sha=e.head_sha
    AND fix.agent_run_id=r.run_id AND fix.run_generation=w.generation
    AND fix.step_kind='fix_handoff' AND fix.effect_state='applied'
    AND fix.source_review_execution_id::text=p.payload->>'review_execution_id'
    AND p.kind='local_review_post_rewrite_fix'
    AND p.payload->>'rewrite_step_id'=w.payload->>'step_id')`

const finalRewriteReview = `EXISTS (SELECT 1 FROM run_events w WHERE ` + rewriteForRun + ` AND ` + postRewriteCandidate + `)`
const residualReview = `(rr.status='fix_required' AND rr.review_mode='follow_up' AND NOT EXISTS (SELECT 1 FROM review_result_verifications v WHERE v.execution_id=e.execution_id AND v.verification='` + reviewprotocol.VerificationFollowup + `') AND ` + finalRewriteReview + ` AND EXISTS (
  SELECT 1 FROM review_finding_dispositions d WHERE d.execution_id=e.execution_id AND d.disposition='accepted_must_fix'))`
const residualIssuesFiled = `NOT EXISTS (
  SELECT 1 FROM review_finding_dispositions d
  WHERE d.execution_id=e.execution_id AND d.disposition='accepted_must_fix'
    AND NOT EXISTS (
      SELECT 1 FROM run_events f WHERE f.agent_run_id=r.run_id AND f.generation::text=r.metadata->>'orchestration_generation'
        AND f.kind='local_review_residual_filed' AND f.payload->>'review_execution_id'=e.execution_id::text
        AND f.payload->>'finding_index'=d.finding_ordinal::text
        AND f.payload->>'issue_number' ~ '^[1-9][0-9]*$'
        AND lower(f.payload->>'issue_url')='https://github.com/' || lower(r.repository_full_name) || '/issues/' || (f.payload->>'issue_number')
        AND EXISTS (SELECT 1 FROM run_events reserved
          WHERE reserved.agent_run_id=f.agent_run_id AND reserved.generation=f.generation
            AND reserved.kind='local_review_residual_reserved' AND reserved.event_id<f.event_id
            AND reserved.payload->>'review_execution_id'=f.payload->>'review_execution_id'
            AND reserved.payload->>'finding_index'=f.payload->>'finding_index'
            AND reserved.payload->>'step_id'=f.payload->>'step_id')))`

func (tx *ReviewTx) decideLocalReview(run, result, doc *pyjson.Object, used int64, measure MeasureReviewGrowth) (next, status string, rounds int64, reason any, err error) {
	id := result.Get("execution_id")
	rewrite, err := reviewOne(tx.tx, `SELECT w.payload->>'step_id' AS step_id, `+postRewriteCandidate+` AS final,
  EXISTS (SELECT 1 FROM engineer_submissions sub
    WHERE sub.submission_id=e.candidate_submission_id AND sub.agent_run_id=r.run_id
      AND sub.run_generation=w.generation AND sub.base_sha=w.payload->>'restore_sha'
      AND sub.pm_step_execution_id::text=w.payload->>'step_id') AS confirming
  FROM review_executions e JOIN agent_runs r ON r.run_id=e.agent_run_id
  JOIN run_events w ON `+rewriteForRun+` WHERE e.execution_id=$1`, id)
	if err != nil {
		return "", "", used, nil, err
	}
	added := false
	if rewrite == nil || rewrite.Get("confirming") != true {
		added, err = tx.reviewGrowth(run, result, doc, measure)
		if err != nil {
			return "", "", used, nil, err
		}
	}
	verdict := result.Get("result_status")
	repairable := reviewprotocol.RequiresEngineerFollowup(verdict, doc.Get("blocker_kind"))
	verificationGap := slices.Contains(reviewArray(doc.Get("verification")), any(reviewprotocol.VerificationFollowup))
	switch {
	case verdict == "clean":
		return "open_pr", "reviewing", used, nil, nil
	case rewrite != nil && rewrite.Get("final") == true && verdict == "fix_required" && result.Get("review_mode") == "follow_up" && !verificationGap && len(reviewArray(doc.Get("must_fix"))) > 0:
		return "open_pr", "reviewing", used, nil, nil
	case rewrite != nil && rewrite.Get("confirming") != true:
		reason = "local review is blocked after the post-rewrite fix"
	case repairable && used >= localRepairLimit:
		reason = "local review fix-round budget (3) is exhausted"
	case repairable:
		if rewrite != nil {
			err = tx.localReviewEvent(run, RunEventPostRewriteFix, pyjson.O("review_execution_id", id, "rewrite_step_id", rewrite.Get("step_id")))
		} else if used > 0 && verdict == "fix_required" && added {
			err = tx.localReviewEvent(run, RunEventRewriteAuthorized, pyjson.O("review_execution_id", id, "head_sha", result.Get("head_sha")))
		}
		return "fix", "fixing", used + 1, nil, err
	default:
		code := result.Get("error_code")
		if code == nil || code == "" {
			code = "review result"
		}
		reason = "local review is blocked (" + pyjson.Str(code) + ")"
	}
	return "blocked", "blocked", used, reason, nil
}
