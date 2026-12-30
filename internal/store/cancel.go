package store

import (
	"encoding/json"
	"fmt"

	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// CommandCancel holds the run row from the PR effect check through verification
// and commit. PR preparation must lock the same row to enter applying.
func (s *Store) CommandCancel(runID, actor, reason string, verify func(*PMRun, string) (*int, error)) error {
	if pytext.Strip(actor) == "" || pytext.Strip(reason) == "" {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "cancel requires an actor and reason")
	}
	return s.LockPMRun(runID, func(tx *ReviewTx, run *PMRun) error {
		if run.Status != "blocked" {
			return reviewprotocol.NewError(reviewprotocol.ClassValueError,
				fmt.Sprintf("run %s has status %s; stop the run first with mark-blocked", runID, run.Status))
		}
		if run.Metadata.Mode != "finite_steps" {
			return reviewprotocol.NewError(reviewprotocol.ClassValueError, "cancel requires a finite_steps run; legacy PM runs are read-only")
		}
		var prUnresolved bool
		var recordedPath string
		err := tx.tx.QueryRow(reviewContext, `SELECT EXISTS (
			SELECT 1 FROM pm_step_executions WHERE agent_run_id=$1 AND step_kind='pr_preparation'
			AND (effect_state='applying' OR (effect_state='uncertain' AND effect_process_completed_at IS NULL))
		), COALESCE((
			SELECT payload->>'path' FROM run_events WHERE agent_run_id=$1 AND generation=$2
			AND kind='`+RunEventWorktreeAssigned+`' ORDER BY event_id DESC LIMIT 1
		), (
			SELECT input->>'worktree' FROM pm_step_executions WHERE agent_run_id=$1 AND run_generation=$2
			AND step_kind='planning' ORDER BY enqueued_at DESC LIMIT 1
		), '')`, runID, run.Metadata.Generation).Scan(&prUnresolved, &recordedPath)
		if err != nil {
			return err
		}
		if prUnresolved {
			return reviewprotocol.NewError(reviewprotocol.ClassValueError, "PR preparation is in flight or unresolved; resolve the PR effect before cancelling")
		}
		pr, err := verify(run, recordedPath)
		if err != nil {
			return err
		}
		audit := struct {
			Reason        string          `json:"reason"`
			PreviousBlock *string         `json:"previous_block_reason"`
			Siblings      json.RawMessage `json:"projection_siblings,omitempty"`
		}{Reason: reason, PreviousBlock: run.BlockReason}
		if run.HasWritableIssue() {
			// Keep the projector quiet for rows whose projection inputs did not
			// change independently of this cancellation.
			err = tx.tx.QueryRow(reviewContext, `SELECT COALESCE(jsonb_object_agg(r.run_id, jsonb_build_object('state', `+projectionStateSQL+`, 'receipt', `+projectionReceiptSQL+`)), '{}'::jsonb)
				FROM agent_runs r WHERE r.repository_full_name=$1 AND r.github_issue_number=$2
				AND r.source_repository='' AND r.run_id<>$3`, run.Repository, run.Issue, runID).Scan(&audit.Siblings)
			if err != nil {
				return err
			}
		}
		tag, err := tx.tx.Exec(reviewContext, "UPDATE agent_runs SET "+transitionAssignment("status", "'cancelled'")+`,
			block_reason=NULL,locked_by=NULL,lease_until=NULL,pr_number=COALESCE(pr_number,$2)
			WHERE run_id=$1 AND status='blocked'`, runID, pr)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "the blocked run could not be updated")
		}
		return appendTypedRunEvent(reviewContext, tx.tx, runID, RunEventCancelled, actor, run.Metadata.Generation, audit)
	})
}
