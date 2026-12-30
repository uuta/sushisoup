package store

import (
	"context"
	"fmt"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// CommandResume changes a blocked or cancelled run and appends its audit in the same
// transaction. A losing concurrent caller cannot reset budgets or append history.
func (s *Store) CommandResume(runID string, reset bool, actor, reason string, verify func(*PMRun) error) (*ResumeResult, error) {
	if pytext.Strip(actor) == "" || pytext.Strip(reason) == "" {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "resume requires an actor and reason")
	}
	tx, err := s.conn.Begin(reviewContext)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(reviewContext)
	coordinates, err := reviewTyped[PMRun](tx, "SELECT repository_full_name,github_issue_number FROM agent_runs WHERE run_id=$1", runID)
	if coordinates, err = requireCommandRow(coordinates, err); err != nil {
		return nil, err
	}
	if err := lockIssue(reviewContext, tx, coordinates.Repository, coordinates.Issue); err != nil {
		return nil, err
	}
	run, err := readResumeRun(tx, "run_id=$1 FOR UPDATE", runID)
	if err != nil {
		return nil, err
	}
	if err := resumeRunEligibility(run, runID); err != nil {
		return nil, err
	}
	if verify != nil {
		current, err := reviewTyped[PMRun](tx, reviewRunQuery, runID)
		if err != nil {
			return nil, err
		}
		if err := verify(current); err != nil {
			return nil, err
		}
	}
	cancelled := run.Get("status") == "cancelled"
	audit := pyjson.O("actor", actor, "reason", reason, "reset_fix_rounds", reset,
		"previous_block_reason", run.Get("block_reason"), "previous_pr_review_fix_rounds", run.Get("pr_review_fix_rounds"))
	details := pyjson.O("previous_status", run.Get("status"), "previous_cancel_reason", run.Get("cancel_reason"))
	terminalReset := ""
	metadata := "metadata"
	if cancelled {
		terminal := pyjson.O()
		for _, key := range []string{"session", "workspace_id", "pane_id", "agent_name", "terminal_id"} {
			terminal.Set(key, run.Get("herdr_"+key))
		}
		for _, key := range []string{"herdr_workspace_close", "engineer_delivery", "engineer_assignment"} {
			terminal.Set(key, run.Get(key))
		}
		details.Set("previous_terminal", terminal)
		metadata += " - ARRAY['cancel_reason','herdr_workspace_close','engineer_delivery','engineer_assignment']"
		terminalReset = ",herdr_session=NULL,herdr_workspace_id=NULL,herdr_pane_id=NULL,herdr_agent_name=NULL,herdr_terminal_id=NULL"
	}
	status := "ready"
	rejected, preview, err := resumePreparation(tx, run)
	if err != nil {
		return nil, err
	}
	var stepID string
	switch {
	case rejected != nil:
		stepID, err = copyPMStep(tx, rejected, formatResumeKey(rejected))
		if err != nil {
			return nil, err
		}
		if stepID == "" {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "PR preparation already has a resume step; nothing resumed")
		}
	case preview != nil:
		stepID = preview.ID
	}
	if stepID != "" {
		status = "reviewing"
		details.Set("resumed_status", status)
		details.Set("resumed_pr_preparation_step_id", stepID)
	}
	auditRaw, err := reviewJSON(audit)
	if err != nil {
		return nil, err
	}
	row, err := reviewOne(tx, "UPDATE agent_runs SET "+transitionAssignment("status", "$4")+`,block_reason=NULL,
  locked_by=NULL,lease_until=NULL,
  pr_review_fix_rounds=CASE WHEN $2 THEN 0 ELSE pr_review_fix_rounds END,
  metadata=jsonb_set(`+metadata+`,'{resume_history}',COALESCE(metadata->'resume_history','[]'::jsonb) ||
   jsonb_build_array($3::jsonb || jsonb_build_object('resumed_at',statement_timestamp())))`+terminalReset+`
  WHERE run_id=$1 RETURNING metadata->'resume_history'->-1 AS event`, run.Get("run_id"), reset, auditRaw, status)
	if err != nil {
		return nil, err
	}
	// Change the run status before rearming its effect. Applying effects fence
	// run transitions, and both changes must commit together.
	if preview != nil {
		tag, err := tx.Exec(reviewContext, `UPDATE pm_step_executions SET effect_state='applying',effect_applied_at=NULL,error_code=NULL
WHERE step_execution_id=$1 AND effect_state='applied' AND error_code IS NOT NULL`, preview.ID)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() != 1 {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "residual PR preparation changed; nothing resumed")
		}
	}
	event := reviewObject(row.Get("event"))
	for _, field := range details.Fields {
		event.Set(field.Key, field.Value)
	}
	if err = appendRunEvent(reviewContext, tx, pyjson.Str(run.Get("run_id")), RunEventResumed,
		actor, pyjson.Str(run.Get("generation")), event); err != nil {
		return nil, err
	}
	raw, err := pyjson.Encode(event, pyjson.Unicode)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(reviewContext); err != nil {
		return nil, err
	}
	return &ResumeResult{Status: status, PreviousStatus: pyjson.Str(event.Get("previous_status")), ResumedAt: pyjson.Str(event.Get("resumed_at")), Audit: raw}, nil
}

