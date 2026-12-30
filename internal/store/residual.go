package store

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// ResidualPreviewUnverified identifies a blocked residual PR before writer startup.
const ResidualPreviewUnverified = "residual_pr_body_unverified"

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
	if err == nil && u.Scheme == "https" && u.Host == gh.ResidualHost && u.User == nil &&
		u.RawPath == "" && !u.ForceQuery && u.RawQuery == "" && u.Fragment == "" && len(u.Path) > len(prefix) && strings.EqualFold(u.Path[:len(prefix)], prefix) {
		value := u.Path[len(prefix):]
		number, err := strconv.Atoi(value)
		if err == nil && number > 0 && strconv.Itoa(number) == value {
			return number, nil
		}
	}
	return 0, fmt.Errorf("GitHub issue writer did not return an issue URL in %s", repo)
}

func (tx *ReviewTx) residualPreparation(current *pyjson.Object, job *PMStep) (*pyjson.Object, error) {
	return readResidualPreparation(tx.tx, current.Get("run_id"), job, "reviewing", "applying")
}

func readResidualPreparation(db reviewDB, runID any, job *PMStep, status, effectState string) (*pyjson.Object, error) {
	result, err := reviewOne(db, `SELECT e.head_sha,r.branch_name,r.parent_branch,s.effect_process_pid,
  `+residualIssuesFiled+` AS all_filed, s.effect_process_completed_at
FROM pm_step_executions s JOIN agent_runs r ON r.run_id=s.agent_run_id
JOIN pm_step_executions parent ON parent.step_execution_id=s.parent_step_execution_id
JOIN review_executions e ON e.execution_id=s.source_review_execution_id
JOIN review_results rr ON rr.execution_id=e.execution_id
WHERE s.step_execution_id=$1 AND r.run_id=$2 AND s.run_generation=$3 AND e.execution_id=$4
  AND s.run_generation::text=r.metadata->>'orchestration_generation'
  AND s.step_kind='pr_preparation' AND s.state='completed' AND s.effect_state=$6
  AND s.result->>'action'='open_pr' AND r.status=$5 AND r.pr_number IS NULL
  AND parent.agent_run_id=r.run_id AND parent.run_generation=s.run_generation AND parent.effect_state='applied'
  AND parent.step_kind='triage' AND parent.source_review_execution_id=e.execution_id AND parent.result->>'action'='prepare_pr'
  AND r.metadata->>'review_execution_id'=e.execution_id::text AND e.agent_run_id=r.run_id AND e.state='completed'
  AND e.head_sha=s.input->>'head_sha' AND rr.next_step='open_pr' AND rr.applied_at IS NOT NULL
  AND `+residualReview, job.ID, runID, job.Generation, job.SourceReviewID, status, effectState)
	if result == nil && err == nil {
		err = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "residual PR preparation authorization changed")
	}
	return result, err
}

const residualProofCoordinates = `proof.agent_run_id=r.run_id AND proof.generation=s.run_generation
  AND proof.kind='local_review_residual_pr_verified' AND proof.payload->>'step_id'=s.step_execution_id::text
  AND proof.payload->>'review_execution_id'=e.execution_id::text AND proof.payload->>'head_sha'=e.head_sha
  AND proof.payload->>'head_branch'=r.branch_name AND proof.payload->>'base_branch'=r.parent_branch`

const residualPRVerified = `EXISTS (SELECT 1 FROM run_events proof WHERE ` + residualProofCoordinates + `
  AND proof.payload->>'pr_number'=$2::text)`

func residualPRProof(db reviewDB, step string) (*gh.ResidualPR, error) {
	return reviewTyped[gh.ResidualPR](db, `SELECT r.repository_full_name AS repository,e.head_sha,
  r.branch_name AS head_branch,r.parent_branch AS base_branch,
  proof.payload->'pr_number' AS pr_number,proof.payload->>'residual_issue_section' AS residual_issue_section
FROM pm_step_executions s JOIN agent_runs r ON r.run_id=s.agent_run_id
JOIN review_executions e ON e.execution_id=s.source_review_execution_id
JOIN run_events proof ON `+residualProofCoordinates+`
WHERE s.step_execution_id=$1 AND s.effect_state='applying'
  AND s.run_generation::text=r.metadata->>'orchestration_generation'
  AND r.metadata->>'review_execution_id'=e.execution_id::text
ORDER BY proof.event_id DESC LIMIT 1`, step)
}

