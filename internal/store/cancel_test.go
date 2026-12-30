package store

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func TestCommandCancel(t *testing.T) {
	for _, tc := range []struct {
		name, refusal, prEffect, triageAction string
		pr, checkPR, unidentified             bool
	}{
		{name: "no PR"},
		{name: "closed PR", pr: true, checkPR: true},
		{name: "open PR", pr: true, checkPR: true, refusal: "PR open"},
		{name: "unreadable PR", pr: true, checkPR: true, refusal: "PR unreadable"},
		{name: "task issue", refusal: "close its issue instead", unidentified: true},
		{name: "other status", refusal: "is reviewing; use mark-blocked first", unidentified: true},
		{name: "unidentified actor", refusal: "could not identify the authenticated GitHub user", unidentified: true},
		{name: "unknown ID", refusal: "was not found"},
		{name: "applying PR", refusal: "applying PR step", prEffect: "applying"},
		{name: "uncertain PR", refusal: "uncertain PR writer", prEffect: "uncertain"},
		{name: "interrupted triage", triageAction: "human_attention"},
		{name: "applying prepare-pr triage", triageAction: "prepare_pr"},
		{name: "applying fix triage with closed PR", triageAction: "fix", pr: true, checkPR: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testStore(t)
			var id string
			switch {
			case tc.prEffect != "":
				seedPRPreparation(t, s)
				id = testRunID(t, s, "o/r", 1)
			case tc.triageAction != "":
				id = seedCancelTriage(t, s, tc.triageAction)
			default:
				id = projectionSeed(t, s, 1, "reviewing", nil).RunID
			}
			if tc.name != "task issue" {
				makeRunExternal(t, s)
			}
			if tc.name != "other status" {
				launcherExec(t, s, `UPDATE agent_runs SET status='blocked',block_reason='fixture',
					block_source='human_attention',locked_by='old-owner',lease_until=now()+interval '1 hour',
					pr_number=CASE WHEN $1 THEN 7 END`, tc.pr)
			}
			if tc.prEffect != "" {
				launcherExec(t, s, `UPDATE pm_step_executions
					SET state='failed',effect_state=$1 WHERE step_kind='pr_preparation'`, tc.prEffect)
			}
			before := cancelRunRow(t, s, id)
			requested := id
			if tc.name == "unknown ID" {
				requested = "00000000-0000-0000-0000-000000000000"
			}
			calls := 0
			actor := "operator"
			if tc.unidentified {
				actor = ""
			}
			err := s.CommandCancel(requested, actor, "approved 理由", func(repo string, number int) error {
				calls++
				require.Equal(t, "o/r", repo)
				require.Equal(t, 7, number)
				if tc.refusal != "" {
					return errors.New(tc.refusal)
				}
				return nil
			})
			if tc.checkPR {
				require.Equal(t, 1, calls)
			} else {
				require.Zero(t, calls)
			}
			if tc.refusal != "" {
				require.ErrorContains(t, err, tc.refusal)
				require.True(t, pyjson.Equal(before, cancelRunRow(t, s, id)))
				require.Empty(t, cancelEvents(t, s, id))
				return
			}
			require.NoError(t, err)
			requireCancelled(t, s, id)
			if tc.triageAction != "" {
				step := pmTestStep(t, s)
				require.Equal(t, "applied", step.Get("effect_state"))
				require.Equal(t, "run_cancelled", step.Get("error_code"))
				children, err := reviewAll(s.conn, "SELECT step_execution_id FROM pm_step_executions WHERE parent_step_execution_id=$1", pmTestID)
				require.NoError(t, err)
				require.Empty(t, children)
			}
			after := cancelRunRow(t, s, id)
			for _, key := range []string{"pr_number", "branch_name", "worktree_basename", "metadata"} {
				require.True(t, pyjson.Equal(before.Get(key), after.Get(key)), key)
			}
			require.ErrorContains(t, s.CommandCancel(id, "another-user", "repeat", nil), "is cancelled")
			require.True(t, pyjson.Equal(after, cancelRunRow(t, s, id)))
			require.Len(t, cancelEvents(t, s, id), 1)
			if tc.name == "no PR" {
				result, err := s.CommandResume(id, false, "operator", "continue")
				require.NoError(t, err)
				require.Equal(t, "ready", result.Status)
			}
		})
	}
}