func readResumeRun(db reviewDB, where string, args ...any) (*pyjson.Object, error) {
	return reviewOne(db, `SELECT run_id,status,pr_number,block_reason,pr_review_fix_rounds,
		herdr_session,herdr_workspace_id,herdr_pane_id,herdr_agent_name,herdr_terminal_id,
		metadata->>'orchestration_mode' AS mode, metadata->>'orchestration_generation' AS generation,
		metadata->'cancel_reason' AS cancel_reason,
		metadata->'herdr_workspace_close' AS herdr_workspace_close,
		metadata->'engineer_delivery' AS engineer_delivery,
		metadata->'engineer_assignment' AS engineer_assignment
		FROM agent_runs WHERE `+where, args...)
}

func resumeRunEligibility(run *pyjson.Object, ref string) error {
	if run != nil && run.Get("mode") != "finite_steps" {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "resume requires a finite_steps run; legacy PM runs are read-only; nothing committed")
	}
	switch reviewObject(run).Get("status") {
	case "cancelled":
		if run.Get("pr_number") != nil {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "cancelled run already has a PR; create a new Issue; nothing committed")
		}
		closeState := reviewObject(run.Get("herdr_workspace_close")).Get("state")
		if pyjson.Truthy(run.Get("herdr_workspace_id")) && !reviewMember(closeState, "closed", "absent") {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "cancelled workspace must have a confirmed closed/absent marker; wait for cleanup or inspect the workspace; nothing committed")
		}
	case "blocked":
	default:
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("refusing to resume %s: expected exactly one blocked or cancelled run, changed 0 rows; nothing committed", ref))
	}
	return nil
}

func formatResumeKey(rejected *pyjson.Object) string {
	return "resume:" + pyjson.Str(rejected.Get("step_execution_id")) + ":retry"
}

func resumePreparation(db reviewDB, run *pyjson.Object) (*pyjson.Object, *PMStep, error) {
	if run.Get("status") != "blocked" || run.Get("pr_number") != nil {
		return nil, nil, nil
	}
	rejected, err := prFormatToResume(db, run)
	if err != nil || rejected != nil {
		return rejected, nil, err
	}
	preview, err := residualPreviewToResume(db, run)
	return nil, preview, err
}

// CanResumeRun checks the durable prerequisites for a plain resume without writing.
func (s *Store) CanResumeRun(ctx context.Context, id string) (bool, error) {
	run, err := readResumeRun(s.conn, "run_id=$1", id)
	if err != nil || run == nil {
		return false, err
	}
	if resumeRunEligibility(run, id) != nil {
		return false, nil
	}
	rejected, _, err := resumePreparation(s.conn, run)
	if err != nil || rejected == nil {
		return err == nil, err
	}
	var existing bool
	err = s.conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pm_step_executions
		WHERE agent_run_id=$1 AND step_kind='pr_preparation' AND dedupe_key=$2)`, id, formatResumeKey(rejected)).Scan(&existing)
	return err == nil && !existing, err
}
