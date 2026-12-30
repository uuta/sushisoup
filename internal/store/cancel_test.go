package store

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

const ownerCancelReason = "Work abandoned after inspection\nKeep the local branch"

func seedCancelRun(t *testing.T, s *Store, pr *int) *PMRun {
	t.Helper()
	watcherSeed(t, s, 1)
	watcherExec(t, s, `UPDATE agent_runs SET status='blocked',block_reason='stopped',pr_number=$1,
 locked_by='worker',lease_until=now()+interval '1 hour',herdr_session='sushisoup',
 herdr_workspace_id='ws',herdr_pane_id='pane',herdr_terminal_id='term',herdr_agent_name='eng-unit'`, pr)
	run, err := s.ReadPMRun(testRunID(t, s, "o/r", 1))
	require.NoError(t, err)
	return run
}

func cancelEvents(t *testing.T, s *Store) []*pyjson.Object {
	t.Helper()
	events, err := reviewAll(s.conn, `SELECT agent_run_id,actor,generation,recorded_at,payload FROM run_events WHERE kind=$1`, RunEventCancelled)
	require.NoError(t, err)
	return events
}

func TestCommandCancelLifecycle(t *testing.T) {
	number := 7
	for _, tc := range []struct {
		name, closeState string
		pr               *int
	}{{"no PR, closed", "closed", nil}, {"no PR, absent", "absent", nil}, {"closed PR", "closed", &number}} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testStore(t)
			run := seedCancelRun(t, s, tc.pr)
			require.NoError(t, s.CommandCancel(run, "operator", ownerCancelReason))
			saved := watcherRun(t, s)
			require.Equal(t, "cancelled", saved.Get("status"))
			for _, field := range []string{"block_reason", "locked_by", "lease_until"} {
				require.Nil(t, saved.Get(field), field)
			}
			require.Equal(t, ownerCancelReason, reviewObject(saved.Get("metadata")).Get("cancel_reason"))
			require.Equal(t, "preserve", reviewObject(saved.Get("metadata")).Get("unmanaged"))
			require.Equal(t, run.WorktreeBasename, saved.Get("worktree_basename"))
			require.Equal(t, run.Branch, saved.Get("branch_name"))

			var refusal *CancelStatusError
			require.ErrorAs(t, s.CommandCancel(run, "operator", "duplicate"), &refusal)
			require.Equal(t, "cancelled", refusal.Status)
			events := cancelEvents(t, s)
			require.Len(t, events, 1)
			require.Equal(t, run.RunID, events[0].Get("agent_run_id"))
			require.Equal(t, "operator", events[0].Get("actor"))
			require.Equal(t, run.Metadata.Generation, events[0].Get("generation"))
			require.NotEmpty(t, events[0].Get("recorded_at"))
			require.Equal(t, ownerCancelReason, reviewObject(events[0].Get("payload")).Get("reason"))

			finished, err := s.ListFinishedWorkspaceRuns()
			require.NoError(t, err)
			require.Len(t, finished, 1)
			require.Equal(t, run.RunID, finished[0].RunID)
			require.Equal(t, run.Binding, finished[0].Binding)
			require.Equal(t, tc.pr, finished[0].PRNumber)
			rows, err := s.ListWorktreeCleanupRuns()
			require.NoError(t, err)
			require.Empty(t, rows)

			require.NotNil(t, run.WorkspaceID)
			closed, err := s.RecordWorkspaceClose(finished[0], WorkspaceClose{State: tc.closeState, WorkspaceID: *run.WorkspaceID})
			require.NoError(t, err)
			require.NotNil(t, closed)
			before := watcherRun(t, s)
			result, err := s.CommandResume(run.RunID, false, "operator", "Work can continue")
			if tc.pr == nil {
				require.NoError(t, err)
				require.Equal(t, "ready", result.Status)
				audit, err := pyjson.Decode(result.Audit)
				require.NoError(t, err)
				require.Equal(t, ownerCancelReason, reviewObject(audit).Get("previous_cancel_reason"))
				require.Nil(t, reviewObject(watcherRun(t, s).Get("metadata")).Get("cancel_reason"))
			} else {
				require.ErrorContains(t, err, "cancelled run already has a PR")
				require.True(t, pyjson.Equal(before, watcherRun(t, s)))
			}
		})
	}
}

