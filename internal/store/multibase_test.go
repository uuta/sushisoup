package store

import (
	"context"
	"math/big"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func testRunID(t *testing.T, s *Store, repo string, issue int) string {
	t.Helper()
	if s.conn == nil || RunSelection("", repo, issue) != nil {
		return "00000000-0000-0000-0000-000000000000"
	}
	run, err := s.ResolveRun(context.Background(), "", repo, issue)
	if reviewprotocol.IsClass(err, reviewprotocol.ClassAgentRunNotFound) {
		return "00000000-0000-0000-0000-000000000000"
	}
	require.NoError(t, err)
	return run.ID
}

func TestConcurrentEnqueueAllocatesOneRunPerBase(t *testing.T) {
	first, url := testStore(t)
	ctx := t.Context()
	second, err := OpenWithLookup(ctx, func(key string) string {
		return map[string]string{"SUSHISOUP_DATABASE_URL": url, "SUSHISOUP_RUNNER_ID": first.Identity.Runner, "SUSHISOUP_MACHINE_ID": first.Identity.Machine}[key]
	})
	require.NoError(t, err)
	defer second.Close()

	main, develop := launcherClaim(t, first, 1), launcherClaim(t, second, 1)
	develop.Parent = "develop"
	type result struct {
		run LauncherRun
		err error
	}
	start := make(chan struct{})
	done := make(chan result, 2)
	for _, writer := range []struct {
		db  *Store
		run LauncherRun
	}{{first, main}, {second, develop}} {
		go func() {
			<-start
			run, err := writer.db.EnqueueRun(ctx, writer.run)
			done <- result{run, err}
		}()
	}
	close(start)
	winner, sibling := <-done, <-done
	require.NoError(t, winner.err)
	require.NoError(t, sibling.err)
	if sibling.run.Branch == "feat/1" {
		winner, sibling = sibling, winner
	}
	require.Equal(t, "feat/1", winner.run.Branch)
	require.Equal(t, "1", winner.run.Worktree)
	require.Equal(t, "feat/1-"+sibling.run.ID[:8], sibling.run.Branch)
	require.Equal(t, "1-"+sibling.run.ID[:8], sibling.run.Worktree)
	require.NotEqual(t, winner.run.Parent, sibling.run.Parent)
	require.Equal(t, "ready", winner.run.Status)
	require.Equal(t, "ready", sibling.run.Status)

	_, err = first.ResolveRun(ctx, "", main.Repo, main.Issue)
	require.ErrorContains(t, err, "--run <id>")
	require.ErrorContains(t, err, winner.run.ID)
	require.ErrorContains(t, err, sibling.run.ID)
	for _, run := range []LauncherRun{winner.run, sibling.run} {
		resolved, err := first.ResolveRun(ctx, run.ID, "", 0)
		require.NoError(t, err)
		require.Equal(t, run, resolved)
	}
	_, err = first.AcquireClaim(ctx, main)
	require.ErrorAs(t, err, new(*ExistingRunError))
	_, err = first.EnqueueRun(ctx, develop)
	require.ErrorAs(t, err, new(*ExistingRunError))
}

func TestSiblingRunIsolation(t *testing.T) {
	db, _ := testStore(t)
	ctx := t.Context()
	main, develop := launcherClaim(t, db, 1), launcherClaim(t, db, 1)
	develop.Parent = "develop"
	main, err := db.EnqueueRun(ctx, main)
	require.NoError(t, err)
	develop, err = db.EnqueueRun(ctx, develop)
	require.NoError(t, err)
	for i, run := range []LauncherRun{main, develop} {
		launcherExec(t, db, `UPDATE agent_runs SET status='pr_watching', pr_number=$2, pr_review_fix_rounds=2,
 ci_fix_attempts=3, ci_retry_attempts=1, metadata=metadata||jsonb_build_object('engineer_assignment',jsonb_build_object('step_id',$1::text))
 WHERE run_id=$1::uuid`, run.ID, 10+i)
		require.NoError(t, db.RecordIssueSnapshot(ctx, run, IssueSnapshot{Title: run.Parent, State: "OPEN"}))
	}
	before, err := db.WatcherRun(develop.ID)
	require.NoError(t, err)
	assigned, err := db.ReadPMRun(develop.ID)
	require.NoError(t, err)
	require.NotNil(t, assigned.Metadata.Assignment)
	require.Equal(t, develop.ID, assigned.Metadata.Assignment.StepID)
	evidence, err := db.RunEvidence(ctx, develop.ID)
	require.NoError(t, err)
	require.Contains(t, string(evidence), `"title": "develop"`)
	require.NotContains(t, string(evidence), `"title": "main"`)
	notification := &ReadyNotification{PRNumber: 10, EntryCount: big.NewInt(1)}
	recorded, err := db.RecordRunNotification(main.ID, RunEventSlackReadyToMerge, notification)
	require.NoError(t, err)
	require.True(t, recorded)
	changed, err := db.UpdatePRFields(main.ID, PRFields{Status: new("ready_to_merge"), IncrementFixRounds: true, AllowedFromStatuses: []string{"pr_watching"}})
	require.NoError(t, err)
	require.Equal(t, "ready_to_merge", changed.Status)
	require.Equal(t, 3, changed.PRReviewFixRounds)
	after, err := db.WatcherRun(develop.ID)
	require.NoError(t, err)
	require.Equal(t, before, after)
	stillAssigned, err := db.ReadPMRun(develop.ID)
	require.NoError(t, err)
	require.Equal(t, assigned.Metadata.Assignment, stillAssigned.Metadata.Assignment)
	afterEvidence, err := db.RunEvidence(ctx, develop.ID)
	require.NoError(t, err)
	require.JSONEq(t, string(evidence), string(afterEvidence))
	recorded, err = db.RunEventRecorded(develop.ID, RunEventSlackReadyToMerge, &ReadyNotification{PRNumber: 11, EntryCount: big.NewInt(1)})
	require.NoError(t, err)
	require.False(t, recorded)
}

func TestRunsPerBaseMigration(t *testing.T) {
	db, _ := testStore(t)
	ctx := t.Context()
	apply := func(direction string) error {
		raw, err := os.ReadFile("../../app/db/039_runs_per_base." + direction + ".sql")
		require.NoError(t, err)
		_, err = db.conn.Exec(ctx, string(raw))
		return err
	}
	require.NoError(t, apply("down"))
	for i, status := range watcherStatuses {
		run, err := db.AcquireClaim(ctx, launcherClaim(t, db, i+1))
		require.NoError(t, err)
		base := "main"
		if status == "blocked" {
			base = "develop"
		}
		launcherExec(t, db, `UPDATE agent_runs SET status=$2,parent_branch=$3,pr_number=$4,
 block_reason=CASE WHEN $2='blocked' THEN 'waiting for owner' END WHERE run_id=$1`, run.ID, status, base, 100+i)
	}
	snapshot := func() string {
		var raw string
		require.NoError(t, db.conn.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(r) ORDER BY run_id)::text FROM agent_runs r`).Scan(&raw))
		return raw
	}
	original := snapshot()
	require.NoError(t, apply("up"))
	require.JSONEq(t, original, snapshot())
	require.NoError(t, apply("down"))
	require.JSONEq(t, original, snapshot())
	require.NoError(t, apply("up"))

	queued := launcherClaim(t, db, 1)
	queued.Parent = "develop"
	_, err := db.EnqueueRun(ctx, queued)
	require.NoError(t, err)
	multi := snapshot()
	require.ErrorContains(t, apply("down"), "could not create unique index")
	launcherExec(t, db, "ROLLBACK")
	require.JSONEq(t, multi, snapshot())
	queued.Parent = "release"
	_, err = db.EnqueueRun(ctx, queued)
	require.NoError(t, err)
}
