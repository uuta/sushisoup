package store

import (
	"errors"
	"fmt"
	"time"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

var ErrCancelRefused = errors.New("cancel refused")
var errCancelEffectApplying = errors.New("a finite PM effect is still applying")

// CommandCancel records an owner cancellation. checkPR reads the recorded PR
// from GitHub while the run row is locked.
func (s *Store) CommandCancel(runID, actor, reason string, checkPR func(string, int) error) error {
	if pytext.Strip(actor) == "" || pytext.Strip(reason) == "" {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "cancel requires an actor and reason")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		err := s.cancelAttempt(runID, actor, reason, checkPR)
		if !errors.Is(err, errCancelEffectApplying) {
			return err
		}
		if time.Now().After(deadline) {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "a finite PM effect is still applying; retry once it settles; nothing was cancelled")
		}
		// The attempt released the run lock so PM can finish the effect.
		time.Sleep(50 * time.Millisecond)
	}
}

func (s *Store) cancelAttempt(runID, actor, reason string, checkPR func(string, int) error) error {
	return s.LockPMRun(runID, func(tx *ReviewTx, run *PMRun) error {
		switch {
		case run.HasWritableIssue():
			return fmt.Errorf("%w: run %s has a task issue; close its issue instead", ErrCancelRefused, runID)
		case run.Status != "blocked":
			return fmt.Errorf("%w: run %s has status %s; use mark-blocked first", ErrCancelRefused, runID, run.Status)
		}
		var writer, applying bool
		err := tx.tx.QueryRow(reviewContext, `SELECT
			COALESCE(bool_or(step_kind='pr_preparation' AND
				(state IN ('running','uncertain') OR effect_state IN ('applying','uncertain'))), false),
			COALESCE(bool_or(run_generation::text=$2 AND effect_state='applying'), false)
			FROM pm_step_executions WHERE agent_run_id=$1`, runID, run.Metadata.Generation).Scan(&writer, &applying)
		switch {
		case err != nil:
			return err
		case writer:
			return fmt.Errorf("%w: run %s has an active or uncertain PR preparation writer", ErrCancelRefused, runID)
		case applying:
			return errCancelEffectApplying
		}
		if run.PRNumber != nil {
			if err := checkPR(run.Repository, *run.PRNumber); err != nil {
				return err
			}
		}
		_, err = tx.tx.Exec(reviewContext, "UPDATE agent_runs SET "+transitionAssignment("status", "'cancelled'")+`,
			block_reason=NULL,locked_by=NULL,lease_until=NULL WHERE run_id=$1`, runID)
		if err != nil {
			return err
		}
		return appendRunEvent(reviewContext, tx.tx, runID, RunEventCancelled, actor, run.Metadata.Generation, pyjson.O("reason", reason))
	})
}