func TestCommandCancelFencesAndRollback(t *testing.T) {
	for _, tc := range []struct{ name, sql, message string }{
		{"status", "UPDATE agent_runs SET status='ready'", "current status: ready"},
		{"repo", "UPDATE agent_runs SET repository_full_name='o/other'", "run changed"},
		{"branch", "UPDATE agent_runs SET branch_name='feat/other'", "run changed"},
		{"PR added", "UPDATE agent_runs SET pr_number=8", "run changed"},
		{"generation", `UPDATE agent_runs SET metadata=metadata || '{"orchestration_generation":"bfce1df2-54dd-4657-a426-f67bdf5f820b"}'`, "run changed"},
		{"audit failure", `ALTER TABLE run_events ADD CONSTRAINT refuse_cancel_event CHECK (kind <> 'run_cancelled')`, "refuse_cancel_event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testStore(t)
			run := seedCancelRun(t, s, nil)
			watcherExec(t, s, tc.sql)
			before, err := reviewOne(s.conn, reviewRunQuery, run.RunID)
			require.NoError(t, err)
			require.ErrorContains(t, s.CommandCancel(run, "operator", ownerCancelReason), tc.message)
			after, err := reviewOne(s.conn, reviewRunQuery, run.RunID)
			require.NoError(t, err)
			require.True(t, pyjson.Equal(before, after))
			require.Empty(t, cancelEvents(t, s))
		})
	}
}

func TestCommandCancelRejectsLegacy(t *testing.T) {
	s, _ := testStore(t)
	watcherExec(t, s, `INSERT INTO agent_runs
 (repository_full_name,github_issue_number,parent_branch,branch_name,status,runner_id,machine_id,
  worktree_basename,tmux_window,block_reason,metadata)
 VALUES ('o/r',1,'main','feat/1','blocked','runner','machine','1','audit','legacy stop',
  '{"orchestration_mode":"legacy_pm","orchestration_generation":"d81cb84c-803b-4e70-835a-99702c108cac"}')`)
	before := watcherRun(t, s)
	run, err := s.ReadPMRun(testRunID(t, s, "o/r", 1))
	require.NoError(t, err)
	require.ErrorContains(t, s.CommandCancel(run, "operator", ownerCancelReason), "requires a finite_steps run")
	require.True(t, pyjson.Equal(before, watcherRun(t, s)))
	require.Empty(t, cancelEvents(t, s))
}

func TestCommandCancelConcurrent(t *testing.T) {
	s, url := testStore(t)
	run := seedCancelRun(t, s, nil)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	start, results := make(chan struct{}), make(chan error, 2)
	for _, db := range []*Store{s, {conn: conn}} {
		go func() {
			<-start
			results <- db.CommandCancel(run, "operator", ownerCancelReason)
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first == nil {
		first, second = second, first
	}
	require.NoError(t, second)
	var refusal *CancelStatusError
	require.ErrorAs(t, first, &refusal)
	require.Equal(t, "cancelled", refusal.Status)
	require.Len(t, cancelEvents(t, s), 1)
}

func TestCommandCancelPRWriterFence(t *testing.T) {
	for _, name := range []string{"pending", "applying before PID", "applying with PID", "uncertain", "proved pre-start failure"} {
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			var step *pyjson.Object
			if name == "pending" {
				step = seedPRPreparation(t, s)
			} else {
				step = seedPREffect(t, s)
			}
			id := pyjson.Str(step.Get("step_execution_id"))
			runID := pyjson.Str(step.Get("agent_run_id"))
			switch name {
			case "proved pre-start failure":
				blocked, err := s.PMBlock(id, "Writer failed before start", "pr_writer_not_started", false, nil)
				require.NoError(t, err)
				require.True(t, blocked)
			case "applying before PID", "applying with PID", "uncertain":
				// The lifecycle trigger already prevents mark-blocked from
				// interrupting an applying effect in the normal workflow.
				_, err := s.CommandMarkBlocked(runID, "owner requested a stop")
				require.ErrorContains(t, err, "lifecycle is fenced by an applying finite effect")
				if name != "applying before PID" {
					require.NoError(t, s.PMRecordEffectProcess(id, 123, 123, time.Now().Add(time.Minute)))
				}
				blocked, err := s.PMBlock(id, "PR writer outcome unknown", "effect_pr_create_failed", true, nil)
				require.NoError(t, err)
				require.True(t, blocked)
			}
			run, err := s.CommandMarkBlocked(runID, "owner requested a stop")
			require.NoError(t, err)
			require.Nil(t, run.PRNumber)
			if name == "applying before PID" || name == "applying with PID" {
				// Inject a stale applying marker after the command's run read
				// to verify the transactional recheck even in an inconsistent row.
				watcherExec(t, s, "UPDATE pm_step_executions SET effect_state='applying' WHERE step_execution_id=$1", id)
			}
			before := watcherRun(t, s)
			err = s.CommandCancel(run, "operator", ownerCancelReason)
			switch name {
			case "pending", "proved pre-start failure":
				require.NoError(t, err)
				require.Equal(t, "cancelled", watcherRun(t, s).Get("status"))
				require.Len(t, cancelEvents(t, s), 1)
			default:
				require.ErrorContains(t, err, "inspect and resolve its writer")
				require.True(t, pyjson.Equal(before, watcherRun(t, s)))
				require.Empty(t, cancelEvents(t, s))
			}
		})
	}
}
