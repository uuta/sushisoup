package store

import (
	"context"

	"encoding/json"
)

const worktreeCleanupScope = `status='done' AND runner_id=$1 AND machine_id=$2
 AND metadata->>'orchestration_mode'='finite_steps'
 AND NOT EXISTS (SELECT 1 FROM run_events e WHERE e.agent_run_id=agent_runs.run_id AND e.kind='worktree_cleanup')`

func (s *Store) ListWorktreeCleanupRuns() ([]*WatcherRun, error) {
	return reviewAllTyped[WatcherRun](reviewContext, s.conn, "SELECT * FROM agent_runs WHERE "+worktreeCleanupScope+" ORDER BY updated_at", s.Identity.Runner, s.Identity.Machine)
}

// CleanupFinishedWorktree commits an attempt before invoking its destructive
// action. prepare is read-only and returns either a refusal or an intent plus
// action. An interrupted attempt is recorded as uncertain, never replayed.
func (s *Store) CleanupFinishedWorktree(observed *WatcherRun, prepare func(*WatcherRun) (WorktreeCleanup, func() WorktreeCleanup)) error {
	ctx := context.Background()
	// Session ownership spans the reservation commit and filesystem action. A
	// concurrent sweep skips it; connection loss releases the lock but not intent.
	key := "worktree-cleanup:" + observed.RunID
	var locked bool
	if err := s.conn.QueryRow(ctx, "SELECT pg_try_advisory_lock(hashtextextended($1,0))", key).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return nil
	}
	defer s.conn.Exec(ctx, "SELECT pg_advisory_unlock(hashtextextended($1,0))", key)
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	run, err := reviewTyped[WatcherRun](tx, "SELECT * FROM agent_runs WHERE run_id=$1 FOR UPDATE", observed.RunID)
	if err != nil || run == nil {
		return err
	}
	eligible, err := reviewTyped[WatcherRun](tx, "SELECT * FROM agent_runs WHERE "+worktreeCleanupScope+" AND run_id=$3", s.Identity.Runner, s.Identity.Machine, run.RunID)
	if err != nil || eligible == nil {
		return err
	}
	attempt, err := reviewTyped[struct {
		Payload json.RawMessage `json:"payload"`
	}](tx, "SELECT payload FROM run_events WHERE agent_run_id=$1 AND kind=$2 ORDER BY event_id DESC LIMIT 1", run.RunID, RunEventWorktreeCleanupReserved)
	if err != nil {
		return err
	}
	generation := run.Metadata.Generation
	record := func(payload []byte) error {
		return insertRunEvent(ctx, tx, run.RunID, RunEventWorktreeCleanup, "pr-watcher", generation, payload)
	}
	if attempt != nil {
		// The previous process may have removed the worktree. Retain the reserved
		// path/HEAD and uncertainty instead of probing a missing path or retrying.
		if err = record(attempt.Payload); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	recordCleanup := func(payload WorktreeCleanup) error {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		return record(raw)
	}
	payload, action := prepare(run)
	if action == nil {
		if err = recordCleanup(payload); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	intent := payload
	intent.Outcome = "uncertain"
	intent.Reason = "cleanup reserved; outcome unconfirmed; manual inspection required; deletion will not be retried"
	if err = appendTypedRunEvent(ctx, tx, run.RunID, RunEventWorktreeCleanupReserved, "pr-watcher", generation, intent); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	// No action is possible before a confirmed reservation commit. If the
	// following action or event write fails, the durable intent prevents replay.
	payload = action()
	tx, err = s.conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = recordCleanup(payload); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
