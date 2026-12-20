package store

import (
	"encoding/json"
	"sort"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func (s *Store) CommandCurrentResult(repo string, issue int) (*CurrentReviewResult, error) {
	return reviewTyped[CurrentReviewResult](s.conn, `SELECT rr.*,e.generation,e.head_sha,e.state,e.consumed_at,e.agent_run_id,e.candidate_submission_id,s.verification_evidence AS submission_evidence,r.local_review_budget_cycle,r.local_review_fix_rounds_used FROM review_results rr JOIN review_executions e USING(execution_id) JOIN agent_runs r ON r.run_id=e.agent_run_id LEFT JOIN engineer_submissions s ON s.submission_id=e.candidate_submission_id AND s.agent_run_id=e.agent_run_id AND s.submitted_head_sha=e.head_sha WHERE r.repository_full_name=$1 AND r.github_issue_number=$2 AND e.generation=(r.metadata->>'local_review_generation')::bigint AND r.metadata->>'review_execution_id'=e.execution_id::text`, repo, issue)
}

func validatedResultDocument(result *pyjson.Object, findings, verification []*pyjson.Object) (*pyjson.Object, error) {
	document := pyjson.O("status", result.Get("status"), "must_fix", []any{}, "optional", []any{}, "verification", []any{}, "summary", result.Get("summary"), "blocker_kind", result.Get("blocker_kind"), "protocol", reviewprotocol.ManagerProtocol, "triage_owner", "serial_manager", "dispositions", []any{})
	if v := result.Get("unverifiable_external"); v != nil {
		document.Set("unverifiable_external", v)
	}
	verify := []any{}
	for _, row := range verification {
		verify = append(verify, row.Get("verification"))
	}
	document.Set("verification", verify)
	candidates := []any{}
	dispositions := []any{}
	accepted := map[string][]*pyjson.Object{"must_fix": {}, "optional": {}}
	fields := []string{"id", "title", "description", "location", "severity", "evidence", "contract"}
	for _, row := range findings {
		dispositions = append(dispositions, pyjson.O("candidate_id", row.Get("candidate_id"), "source_lenses", row.Get("source_lenses"), "disposition", row.Get("disposition"), "reason", row.Get("reason"), "result_finding_index", row.Get("finding_ordinal")))
		finding := pyjson.O()
		for _, key := range fields {
			column := key
			if key == "id" {
				column = "finding_id"
			}
			v := row.Get(column)
			if _, ok := v.(string); !ok {
				return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "persisted manager candidate identity is invalid")
			}
			finding.Set(key, v)
		}
		id, err := reviewprotocol.FindingCandidateID(finding)
		if err != nil {
			return nil, err
		}
		if id != row.Get("candidate_id") {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "persisted manager candidate identity is invalid")
		}
		candidates = append(candidates, pyjson.O("candidate_id", id, "source_lenses", row.Get("source_lenses"), "finding", finding))
		category := ""
		if row.Get("disposition") == "accepted_must_fix" {
			category = "must_fix"
		} else if row.Get("disposition") == "accepted_optional" {
			category = "optional"
		}
		if category != "" {
			accepted[category] = append(accepted[category], row)
		}
	}
	document.Set("dispositions", dispositions)
	for category, rows := range accepted {
		sort.SliceStable(rows, func(i, j int) bool {
			return reviewInt(rows[i].Get("finding_ordinal")) < reviewInt(rows[j].Get("finding_ordinal"))
		})
		values := []any{}
		for _, row := range rows {
			finding := pyjson.O()
			for _, key := range fields {
				column := "result_" + key
				if key == "id" {
					column = "result_finding_id"
				}
				finding.Set(key, row.Get(column))
			}
			values = append(values, finding)
		}
		document.Set(category, values)
	}
	if _, err := reviewprotocol.ValidateManagerResult(document, candidates, true); err != nil {
		return nil, err
	}
	for _, rows := range accepted {
		for _, row := range rows {
			category := "must_fix"
			if row.Get("disposition") == "accepted_optional" {
				category = "optional"
			}
			value := reviewArray(document.Get(category))[reviewInt(row.Get("finding_ordinal"))]
			hash, err := reviewprotocol.FindingSHA256(value.(*pyjson.Object))
			if err != nil {
				return nil, err
			}
			if hash != row.Get("result_finding_sha256") {
				return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "persisted manager result finding hash is invalid")
			}
		}
	}
	return document, nil
}

// reviewResultContext is the normalized result reconstruction seam used
// here and by finite result consumption. Caller chooses the existing lock.
func reviewResultContext(db reviewDB, id string, share bool) (*pyjson.Object, []*pyjson.Object, error) {
	result, err := reviewOne(db, "SELECT * FROM review_results WHERE execution_id=$1", id)
	if err != nil {
		return nil, nil, err
	}
	if result == nil {
		return nil, nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review execution has no durable result")
	}
	lock := ""
	if share {
		lock = " FOR SHARE"
	}
	findings, err := reviewAll(db, "SELECT * FROM review_finding_dispositions WHERE execution_id=$1 ORDER BY candidate_id"+lock, id)
	if err != nil {
		return nil, nil, err
	}
	verification, err := reviewAll(db, "SELECT verification FROM review_result_verifications WHERE execution_id=$1 ORDER BY ordinal"+lock, id)
	if err != nil {
		return nil, nil, err
	}
	doc, err := validatedResultDocument(result, findings, verification)
	return doc, findings, err
}

