package store

import (
	"fmt"

	"github.com/uuta/sushisoup/internal/basesync"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

type RewriteDefect struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

type RewritePlan struct {
	Title, URL, Contract string
	InitialBase, HeadSHA string
	Defects              []RewriteDefect
	RestoreSHA           string
	ReservedRestore      basesync.RestoreOutcome
}

type ReviewRewrite struct {
	StepID     string `json:"step_id"`
	RestoreSHA string `json:"restore_sha"`
}

const rewriteStepEvent = `w.kind='local_review_rewrite' AND w.agent_run_id=s.agent_run_id
  AND w.generation=s.run_generation AND w.payload->>'step_id'=s.step_execution_id::text`

func engineerBase(db reviewDB, step *pyjson.Object) (any, error) {
	input := reviewObject(step.Get("input"))
	if input.Get("rewrite") != true {
		return input.Get("base_sha"), nil
	}
	row, err := reviewOne(db, `SELECT w.payload->>'restore_sha' AS base FROM pm_step_executions s
JOIN run_events w ON `+rewriteStepEvent+` WHERE s.step_execution_id=$1`, step.Get("step_execution_id"))
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, rewriteFenceError()
	}
	return row.Get("base"), nil
}

func rewriteFenceError() error {
	return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "local review rewrite authorization changed")
}

func (tx *ReviewTx) rewriteStep(run *pyjson.Object, id, generation string) (*pyjson.Object, error) {
	meta := reviewObject(run.Get("metadata"))
	if run.Get("status") != "fixing" || run.Get("pr_number") != nil || meta.Get("orchestration_generation") != generation {
		return nil, rewriteFenceError()
	}
	row, err := reviewOne(tx.tx, `SELECT s.source_review_execution_id,e.head_sha,e.generation,
  (SELECT w.payload->>'restore_sha' FROM run_events w WHERE `+rewriteStepEvent+`) AS restore_sha
FROM pm_step_executions s JOIN review_executions e ON e.execution_id=s.source_review_execution_id
JOIN review_results rr USING (execution_id) JOIN agent_runs r ON r.run_id=s.agent_run_id
WHERE s.step_execution_id=$1 AND s.agent_run_id=$2 AND s.run_generation=$3 AND e.execution_id=$4
  AND e.agent_run_id=r.run_id AND e.state='completed' AND rr.status='fix_required' AND rr.next_step='fix'
  AND rr.applied_at IS NOT NULL AND s.step_kind='fix_handoff' AND s.effect_state='applying'
  AND s.state='completed' AND s.result->>'action'='handoff_engineer'
  AND `+reviewRewriteAuthorized, id, run.Get("run_id"), generation, meta.Get("review_execution_id"))
	if row == nil && err == nil {
		err = rewriteFenceError()
	}
	return row, err
}

func reservedRestore(db reviewDB, runID, generation, stepID string) (*basesync.RestoreOutcome, error) {
	return reviewTyped[basesync.RestoreOutcome](db, `SELECT payload->>'base_sha' AS base_sha,payload->>'restore_sha' AS restore_sha
FROM run_events WHERE agent_run_id=$1 AND generation=$2 AND kind=$3 AND payload->>'step_id'=$4`,
		runID, generation, RunEventRestoreReserved, stepID)
}

func (s *Store) PMReserveRestore(run *PMRun, job *PMStep, restore basesync.RestoreOutcome) error {
	return s.finiteLocked(run.Repository, run.Issue, func(tx *ReviewTx, current *pyjson.Object) error {
		step, err := tx.rewriteStep(current, job.ID, job.Generation)
		if err != nil {
			return err
		}
		old, err := reservedRestore(tx.tx, run.RunID, job.Generation, job.ID)
		if err != nil {
			return err
		}
		if old != nil || step.Get("restore_sha") != nil {
			return rewriteFenceError()
		}
		return tx.localReviewEvent(current, RunEventRestoreReserved, pyjson.O("step_id", job.ID,
			"review_execution_id", step.Get("source_review_execution_id"), "head_sha", step.Get("head_sha"),
			"base_sha", restore.BaseSHA, "restore_sha", restore.RestoreSHA))
	})
}

