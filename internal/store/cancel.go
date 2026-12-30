package store

import (
	"fmt"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

var cancelAssignments = transitionAssignment("agent_runs.status", "'cancelled'") + ", block_reason=NULL, locked_by=NULL, lease_until=NULL"

type CancelStatusError struct{ Status string }

func (e *CancelStatusError) Error() string {
	return fmt.Sprintf("cancel requires a blocked run (current status: %s). Stop the run first with mark-blocked.", e.Status)
}

// CheckCancelEligibility is shared by the command and its locked recheck.
func (r *PMRun) CheckCancelEligibility() error {
	switch {
	case r == nil:
		return reviewprotocol.NewError(reviewprotocol.ClassAgentRunNotFound, "agent_runs row was not found")
	case r.Status != "blocked":
		return &CancelStatusError{Status: r.Status}
	case r.Metadata.Mode != "finite_steps":
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "cancel requires a finite_steps run")
	}
	return nil
}

// CommandCancel commits the transition and its audit against the run checked by
// the owner command, including the coordinates used for the GitHub reads.
func (s *Store) CommandCancel(checked *PMRun, actor, reason string) error {
	if pytext.Strip(actor) == "" || pytext.Strip(reason) == "" {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "cancel requires an actor and reason")
	}
	return s.LockPMRun(checked.RunID, func(tx *ReviewTx, run *PMRun) error {
		if err := run.CheckCancelEligibility(); err != nil {
			return err
		}
		if run.Metadata.Generation != checked.Metadata.Generation || run.Repository != checked.Repository || run.Issue != checked.Issue ||
			run.Branch != checked.Branch || run.WorktreeBasename != checked.WorktreeBasename || !equalPRNumber(run.PRNumber, checked.PRNumber) {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "run changed while checking cancellation; retry cancel")
		}
		// Starting a PR effect also locks the run and requires reviewing.
		// An applying intent can have started its writer before recording a PID.
		var unresolved bool
		err := tx.tx.QueryRow(reviewContext, `SELECT EXISTS (
 SELECT 1 FROM pm_step_executions
 WHERE agent_run_id=$1 AND run_generation=$2 AND step_kind='pr_preparation'
 AND effect_state IN ('applying','uncertain'))`, run.RunID, run.Metadata.Generation).Scan(&unresolved)
		if err != nil {
			return err
		}
		if unresolved {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "PR preparation is applying or uncertain; inspect and resolve its writer before cancelling")
		}
		_, err = tx.tx.Exec(reviewContext, "UPDATE agent_runs SET "+cancelAssignments+`,
 metadata=metadata || jsonb_build_object('cancel_reason',$2::text) WHERE run_id=$1`, run.RunID, reason)
		if err != nil {
			return err
		}
		return appendRunEvent(reviewContext, tx.tx, run.RunID, RunEventCancelled, actor,
			run.Metadata.Generation, pyjson.O("reason", reason))
	})
}

func equalPRNumber(a, b *int) bool {
	return a == b || a != nil && b != nil && *a == *b
}
