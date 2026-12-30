package store

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestExternalTaskIdentityAndSnapshot(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	request := launcherClaim(t, s, 1)
	local, err := s.AcquireClaim(ctx, request)
	require.NoError(t, err)
	request.SourceRepository = "upstream/tool"
	request.ApprovedTask = &ApprovedTask{Title: "Approved task", Body: "Owner body\r\n", OriginalBody: new("Original source evidence")}
	external, err := s.EnqueueRun(ctx, request)
	require.NoError(t, err)
	require.NotEqual(t, local.Branch, external.Branch)
	require.NotEqual(t, local.Worktree, external.Worktree)
	_, err = s.EnqueueRun(ctx, request)
	require.ErrorAs(t, err, new(*ExistingRunError))
	resolved, err := s.ResolveRun(ctx, "", request.Repo, request.Issue)
	require.NoError(t, err)
	require.Equal(t, local.ID, resolved.ID)
	projected, err := s.List(ctx, []string{request.Repo}, nil, 10)
	require.NoError(t, err)
	require.Len(t, projected, 1)
	require.Equal(t, local.ID, projected[0].RunID)

	external.CommandQueued = true
	claimed, err := s.ClaimReady(ctx, external, time.Now())
	require.NoError(t, err)
	require.Equal(t, request.ApprovedTask, claimed.ApprovedTask)
	require.NoError(t, s.RecordIssueSnapshot(ctx, claimed, IssueSnapshot{Title: "same-number fork issue", Body: "unapproved"}))
	launcherExec(t, s, "UPDATE agent_runs SET status='blocked',block_reason='owner decision' WHERE run_id=$1", claimed.ID)
	var evidence struct {
		Source       string
		Status       string
		Base         string
		BlockReason  string `json:"block_reason"`
		OriginalBody string `json:"external_source_evidence"`
	}
	raw, err := s.RunEvidence(ctx, claimed.ID)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &evidence))
	require.Equal(t, "https://github.com/upstream/tool/issues/1", evidence.Source)
	require.Equal(t, "blocked", evidence.Status)
	require.Equal(t, "main", evidence.Base)
	require.Equal(t, "owner decision", evidence.BlockReason)
	require.Equal(t, *request.ApprovedTask.OriginalBody, evidence.OriginalBody)

	resumed, err := s.CommandResume(claimed.ID, false, "owner", "inspected")
	require.NoError(t, err)
	require.Equal(t, "ready", resumed.Status)
	claimed.PreviouslyClaimed = true
	reclaimed, err := s.ClaimReady(ctx, claimed, time.Now())
	require.NoError(t, err)
	require.NotEqual(t, claimed.Generation(), reclaimed.Generation())
	require.NoError(t, s.RecordIssueSnapshot(ctx, reclaimed, IssueSnapshot{}))
	rows, err := s.conn.Query(ctx, "SELECT title,body FROM issue_snapshots ORDER BY captured_at")
	require.NoError(t, err)
	defer rows.Close()
	count := 0
	for rows.Next() {
		var title, body string
		require.NoError(t, rows.Scan(&title, &body))
		require.Equal(t, request.ApprovedTask.Title, title)
		require.Equal(t, request.ApprovedTask.Body, body)
		count++
	}
	require.NoError(t, rows.Err())
	require.Equal(t, 2, count)
	launcherExec(t, s, "UPDATE agent_runs SET status='pr_watching',pr_number=7 WHERE run_id=$1", reclaimed.ID)
	done, err := s.MarkDone(reclaimed.ID, &WatcherMetadata{MergeRecord: fixtureAs[MergeObservation](savedMergeFacts("merge"))}, []string{"pr_watching"})
	require.NoError(t, err)
	require.Equal(t, "done", done.Status)
	var merged int
	require.NoError(t, s.conn.QueryRow(ctx, "SELECT count(*) FROM merge_records").Scan(&merged))
	require.Equal(t, 1, merged)
	windows, err := s.EscapeRecords(ctx, []string{external.Repo})
	require.NoError(t, err)
	require.Empty(t, windows)

}

func TestExternalTaskMigration(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	apply := func(direction string) error {
		raw, err := os.ReadFile("../../app/db/040_external_tasks." + direction + ".sql")
		require.NoError(t, err)
		_, err = s.conn.Exec(ctx, string(raw))
		return err
	}
	request := launcherClaim(t, s, 1)
	local, err := s.AcquireClaim(ctx, request)
	require.NoError(t, err)
	require.NoError(t, apply("down"))
	require.NoError(t, apply("up"))
	resolved, err := s.ResolveRun(ctx, local.ID, "", 0)
	require.NoError(t, err)
	require.Equal(t, local, resolved)
	request.SourceRepository = "upstream/tool"
	request.ApprovedTask = &ApprovedTask{Title: "external", Body: "approved"}
	external, err := s.EnqueueRun(ctx, request)
	require.NoError(t, err)
	require.ErrorContains(t, apply("down"), "cannot downgrade while external runs exist")
	launcherExec(t, s, "ROLLBACK")
	resolved, err = s.ResolveRun(ctx, external.ID, "", 0)
	require.NoError(t, err)
	require.Equal(t, external, resolved)
}