func TestCommandCancelConcurrentTriage(t *testing.T) {
	s, url := testStore(t)
	id := seedCancelTriage(t, s, "human_attention")
	makeRunExternal(t, s)
	launcherExec(t, s, `UPDATE agent_runs SET pr_number=NULL,block_reason='fixture'`)
	ctx := t.Context()
	worker, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer worker.Close(ctx)
	tx, err := worker.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx)
	// Pause PMFinishHuman between its two statements while cancel locks the run.
	row, err := reviewOne(tx, pmFinishHumanEffect1SQL, pmTestID)
	require.NoError(t, err)
	require.NotNil(t, row)
	cancelPID := s.conn.PgConn().PID()
	result := make(chan error, 1)
	go func() { result <- s.CommandCancel(id, "operator", "approved 理由", nil) }()
	require.Eventually(t, func() bool {
		var waiting bool
		err := tx.QueryRow(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids($1))", cancelPID).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 10*time.Millisecond)
	_, err = tx.Exec(ctx, pmFinishHumanEffect2SQL, "triage", id)
	if err == nil {
		require.NoError(t, tx.Commit(ctx))
	} else {
		var dbErr *pgconn.PgError
		require.ErrorAs(t, err, &dbErr)
		require.Equal(t, "40P01", dbErr.Code)
		require.NoError(t, tx.Rollback(ctx))
	}
	require.NoError(t, <-result)
	requireCancelled(t, s, id)
}

func makeRunExternal(t *testing.T, s *Store) {
	t.Helper()
	launcherExec(t, s, `UPDATE agent_runs SET source_repository='source/project',approved_task='{"title":"Approved","body":"Task"}'`)
}

func seedCancelTriage(t *testing.T, s *Store, action string) string {
	t.Helper()
	seedCommandResult(t, s, "clean", "")
	id := testRunID(t, s, "o/r", 1)
	launcherExec(t, s, `UPDATE agent_runs SET status='blocked',block_reason='fixture' WHERE run_id=$1`, id)
	launcherExec(t, s, `INSERT INTO pm_step_executions
		(step_execution_id,agent_run_id,run_generation,step_kind,source_review_execution_id,dedupe_key,
		 input_sha256,input,state,deadline_at,result,result_sha256,completed_at)
		SELECT $2, run_id,(metadata->>'orchestration_generation')::uuid,'triage',$3,'fixture',repeat('0',64),
		 '{}','completed',now()+interval '1 hour',jsonb_build_object('action',$4::text,'human_attention_reason','triage'),
		 repeat('0',64),now() FROM agent_runs WHERE run_id=$1`, id, pmTestID, selectionExecution, action)
	step, err := s.PMBeginEffect(pmTestID)
	require.NoError(t, err)
	require.NotNil(t, step)
	require.Equal(t, "applying", step.EffectState)
	if action == "human_attention" {
		launcherExec(t, s, `UPDATE pm_step_executions SET effect_started_at=now()-interval '1 hour' WHERE step_execution_id=$1`, pmTestID)
	}
	return id
}

func cancelRunRow(t *testing.T, s *Store, id string) *pyjson.Object {
	t.Helper()
	row, err := reviewOne(s.conn, "SELECT * FROM agent_runs WHERE run_id=$1", id)
	require.NoError(t, err)
	require.NotNil(t, row)
	return row
}

func cancelEvents(t *testing.T, s *Store, id string) []*pyjson.Object {
	t.Helper()
	events, err := reviewAll(s.conn, "SELECT * FROM run_events WHERE agent_run_id=$1 AND kind=$2", id, RunEventCancelled)
	require.NoError(t, err)
	return events
}

func requireCancelled(t *testing.T, s *Store, id string) {
	t.Helper()
	run := cancelRunRow(t, s, id)
	require.Equal(t, "cancelled", run.Get("status"))
	for _, key := range []string{"block_reason", "block_source", "locked_by", "lease_until"} {
		require.Nil(t, run.Get(key), key)
	}
	events := cancelEvents(t, s, id)
	require.Len(t, events, 1)
	require.Equal(t, "operator", events[0].Get("actor"))
	require.Equal(t, "approved 理由", reviewObject(events[0].Get("payload")).Get("reason"))
}
