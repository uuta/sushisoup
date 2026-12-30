package store

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// CommandCancel verifies the recorded PR under the run lock and commits the
// cancellation and its audit together. verifyClosed may perform a GitHub read.
func (s *Store) CommandCancel(id, actor, reason string, verifyClosed func(string, int) error) error {
	for {
		err := s.pmTransaction(func(tx *ReviewTx) error {
			return tx.cancelRun(id, actor, reason, verifyClosed)
		})
		// PMFinishHuman locks the step before updating the run. If PostgreSQL
		// aborts our transaction during that overlap, recheck the committed state.
		var dbErr *pgconn.PgError
		if !errors.As(err, &dbErr) || dbErr.Code != "40P01" {
			return err
		}
	}
}

func (tx *ReviewTx) cancelRun(id, actor, reason string, verifyClosed func(string, int) error) error {
	var source gh.TaskSource
	var status, repo, generation string
	var pr *int
	err := tx.tx.QueryRow(reviewContext, `SELECT source_repository,status,repository_full_name,
		metadata->>'orchestration_generation',pr_number FROM agent_runs WHERE run_id=$1 FOR UPDATE`, id).
		Scan(&source.SourceRepository, &status, &repo, &generation, &pr)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return reviewprotocol.NewError(reviewprotocol.ClassAgentRunNotFound, fmt.Sprintf("run %s was not found", id))
	case err != nil:
		return err
	case source.HasWritableIssue():
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "run has a task issue; close its issue instead")
	case status != "blocked":
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, fmt.Sprintf("run %s is %s; use mark-blocked first", id, status))
	}
	var prWriter bool
	err = tx.tx.QueryRow(reviewContext, `SELECT EXISTS (
		SELECT FROM pm_step_executions WHERE agent_run_id=$1 AND step_kind='pr_preparation'
		AND (effect_state IN ('applying','uncertain') OR state='uncertain'))`, id).Scan(&prWriter)
	if err != nil {
		return err
	}
	if prWriter {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "run has an applying PR step or an uncertain PR writer")
	}
	if pr != nil {
		if err := verifyClosed(repo, *pr); err != nil {
			return err
		}
	}
	if actor == "" {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "could not identify the authenticated GitHub user")
	}
	// Triage applies only database effects. Retire it before changing the run
	// status so the lifecycle trigger continues to fence active effects.
	if _, err = tx.tx.Exec(reviewContext, `UPDATE pm_step_executions
		SET effect_state='applied',effect_applied_at=now(),error_code='run_cancelled'
		WHERE agent_run_id=$1 AND run_generation=$2 AND step_kind='triage'
		AND effect_state='applying'`, id, generation); err != nil {
		return err
	}
	if _, err = tx.tx.Exec(reviewContext, "UPDATE agent_runs SET "+transitionAssignment("status", "'cancelled'")+
		",block_reason=NULL,locked_by=NULL,lease_until=NULL WHERE run_id=$1", id); err != nil {
		return err
	}
	return appendRunEvent(reviewContext, tx.tx, id, RunEventCancelled, actor, generation, pyjson.O("reason", reason))
}