// ReviewExternalRequirements reads the validated manager result used by ready notifications.
func (s *Store) ReviewExternalRequirements(id string) ([]string, error) {
	doc, _, err := reviewResultContext(s.conn, id, false)
	if err != nil {
		return nil, err
	}
	var requirements []string
	if items, ok := doc.Get("unverifiable_external").([]any); ok {
		requirements = make([]string, 0, len(items))
		for _, item := range items {
			requirements = append(requirements, item.(string))
		}
	}
	return requirements, nil
}

func (s *Store) reviewDispositionHistory(repo string, issue int, exclude string) ([]any, error) {
	rows, err := reviewAll(s.conn, `SELECT e.* FROM review_executions e JOIN agent_runs r ON r.run_id=e.agent_run_id JOIN review_results rr USING(execution_id) WHERE r.repository_full_name=$1 AND r.github_issue_number=$2 AND e.state='completed' AND ($3::uuid IS NULL OR e.execution_id<>$3::uuid) AND NOT EXISTS (
    SELECT 1 FROM run_events w
    JOIN engineer_submissions origin ON origin.pm_step_execution_id::text=w.payload->>'step_id'
      AND origin.run_generation=w.generation AND origin.agent_run_id=w.agent_run_id
    JOIN review_executions after_rewrite ON after_rewrite.candidate_submission_id=origin.submission_id
    WHERE `+rewriteForRun+` AND e.generation<after_rewrite.generation)
  AND EXISTS(SELECT 1 FROM review_finding_dispositions d WHERE d.execution_id=e.execution_id) ORDER BY e.generation DESC LIMIT 5`, repo, issue, nullableString(exclude))
	if err != nil {
		return nil, err
	}
	history := []any{}
	for _, row := range rows {
		doc, findings, err := reviewResultContext(s.conn, pyjson.Str(row.Get("execution_id")), false)
		if err != nil {
			return nil, err
		}
		byID := map[string]*pyjson.Object{}
		for _, f := range findings {
			finding := pyjson.O()
			for _, key := range []string{"id", "title", "description", "location", "severity", "evidence", "contract"} {
				column := key
				if key == "id" {
					column = "finding_id"
				}
				finding.Set(key, f.Get(column))
			}
			byID[pyjson.Str(f.Get("candidate_id"))] = finding
		}
		dispositions := []any{}
		for _, v := range reviewArray(doc.Get("dispositions")) {
			entry := v.(*pyjson.Object).Copy()
			entry.Set("finding", byID[pyjson.Str(entry.Get("candidate_id"))])
			dispositions = append(dispositions, entry)
		}
		history = append(history, pyjson.O("execution_id", row.Get("execution_id"), "review_generation", row.Get("generation"), "head_sha", row.Get("head_sha"), "request_sha256", row.Get("request_sha256"), "result_sha256", row.Get("result_sha256"), "status", doc.Get("status"), "dispositions", dispositions))
	}
	return history, nil
}
func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}
func (s *Store) ReviewLatestCompleted(repo string, issue int, exclude string) (*ReviewExecution, error) {
	return reviewTyped[ReviewExecution](s.conn, `SELECT e.* FROM review_executions e JOIN agent_runs r ON r.run_id=e.agent_run_id WHERE r.repository_full_name=$1 AND r.github_issue_number=$2 AND e.state='completed' AND ($3::uuid IS NULL OR e.execution_id<>$3::uuid) ORDER BY e.generation DESC LIMIT 1`, repo, issue, nullableString(exclude))
}
func (s *Store) ReviewLineageStandard(repo string, issue int) (bool, error) {
	var required bool
	err := s.conn.QueryRow(reviewContext, `SELECT EXISTS(SELECT 1 FROM review_workflow_selections s JOIN agent_runs r ON r.run_id=s.agent_run_id WHERE r.repository_full_name=$1 AND r.github_issue_number=$2 AND (s.review_input->'profile_assessment'->>'profile'=$3 OR (s.selected_at IS NOT NULL AND COALESCE(s.workflow_configuration->>'profile',$3)=$3)))`, repo, issue, reviewprotocol.Standard).Scan(&required)
	return required, err
}