func (s *Store) PMRewritePlan(run *PMRun, job *PMStep) (plan *RewritePlan, err error) {
	err = s.finiteLocked(run.Repository, run.Issue, func(tx *ReviewTx, current *pyjson.Object) error {
		step, e := tx.rewriteStep(current, job.ID, job.Generation)
		if e != nil {
			return e
		}
		row, e := reviewOne(tx.tx, `SELECT i.title,i.body,p.input->>'base_sha' AS initial
FROM work_records w JOIN issue_snapshots i ON i.work_record_id=w.id
JOIN pm_step_executions p ON p.agent_run_id=w.agent_run_id AND p.run_generation=i.run_generation
WHERE w.agent_run_id=$1 AND i.run_generation=$2 AND p.step_kind='planning' AND p.effect_state='applied'
ORDER BY p.enqueued_at LIMIT 1`, current.Get("run_id"), job.Generation)
		if e != nil {
			return e
		}
		if row == nil || !pyjson.Truthy(row.Get("initial")) {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "rewrite requires the original assignment and claimed issue snapshot")
		}
		findings, e := reviewAllTyped[RewriteDefect](reviewContext, tx.tx, `SELECT d.result_title AS title,d.result_description AS description
FROM review_executions e JOIN engineer_submissions sub ON sub.submission_id=e.candidate_submission_id
JOIN review_results rr ON rr.execution_id=e.execution_id
JOIN review_finding_dispositions d ON d.execution_id=e.execution_id
WHERE e.agent_run_id=$1 AND sub.agent_run_id=e.agent_run_id AND sub.run_generation=$2
  AND e.generation<=$3 AND e.state='completed' AND rr.applied_at IS NOT NULL
  AND d.disposition='accepted_must_fix'
ORDER BY e.generation,d.finding_ordinal`, current.Get("run_id"), job.Generation, step.Get("generation"))
		if e != nil {
			return e
		}
		plan = &RewritePlan{
			Title: pyjson.Str(row.Get("title")), Contract: pyjson.Str(row.Get("body")),
			URL:         fmt.Sprintf("https://github.com/%s/issues/%d", run.Repository, run.Issue),
			InitialBase: pyjson.Str(row.Get("initial")), HeadSHA: pyjson.Str(step.Get("head_sha")),
		}
		plan.RestoreSHA, _ = step.Get("restore_sha").(string)
		reserved, e := reservedRestore(tx.tx, run.RunID, job.Generation, job.ID)
		if e != nil {
			return e
		}
		if reserved != nil {
			plan.ReservedRestore = *reserved
		}
		for _, f := range findings {
			plan.Defects = append(plan.Defects, *f)
		}
		return nil
	})
	return
}

func (s *Store) PMRecordRewrite(run *PMRun, job *PMStep, closed string, restore basesync.RestoreOutcome) (*PMRun, error) {
	if !reviewMember(closed, "closed", "absent") || restore.BaseSHA == "" || restore.RestoreSHA == "" {
		return nil, rewriteFenceError()
	}
	err := s.finiteLocked(run.Repository, run.Issue, func(tx *ReviewTx, current *pyjson.Object) error {
		step, e := tx.rewriteStep(current, job.ID, job.Generation)
		if e != nil {
			return e
		}
		reserved, e := reservedRestore(tx.tx, run.RunID, job.Generation, job.ID)
		if e != nil {
			return e
		}
		if reserved == nil || *reserved != restore {
			return rewriteFenceError()
		}
		bound, e := convertRow[PMRun](current, nil)
		if e != nil {
			return e
		}
		old, e := bound.Binding.Identity()
		if e != nil {
			return e
		}
		expected, e := run.Binding.Identity()
		if e != nil || expected != old || step.Get("restore_sha") != nil {
			return rewriteFenceError()
		}
		var already bool
		if e = tx.tx.QueryRow(reviewContext, `SELECT EXISTS (SELECT 1 FROM run_events WHERE agent_run_id=$1 AND generation=$2 AND kind=$3)`,
			run.RunID, job.Generation, RunEventRewrite).Scan(&already); e != nil {
			return e
		}
		if already {
			return rewriteFenceError()
		}
		terminal := pyjson.O()
		for _, key := range []string{"herdr_session", "herdr_workspace_id", "herdr_pane_id", "herdr_agent_name", "herdr_terminal_id"} {
			terminal.Set(key, current.Get(key))
		}
		meta := reviewObject(current.Get("metadata"))
		for _, key := range []string{"herdr_workspace_close", "engineer_delivery", "engineer_assignment"} {
			terminal.Set(key, meta.Get(key))
		}
		if e = tx.localReviewEvent(current, RunEventRewrite, pyjson.O("step_id", job.ID, "review_execution_id", step.Get("source_review_execution_id"),
			"base_sha", restore.BaseSHA, "restore_sha", restore.RestoreSHA, "close_outcome", closed, "previous_terminal", terminal)); e != nil {
			return e
		}
		_, e = tx.tx.Exec(reviewContext, `UPDATE agent_runs SET herdr_session=NULL,herdr_workspace_id=NULL,
  herdr_pane_id=NULL,herdr_agent_name=NULL,herdr_terminal_id=NULL,
  metadata=metadata - ARRAY['herdr_workspace_close','engineer_delivery','engineer_assignment'] WHERE run_id=$1`, run.RunID)
		return e
	})
	if err != nil {
		return nil, err
	}
	return s.ReadPMRun(run.Repository, run.Issue)
}