func residualPRWriterEvents(db reviewDB, runID any, job *PMStep) ([]*pyjson.Object, error) {
	return reviewAll(db, `SELECT kind FROM run_events
WHERE agent_run_id=$1 AND generation=$2 AND payload->>'step_id'=$3
AND kind=ANY($4) ORDER BY event_id`, runID, job.Generation, job.ID, []string{
		RunEventResidualPRStarted, RunEventResidualPRReserved, RunEventResidualPRVerified})
}

func residualPRWriterUnstarted(stage *pyjson.Object, events []*pyjson.Object) bool {
	return len(events) == 1 && events[0].Get("kind") == RunEventResidualPRStarted &&
		stage.Get("effect_process_pid") == nil && stage.Get("effect_process_completed_at") == nil
}

// residualPreviewToResume identifies a blocked preparation whose original
// filings and authorization can be reused without replaying a writer.
func residualPreviewToResume(db reviewDB, run *pyjson.Object) (*PMStep, error) {
	runID := run.Get("run_id")
	job, err := reviewTyped[PMStep](db, `SELECT s.* FROM pm_step_executions s
JOIN agent_runs r ON r.run_id=s.agent_run_id
JOIN review_executions e ON e.execution_id=s.source_review_execution_id
JOIN review_results rr ON rr.execution_id=e.execution_id
WHERE s.agent_run_id=$1 AND s.run_generation::text=r.metadata->>'orchestration_generation'
  AND s.source_review_execution_id::text=r.metadata->>'review_execution_id'
  AND s.step_kind='pr_preparation' AND s.error_code IS NOT NULL
  AND NOT (s.state='failed' AND s.effect_state='applied' AND COALESCE(s.result ? 'pr_format_reason',false))
  AND `+residualReview, runID)
	if err != nil || job == nil {
		return nil, err
	}
	if job.EffectState != "applied" {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "residual PR filings or writer require inspection; nothing resumed")
	}
	stage, err := readResidualPreparation(db, runID, job, "blocked", "applied")
	if err != nil {
		return nil, err
	}
	events, err := residualPRWriterEvents(db, runID, job)
	if err != nil {
		return nil, err
	}
	if stage.Get("all_filed") != true {
		anyAttempt, e := reviewOne(db, `SELECT 1 FROM run_events WHERE agent_run_id=$1 AND generation=$2 AND payload->>'review_execution_id'=$3 AND kind=ANY($4) LIMIT 1`,
			runID, job.Generation, job.SourceReviewID, []string{RunEventResidualReserved, RunEventResidualFiled})
		if e != nil {
			return nil, e
		}
		if anyAttempt == nil && residualPRWriterUnstarted(stage, events) {
			return nil, nil
		}
		return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "residual PR filings or writer require inspection; nothing resumed")
	}
	if !residualPRWriterUnstarted(stage, events) {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "residual PR filings or writer require inspection; nothing resumed")
	}
	return job, nil
}

// PMRecoverResidualPR identifies the PR to revalidate or continues the filing phase
// in the same claim. Once the PR writer may have started, only verified
// identity can advance the step. Reservations never authorize a replay.
func (s *Store) PMRecoverResidualPR(run *PMRun, job *PMStep) (proof *gh.ResidualPR, err error) {
	err = s.finiteLocked(run.Repository, run.Issue, func(tx *ReviewTx, current *pyjson.Object) error {
		stage, e := tx.residualPreparation(current, job)
		if e != nil {
			return e
		}
		events, e := residualPRWriterEvents(tx.tx, current.Get("run_id"), job)
		if e != nil {
			return e
		}
		if len(events) > 0 && events[len(events)-1].Get("kind") == RunEventResidualPRVerified {
			proof, e = residualPRProof(tx.tx, job.ID)
			if e != nil || proof != nil {
				return e
			}
		}
		if !residualPRWriterUnstarted(stage, events) {
			return &reviewprotocol.Error{Code: "residual_pr_writer_unresolved", Uncertain: true}
		}
		pending, e := reviewOne(tx.tx, `SELECT kind FROM (
  SELECT DISTINCT ON (payload->>'finding_index') kind FROM run_events
  WHERE agent_run_id=$1 AND generation=$2 AND payload->>'review_execution_id'=$3 AND kind=ANY($4)
  ORDER BY payload->>'finding_index',event_id DESC
) outcomes WHERE kind<>$5 ORDER BY (kind=$6) DESC LIMIT 1`, current.Get("run_id"), job.Generation, job.SourceReviewID,
			[]string{RunEventResidualReserved, RunEventResidualFiled, RunEventResidualNotAttempted},
			RunEventResidualFiled, RunEventResidualReserved)
		if e != nil {
			return e
		}
		switch reviewObject(pending).Get("kind") {
		case RunEventResidualReserved:
			return &reviewprotocol.Error{Code: "residual_issue_reservation_unresolved", Uncertain: true}
		case RunEventResidualNotAttempted:
			return &reviewprotocol.Error{Code: "residual_issue_not_attempted"}
		}
		return nil
	})
	return
}

