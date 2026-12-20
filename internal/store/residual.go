package store

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

type ResidualIssue struct {
	Title       string `json:"title"`
	Location    string `json:"location"`
	Severity    string `json:"severity"`
	Description string `json:"description"`
	Evidence    string `json:"evidence"`
	Contract    string `json:"contract"`
	Number      int    `json:"issue_number"`
	URL         string `json:"issue_url"`
}

// ResidualIssueNumber verifies the writer returned one issue URL in this repo.
func ResidualIssueNumber(repo, address string) (int, error) {
	u, err := url.Parse(address)
	prefix := "/" + repo + "/issues/"
	if err == nil && u.Scheme == "https" && u.Host == "github.com" && u.User == nil &&
		u.RawPath == "" && !u.ForceQuery && u.RawQuery == "" && u.Fragment == "" && len(u.Path) > len(prefix) && strings.EqualFold(u.Path[:len(prefix)], prefix) {
		value := u.Path[len(prefix):]
		number, err := strconv.Atoi(value)
		if err == nil && number > 0 && strconv.Itoa(number) == value {
			return number, nil
		}
	}
	return 0, fmt.Errorf("GitHub issue writer did not return an issue URL in %s", repo)
}

// PMResidualIssue reserves one finding before process startup, or records its
// verified issue URL. A reservation without an outcome requires inspection.
func (s *Store) PMResidualIssue(run *PMRun, job *PMStep, index int, outcome, address string) (finding *ResidualIssue, err error) {
	err = s.finiteLocked(run.Repository, run.Issue, func(tx *ReviewTx, current *pyjson.Object) error {
		result, e := reviewOne(tx.tx, `SELECT e.execution_id
FROM pm_step_executions s JOIN agent_runs r ON r.run_id=s.agent_run_id
JOIN pm_step_executions parent ON parent.step_execution_id=s.parent_step_execution_id
JOIN review_executions e ON e.execution_id=s.source_review_execution_id
JOIN review_results rr ON rr.execution_id=e.execution_id
WHERE s.step_execution_id=$1 AND r.run_id=$2 AND s.run_generation=$3 AND e.execution_id=$4
  AND s.run_generation::text=r.metadata->>'orchestration_generation'
  AND s.step_kind='pr_preparation' AND s.state='completed' AND s.effect_state='applying'
  AND s.result->>'action'='open_pr' AND r.status='reviewing' AND r.pr_number IS NULL
  AND parent.agent_run_id=r.run_id AND parent.run_generation=s.run_generation AND parent.effect_state='applied'
  AND parent.step_kind='triage' AND parent.source_review_execution_id=e.execution_id AND parent.result->>'action'='prepare_pr'
  AND r.metadata->>'review_execution_id'=e.execution_id::text AND e.agent_run_id=r.run_id AND e.state='completed'
  AND e.head_sha=s.input->>'head_sha' AND rr.next_step='open_pr' AND rr.applied_at IS NOT NULL
  AND `+residualReview, job.ID, current.Get("run_id"), job.Generation, job.SourceReviewID)
		if e != nil {
			return e
		}
		if result == nil {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "residual finding filing authorization changed")
		}
		finding, e = reviewTyped[ResidualIssue](tx.tx, `SELECT result_title AS title,result_location AS location,
  result_severity AS severity,result_description AS description,result_evidence AS evidence,result_contract AS contract
FROM review_finding_dispositions WHERE execution_id=$1 AND disposition='accepted_must_fix' AND finding_ordinal=$2`, job.SourceReviewID, index)
		if e != nil || finding == nil {
			return e
		}
		event, e := reviewOne(tx.tx, `SELECT kind,payload FROM run_events WHERE agent_run_id=$1 AND generation=$2
  AND kind=ANY($3) AND payload->>'review_execution_id'=$4 AND payload->>'finding_index'=$5
ORDER BY event_id DESC LIMIT 1`, current.Get("run_id"), job.Generation,
			[]string{RunEventResidualReserved, RunEventResidualFiled, RunEventResidualNotAttempted}, job.SourceReviewID, strconv.Itoa(index))
		if e != nil {
			return e
		}
		kind := reviewObject(event).Get("kind")
		payload := pyjson.O("review_execution_id", job.SourceReviewID, "finding_index", index, "step_id", job.ID, "title", finding.Title)
		if kind == RunEventResidualFiled {
			saved := reviewObject(event.Get("payload"))
			finding.Number, finding.URL = int(reviewInt(saved.Get("issue_number"))), pyjson.Str(saved.Get("issue_url"))
			return nil
		}
		if outcome == "" {
			if kind == RunEventResidualReserved {
				return &reviewprotocol.Error{Code: "residual_issue_reservation_unresolved", Uncertain: true}
			}
			return tx.localReviewEvent(current, RunEventResidualReserved, payload)
		}
		if kind != RunEventResidualReserved || reviewObject(event.Get("payload")).Get("step_id") != job.ID {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "residual issue reservation changed before completion")
		}
		switch outcome {
		case RunEventResidualNotAttempted:
			return tx.localReviewEvent(current, outcome, payload)
		case RunEventResidualFiled:
			number, e := ResidualIssueNumber(run.Repository, address)
			if e != nil {
				return e
			}
			finding.Number, finding.URL = number, address
			payload.Set("issue_number", number)
			payload.Set("issue_url", address)
			return tx.localReviewEvent(current, outcome, payload)
		default:
			return fmt.Errorf("invalid residual issue outcome %q", outcome)
		}
	})
	return
}