// ApplyCurrentResult calls onApplied inside the application transaction. A
// current replay supplies the locked pre-update run and recorded result; first
// application supplies the re-read run and applied result. Hook errors roll
// back every application write, including consumption and budget changes.
func (s *Store) applyCurrentResult(repo string, issue int, id, head string, onApplied func(*ReviewTx, *pyjson.Object, *pyjson.Object) error, growth ...MeasureReviewGrowth) (applied *pyjson.Object, err error) {
	err = lockReviewRun(s, repo, issue, reviewOne, func(tx *ReviewTx, run *pyjson.Object) error {
		result, e := reviewOne(tx.tx, `SELECT e.*,rr.status AS result_status,rr.review_mode,rr.applied_at,rr.next_step AS result_next_step FROM review_executions e JOIN review_results rr USING(execution_id) WHERE e.execution_id=$1 FOR UPDATE OF e,rr`, id)
		if e != nil {
			return e
		}
		if result == nil {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review execution has no durable result")
		}
		if result.Get("agent_run_id") != run.Get("run_id") || run.Get("runner_id") != s.Identity.Runner || run.Get("machine_id") != s.Identity.Machine {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review result is not owned by this run and runner")
		}
		if result.Get("head_sha") != head {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review result HEAD does not match the expected HEAD")
		}
		doc, _, e := reviewResultContext(tx.tx, id, true)
		if e != nil {
			return e
		}
		meta := reviewObject(run.Get("metadata"))
		coordinates := meta.Get("review_execution_id") == id && pyjson.Equal(result.Get("generation"), ReviewGeneration(meta))
		current := coordinates && result.Get("state") == "completed" && run.Get("pr_number") == nil
		if result.Get("applied_at") != nil {
			applied, e = reviewOne(tx.tx, "SELECT * FROM review_results WHERE execution_id=$1", id)
			if e != nil {
				return e
			}
			replayStatus := map[any]string{"fix": "fixing", "blocked": "blocked", "open_pr": "reviewing"}[result.Get("result_next_step")]
			if !current || run.Get("status") != replayStatus {
				applied.Set("next_step", "stale")
			} else if onApplied != nil {
				if e = onApplied(tx, run, applied); e != nil {
					return e
				}
			}
			applied.Set("first_application", false)
			return nil
		}
		if !coordinates {
			applied, e = reviewOne(tx.tx, "UPDATE review_results SET applied_at=now(),next_step='stale' WHERE execution_id=$1 RETURNING *", id)
			if e == nil {
				applied.Set("first_application", false)
			}
			return e
		}
		if !current || run.Get("status") != "reviewing" {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "current review result is not eligible for application")
		}
		used := reviewInt(run.Get("local_review_fix_rounds_used"))
		cycle := reviewInt(run.Get("local_review_budget_cycle"))
		if cycle == 0 {
			cycle = 1
		}
		var measure MeasureReviewGrowth
		if len(growth) != 0 {
			measure = growth[0]
		}
		next, status, newUsed, reason, e := tx.decideLocalReview(run, result, doc, used, measure)
		if e != nil {
			return e
		}
		applied, e = reviewOne(tx.tx, `UPDATE review_results SET applied_at=now(),next_step=$1,budget_cycle=$2,fix_rounds_used=$3 WHERE execution_id=$4 RETURNING *`, next, cycle, newUsed, id)
		if e != nil {
			return e
		}
		if _, e = tx.tx.Exec(reviewContext, "UPDATE review_executions SET consumed_at=COALESCE(consumed_at,now()) WHERE execution_id=$1", id); e != nil {
			return e
		}
		metadata, _ := reviewJSON(pyjson.O("review_execution_consumed", id))
		if _, e = tx.tx.Exec(reviewContext, "UPDATE agent_runs SET "+transitionAssignment("agent_runs.status", "$1")+",block_reason=$2,local_review_fix_rounds_used=$3,metadata=metadata || $4::jsonb WHERE run_id=$5", status, reason, newUsed, metadata, run.Get("run_id")); e != nil {
			return e
		}
		updated, e := reviewOne(tx.tx, "SELECT * FROM agent_runs WHERE run_id=$1", run.Get("run_id"))
		if e != nil {
			return e
		}
		if onApplied != nil {
			if e = onApplied(tx, updated, applied); e != nil {
				return e
			}
		}
		applied.Set("first_application", true)
		return nil
	})
	return
}

func (s *Store) ReviewResultDocument(id string) (json.RawMessage, error) {
	doc, _, err := reviewResultContext(s.conn, id, false)
	if err != nil {
		return nil, err
	}
	return pyjson.EncodeEvidence(doc, pyjson.Unicode)
}

func (s *Store) ApplyCurrentResult(repo string, issue int, id, head string, hook func(*ReviewTx, *PMRun, *AppliedReviewResult) error, growth ...MeasureReviewGrowth) (*AppliedReviewResult, error) {
	var onApplied func(*ReviewTx, *pyjson.Object, *pyjson.Object) error
	if hook != nil {
		onApplied = func(tx *ReviewTx, run, applied *pyjson.Object) error {
			current, err := convertRow[PMRun](run, nil)
			if err != nil {
				return err
			}
			result, err := convertRow[AppliedReviewResult](applied, nil)
			if err != nil {
				return err
			}
			return hook(tx, current, result)
		}
	}
	return convertRow[AppliedReviewResult](s.applyCurrentResult(repo, issue, id, head, onApplied, growth...))
}

func (s *Store) ReviewDispositionHistory(repo string, issue int, exclude string) (json.RawMessage, error) {
	history, err := s.reviewDispositionHistory(repo, issue, exclude)
	if err != nil {
		return nil, err
	}
	return pyjson.EncodeEvidence(history, pyjson.Unicode)
}