func (s *Store) PMRecordResidualPR(run *PMRun, job *PMStep, number int, section string) error {
	return s.finiteLocked(run.Repository, run.Issue, func(tx *ReviewTx, current *pyjson.Object) error {
		stage, err := tx.residualPreparation(current, job)
		if err != nil {
			return err
		}
		if stage.Get("all_filed") != true {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "residual PR requires all accepted findings to be filed")
		}
		latest, err := reviewOne(tx.tx, `SELECT kind,payload FROM run_events
WHERE agent_run_id=$1 AND generation=$2 AND payload->>'step_id'=$3 AND kind=ANY($4)
ORDER BY event_id DESC LIMIT 1`, current.Get("run_id"), job.Generation, job.ID,
			[]string{RunEventResidualPRStarted, RunEventResidualPRReserved, RunEventResidualPRVerified})
		if err != nil {
			return err
		}
		kind := reviewObject(latest).Get("kind")
		payload := pyjson.O("step_id", job.ID, "review_execution_id", job.SourceReviewID, "head_sha", stage.Get("head_sha"),
			"head_branch", stage.Get("branch_name"), "base_branch", stage.Get("parent_branch"))
		if number == 0 && kind == RunEventResidualPRStarted && stage.Get("effect_process_pid") == nil {
			return tx.localReviewEvent(current, RunEventResidualPRReserved, payload)
		}
		if number < 1 || !reviewMember(kind, RunEventResidualPRStarted, RunEventResidualPRReserved) ||
			(kind == RunEventResidualPRReserved && stage.Get("effect_process_completed_at") == nil) {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "residual PR writer or verification fence changed")
		}
		rows, err := reviewAll(tx.tx, `SELECT f.payload->>'issue_number' AS issue_number,d.result_title FROM review_finding_dispositions d
JOIN run_events f ON f.agent_run_id=$1 AND f.generation=$2 AND f.kind=$3
 AND f.payload->>'review_execution_id'=d.execution_id::text AND f.payload->>'finding_index'=d.finding_ordinal::text
WHERE d.execution_id=$4 AND d.disposition='accepted_must_fix' ORDER BY d.finding_ordinal`,
			current.Get("run_id"), job.Generation, RunEventResidualFiled, job.SourceReviewID)
		if err != nil {
			return err
		}
		links := make([]pmprotocol.ResidualIssueLink, 0, len(rows))
		for _, row := range rows {
			n, err := strconv.Atoi(pyjson.Str(row.Get("issue_number")))
			if err != nil {
				return err
			}
			links = append(links, pmprotocol.ResidualIssueLink{Number: n, Title: pyjson.Str(row.Get("result_title"))})
		}
		if len(links) == 0 || section != pmprotocol.ResidualIssueSection(links) {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "verified PR residual links do not match the durable filings")
		}
		payload.Set("pr_number", number)
		payload.Set("residual_issue_section", section)
		return tx.localReviewEvent(current, RunEventResidualPRVerified, payload)
	})
}

// PMResidualIssue reserves one finding before process startup, or records its
// verified issue URL. A reservation without an outcome requires inspection.
func (s *Store) PMResidualIssue(run *PMRun, job *PMStep, index int, outcome, address string) (finding *ResidualIssue, err error) {
	err = s.finiteLocked(run.Repository, run.Issue, func(tx *ReviewTx, current *pyjson.Object) error {
		if _, e := tx.residualPreparation(current, job); e != nil {
			return e
		}
		var e error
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
