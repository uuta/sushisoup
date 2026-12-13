package store

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func TestFinishedWorkspaceScope(t *testing.T) {
	s, _ := testStore(t)
	statuses := []string{"ready", "claimed", "pm_started", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge", "blocked", "done", "cancelled"}
	for i, status := range statuses {
		watcherSeed(t, s, i+1)
		watcherExec(t, s, `UPDATE agent_runs SET status=$1,block_reason=CASE WHEN $1='blocked' THEN 'inspect' ELSE NULL END,
  herdr_session='sushisoup',herdr_workspace_id='ws',herdr_pane_id='pane',herdr_terminal_id='term',herdr_agent_name='eng-unit' WHERE github_issue_number=$2`, status, i+1)
	}
	rows, err := s.ListFinishedWorkspaceRuns()
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, r := range rows {
		require.Contains(t, []string{"done", "cancelled"}, fixtureJSON(r).Get("status"))
	}
	for _, change := range []string{"runner_id='other'", "machine_id='other'", "herdr_workspace_id=NULL,herdr_session=NULL,herdr_pane_id=NULL,herdr_terminal_id=NULL,herdr_agent_name=NULL", "metadata=metadata || '{\"herdr_workspace_close\":{\"state\":\"closed\"}}'", "metadata=metadata || '{\"herdr_workspace_close\":{\"state\":\"absent\"}}'"} {
		// Each scope exclusion is checked against the same finished rows.
		watcherExec(t, s, "BEGIN")
		watcherExec(t, s, "UPDATE agent_runs SET "+change)
		rows, err := s.ListFinishedWorkspaceRuns()
		require.NoError(t, err)
		require.Empty(t, rows, change)
		watcherExec(t, s, "ROLLBACK")
	}
}

func TestWorkspaceCloseGuard(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	watcherExec(t, s, `UPDATE agent_runs SET status='done',herdr_session='sushisoup',herdr_workspace_id='ws',herdr_pane_id='pane',herdr_terminal_id='term',herdr_agent_name='eng-unit'`)
	observed := watcherRun(t, s)
	marker := pyjson.O("state", "closed", "at", "2026-11-02T00:00:00Z", "workspace_id", "ws", "reason", "finished")
	for _, change := range []string{"status='ready'", "herdr_workspace_id='replaced'", "runner_id='other'", "machine_id='other'"} {
		watcherExec(t, s, "BEGIN")
		watcherExec(t, s, "UPDATE agent_runs SET "+change)
		row, err := s.RecordWorkspaceClose(fixtureAs[WatcherRun](observed), *fixtureAs[WorkspaceClose](marker))
		require.NoError(t, err)
		require.Nil(t, row, change)
		require.Nil(t, reviewObject(watcherRun(t, s).Get("metadata")).Get("herdr_workspace_close"))
		watcherExec(t, s, "ROLLBACK")
	}
	for _, status := range []string{"done", "cancelled"} {
		watcherExec(t, s, "BEGIN")
		watcherExec(t, s, "UPDATE agent_runs SET status=$1", status)
		row, err := s.RecordWorkspaceClose(fixtureAs[WatcherRun](observed), *fixtureAs[WorkspaceClose](marker))
		require.NoError(t, err)
		require.NotNil(t, row)
		require.True(t, pyjson.Equal(marker, reviewObject(fixtureJSON(row).Get("metadata")).Get("herdr_workspace_close")))
		row, err = s.RecordWorkspaceClose(fixtureAs[WatcherRun](observed), *fixtureAs[WorkspaceClose](marker))
		require.NoError(t, err)
		require.Nil(t, row)
		rows, err := s.ListFinishedWorkspaceRuns()
		require.NoError(t, err)
		require.Empty(t, rows)
		watcherExec(t, s, "ROLLBACK")
	}
}

func TestCancelClosedIssueGuards(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	for _, pr := range []any{nil, 7} {
		watcherExec(t, s, `UPDATE agent_runs SET status='blocked',block_reason='stopped',pr_number=$1,locked_by='worker',lease_until=now()+interval '1 hour'`, pr)
		observed := watcherRun(t, s)
		for _, change := range []string{"status='ready',block_reason=NULL", "runner_id='other'", "machine_id='other'", "branch_name='other'", "pr_number=8", "metadata=metadata || '{\"orchestration_generation\":\"bfce1df2-54dd-4657-a426-f67bdf5f820b\"}'"} {
			watcherExec(t, s, "BEGIN")
			watcherExec(t, s, "UPDATE agent_runs SET "+change)
			row, err := s.CancelClosedIssue(fixtureAs[WatcherRun](observed))
			require.NoError(t, err)
			require.Nil(t, row, change)
			require.Nil(t, reviewObject(watcherRun(t, s).Get("metadata")).Get("cancel_reason"))
			watcherExec(t, s, "ROLLBACK")
		}
		row, err := s.CancelClosedIssue(fixtureAs[WatcherRun](observed))
		require.NoError(t, err)
		require.NotNil(t, row)
		require.Equal(t, "cancelled", fixtureJSON(row).Get("status"))
		require.Nil(t, fixtureJSON(row).Get("block_reason"))
		require.Nil(t, fixtureJSON(row).Get("locked_by"))
		require.Nil(t, fixtureJSON(row).Get("lease_until"))
		require.Equal(t, "issue closed while blocked", reviewObject(fixtureJSON(row).Get("metadata")).Get("cancel_reason"))
		require.Equal(t, "preserve", reviewObject(watcherRun(t, s).Get("metadata")).Get("unmanaged"))
		row, err = s.CancelClosedIssue(fixtureAs[WatcherRun](observed))
		require.NoError(t, err)
		require.Nil(t, row)
		watcherExec(t, s, `UPDATE agent_runs SET metadata=metadata - 'cancel_reason'`)
	}
}

func TestFinishedWorkspaceLegacyModeIgnored(t *testing.T) {
	s, _ := testStore(t)
	raw, err := reviewJSON(pyjson.O("orchestration_mode", "legacy_pm", "review_backend", "noninteractive", "orchestration_generation", watcherGeneration))
	require.NoError(t, err)
	watcherExec(t, s, `INSERT INTO agent_runs(repository_full_name,github_issue_number,parent_branch,branch_name,status,runner_id,machine_id,worktree_basename,tmux_window,metadata,herdr_session,herdr_workspace_id,herdr_pane_id,herdr_terminal_id,herdr_agent_name)
 VALUES ('o/r',1,'main','feat/1','done','test-runner','test-machine','1','test',$1,'sushisoup','ws','pane','term','eng-unit')`, raw)
	rows, err := s.ListFinishedWorkspaceRuns()
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestWorkspaceMismatchRemainsInScope(t *testing.T) {
	for _, state := range []string{"absent", "closed"} {
		t.Run(state, func(t *testing.T) {
			s, _ := testStore(t)
			watcherSeed(t, s, 1)
			watcherExec(t, s, `UPDATE agent_runs SET status='done',herdr_session='sushisoup',herdr_workspace_id='ws',herdr_pane_id='pane',herdr_terminal_id='term',herdr_agent_name='eng-unit',
 metadata=metadata || '{"herdr_workspace_close":{"state":"mismatch","at":"previous"}}'`)
			rows, err := s.ListFinishedWorkspaceRuns()
			require.NoError(t, err)
			require.Len(t, rows, 1)
			marker := pyjson.O("state", state, "workspace_id", "ws")
			row, err := s.RecordWorkspaceClose(rows[0], *fixtureAs[WorkspaceClose](marker))
			require.NoError(t, err)
			require.NotNil(t, row)
			require.True(t, pyjson.Equal(marker, reviewObject(fixtureJSON(row).Get("metadata")).Get("herdr_workspace_close")))
			rows, err = s.ListFinishedWorkspaceRuns()
			require.NoError(t, err)
			require.Empty(t, rows)
			row, err = s.RecordWorkspaceClose(row, *fixtureAs[WorkspaceClose](pyjson.O("state", "mismatch")))
			require.NoError(t, err)
			require.Nil(t, row)
		})
	}
}
