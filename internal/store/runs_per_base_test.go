package store

import (
	"context"
	"fmt"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestConcurrentBasesReserveBeforeWorktree(t *testing.T) {
	first, url := testStore(t)
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close(context.Background()) })
	second := &Store{conn: conn, Identity: first.Identity}
	type outcome struct {
		run LauncherRun
		err error
	}
	goTime := make(chan struct{})
	results := make(chan outcome, 2)
	for i, db := range []*Store{first, second} {
		run := launcherClaim(t, db, 1)
		run.Parent = []string{"main", "develop"}[i]
		go func() {
			<-goTime
			r, err := db.EnqueueRun(ctx, run, nil)
			results <- outcome{r, err}
		}()
	}
	close(goTime)
	a, b := <-results, <-results
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	require.NotEqual(t, a.run.Parent, b.run.Parent)
	require.NotEqual(t, a.run.ID, b.run.ID)
	if a.run.Branch != "feat/1" {
		a, b = b, a
	}
	require.Equal(t, "feat/1", a.run.Branch)
	require.Equal(t, "1", a.run.Worktree)
	require.Equal(t, "feat/1-"+b.run.ID[:8], b.run.Branch)
	require.Equal(t, "1-"+b.run.ID[:8], b.run.Worktree)
	require.Equal(t, a.run.Window, b.run.Window)

	for _, row := range []LauncherRun{a.run, b.run} {
		request := launcherClaim(t, first, 1)
		request.Parent = row.Parent
		_, err := first.EnqueueRun(ctx, request, func(reserved LauncherRun, exists bool) error {
			require.True(t, exists)
			require.Equal(t, row.ID, reserved.ID)
			require.Equal(t, row.Branch, reserved.Branch)
			return nil
		})
		var existing *ExistingRunError
		require.ErrorAs(t, err, &existing)
		require.Equal(t, row.ID, existing.Run.ID)
		selected, err := first.ResolveRun(ctx, row.ID, row.Repo, row.Issue)
		require.NoError(t, err)
		require.Equal(t, row.Branch, selected.Branch)
		_, err = first.ResolveRun(ctx, row.ID, row.Repo, row.Issue+1)
		require.ErrorContains(t, err, "does not belong")
	}
	_, err = first.ResolveRun(ctx, "", a.run.Repo, a.run.Issue)
	for _, row := range []LauncherRun{a.run, b.run} {
		require.ErrorContains(t, err, fmt.Sprintf("%s  base=%s  branch=%s  status=ready", row.ID, row.Parent, row.Branch))
	}
	_, err = first.AcquireClaim(ctx, launcherClaim(t, first, 1))
	var existing *ExistingRunError
	require.ErrorAs(t, err, &existing, "a projected ready label cannot admit another run")
}

func TestSiblingRunIsolation(t *testing.T) {
	db, _ := testStore(t)
	ctx := t.Context()
	a := seedEngineerSubmission(t, db, false)
	other := launcherClaim(t, db, 1)
	other.Parent = "develop"
	b, err := db.EnqueueRun(ctx, other, nil)
	require.NoError(t, err)
	require.NoError(t, db.RecordIssueSnapshot(ctx, b, IssueSnapshot{Title: "Sibling issue evidence", State: "OPEN"}))
	beforeEvidence, err := db.RunEvidence(ctx, b.ID)
	require.NoError(t, err)
	require.Contains(t, string(beforeEvidence), "Sibling issue evidence")
	watcherExec(t, db, `UPDATE agent_runs SET status='engineering',ci_fix_attempts=1,
		pr_review_fix_rounds=2, locked_by='other',lease_until=now()+interval '1 hour',
		metadata=metadata || '{"engineer_assignment":{"step_id":"other"}}'
		WHERE run_id=$1`, b.ID)

	snapshot := func(runID string) string {
		t.Helper()
		var raw string
		err := db.conn.QueryRow(ctx, `SELECT jsonb_build_object(
			'run', to_jsonb(r),
			'events', (SELECT jsonb_agg(e ORDER BY e.event_id) FROM run_events e WHERE e.agent_run_id=r.run_id),
			'history', (SELECT jsonb_agg(h ORDER BY h.history_id) FROM run_status_history h WHERE h.agent_run_id=r.run_id),
			'comments', (SELECT jsonb_agg(c ORDER BY c.comment_key) FROM review_comments c WHERE c.agent_run_id=r.run_id),
			'ci', (SELECT jsonb_agg(f ORDER BY f.failure_key) FROM required_check_failures f WHERE f.agent_run_id=r.run_id),
			'pm', (SELECT jsonb_agg(p ORDER BY p.step_execution_id) FROM pm_step_executions p WHERE p.agent_run_id=r.run_id),
			'review', (SELECT jsonb_agg(e ORDER BY e.execution_id) FROM review_executions e WHERE e.agent_run_id=r.run_id),
			'submissions', (SELECT jsonb_agg(s ORDER BY s.submission_id) FROM engineer_submissions s WHERE s.agent_run_id=r.run_id)
		)::text FROM agent_runs r WHERE r.run_id=$1`, runID).Scan(&raw)
		require.NoError(t, err)
		return raw
	}
	beforeA, beforeB := snapshot(a.RunID), snapshot(b.ID)
	stale := a
	stale.Generation = b.Generation()
	_, _, err = db.submitEngineer(stale, false)
	require.Error(t, err)
	stale = a
	stale.ActualHead = func() (string, error) { return a.Base, nil }
	_, _, err = db.submitEngineer(stale, false)
	require.Error(t, err)
	identity := db.Identity
	db.Identity.Runner = "wrong-owner"
	_, _, err = db.submitEngineer(a, false)
	db.Identity = identity
	require.Error(t, err)
	require.Equal(t, beforeA, snapshot(a.RunID))

	_, created, err := db.submitEngineer(a, false)
	require.NoError(t, err)
	require.True(t, created)
	plan, err := db.EngineerPlanning(a.RunID, a.Generation, false)
	require.NoError(t, err)
	require.NotNil(t, plan)
	steps, err := db.PMEffects(b.ID)
	require.NoError(t, err)
	require.Empty(t, steps)
	selection := fmt.Sprintf(`{"action":"select_review","workflow_identifier":"noninteractive","workflow_version":"v1",
		"configuration":{"profile":%q},"summary":"Fixture selected","human_attention_reason":null}`, reviewprotocol.Lightweight)
	watcherExec(t, db, `UPDATE pm_step_executions SET state='completed',result=$1::jsonb,
		result_sha256=repeat('0',64),completed_at=now(),effect_state='pending' WHERE step_execution_id=$2`,
		selection, a.IDs[1])
	job, err := db.PMBeginEffect(a.IDs[1])
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Error(t, db.PMFinishSelection(b.ID, job, nil))
	require.NoError(t, db.PMFinishSelection(a.RunID, job, nil))
	review, err := db.ReviewRunSnapshot(a.RunID)
	require.NoError(t, err)
	require.Equal(t, a.RunID, review.RunID)
	owner, err := UUID()
	require.NoError(t, err)
	execution, err := db.ReviewClaim(a.RunID, owner)
	require.NoError(t, err)
	require.NotNil(t, execution)
	require.Equal(t, a.RunID, execution.RunID)
	wrongOwner, err := UUID()
	require.NoError(t, err)
	obsolete := ReviewTransition{Outcome: new("stale"), Next: new("obsolete")}
	rejected, err := db.ReviewTransition(execution.ExecutionID, wrongOwner, "running", "obsolete", obsolete)
	require.NoError(t, err)
	require.Nil(t, rejected)
	finished, err := db.ReviewTransition(execution.ExecutionID, owner, "running", "obsolete", obsolete)
	require.NoError(t, err)
	require.NotNil(t, finished)
	_, err = db.UpdatePRFields(a.RunID, PRFields{PRNumber: new(7), Status: new("pr_watching"), IncrementFixRounds: true})
	require.NoError(t, err)
	failure := RequiredCheckFailure{FailureKey: "0123456789abcdef", PRNumber: 7, HeadSHA: a.Head,
		CheckName: "tests", CheckURL: "https://github.com/o/r/actions/runs/1", CheckState: "FAILURE", CheckBucket: "fail"}
	_, err = db.UpsertRequiredCheckFailure(a.RunID, failure)
	require.NoError(t, err)
	_, err = db.CommandClassifyCI(a.RunID, failure.FailureKey, "valid_must_fix", "real regression", []string{"test output"}, "")
	require.NoError(t, err)
	_, err = db.BeginCIRemediation(a.RunID, []string{failure.FailureKey}, "fix", 2)
	require.NoError(t, err)
	comment, err := db.UpsertReviewComment(a.RunID, commentFields("valid_must_fix"))
	require.NoError(t, err)
	_, err = db.RecordReviewCommentResolution(a.RunID, comment.CommentKey, ReviewCommentResolution{ResolutionStatus: "addressed",
		AddressedByCommitSHA: a.Head, VerificationSummary: "passed"})
	require.NoError(t, err)
	evidence, err := db.RunEvidence(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, beforeEvidence, evidence)
	require.NotContains(t, string(evidence), a.Head)
	_, err = db.RecordRunNotification(a.RunID, RunEventSlackReadyToMerge, &ReadyNotification{PRNumber: 7, EntryCount: big.NewInt(1)})
	require.NoError(t, err)
	require.NotEqual(t, beforeA, snapshot(a.RunID))
	require.Equal(t, beforeB, snapshot(b.ID))
}

func TestCloseMergedIssueWaitsForSiblings(t *testing.T) {
	db, _ := testStore(t)
	for i, siblingStatus := range []string{"ready", "reviewing", "blocked", "pr_watching", "cancelled"} {
		for j, observed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/observed=%t", siblingStatus, observed), func(t *testing.T) {
				ctx := t.Context()
				issue := 2*i + j + 1
				first, err := db.AcquireClaim(ctx, launcherClaim(t, db, issue))
				require.NoError(t, err)
				second := launcherClaim(t, db, issue)
				second.Parent = "develop"
				sibling, err := db.EnqueueRun(ctx, second, nil)
				require.NoError(t, err)
				watcherExec(t, db, `UPDATE agent_runs SET status=$2,
					block_reason=CASE WHEN $2='blocked' THEN 'waiting for owner' END,
					pr_number=CASE WHEN $2='pr_watching' THEN 8 END WHERE run_id=$1`, sibling.ID, siblingStatus)
				run, err := db.WatcherRun(first.ID)
				require.NoError(t, err)
				if observed {
					run, err = db.CompleteObservedMerge(run, 7, &MergeObservation{Outcome: "merged"})
				} else {
					run, err = db.MarkDone(run.RunID, nil, []string{"claimed"})
				}
				require.NoError(t, err)
				require.Equal(t, "done", run.Status)
				calls := 0
				closeIssue := func() (bool, error) { calls++; return true, nil }
				ok, err := db.CloseMergedIssue(run, closeIssue)
				require.NoError(t, err)
				require.True(t, ok)
				if siblingStatus == "cancelled" {
					require.Equal(t, 1, calls)
					return
				}
				require.Zero(t, calls)
				after, err := db.WatcherRun(sibling.ID)
				require.NoError(t, err)
				require.Equal(t, siblingStatus, after.Status)
				after, err = db.MarkDone(after.RunID, nil, []string{siblingStatus})
				require.NoError(t, err)
				ok, err = db.CloseMergedIssue(after, closeIssue)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, 1, calls)
			})
		}
	}
}

func TestCancelLastUnfinishedRunClosesMergedIssue(t *testing.T) {
	db, _ := testStore(t)
	ctx := t.Context()
	first, err := db.AcquireClaim(ctx, launcherClaim(t, db, 1))
	require.NoError(t, err)
	request := launcherClaim(t, db, 1)
	request.Parent = "develop"
	queued, err := db.EnqueueRun(ctx, request, nil)
	require.NoError(t, err)
	merged, err := db.MarkDone(first.ID, nil, []string{"claimed"})
	require.NoError(t, err)
	var closed bool
	closeIssue := func() (bool, error) {
		closed = true
		return true, nil
	}
	_, err = db.CloseMergedIssue(merged, closeIssue)
	require.NoError(t, err)
	require.False(t, closed)

	claimed, err := db.ClaimReady(ctx, queued, time.Now())
	require.NoError(t, err)
	stale := claimed
	stale.Status = "ready"
	require.NoError(t, db.CancelClaim(ctx, stale, "workspace_preparation_failed", closeIssue))
	require.False(t, closed)
	require.NoError(t, db.CancelClaim(ctx, claimed, "workspace_preparation_failed", closeIssue))
	require.True(t, closed)
	cancelled, err := db.WatcherRun(claimed.ID)
	require.NoError(t, err)
	require.Equal(t, "cancelled", cancelled.Status)

	unmerged, err := db.AcquireClaim(ctx, launcherClaim(t, db, 2))
	require.NoError(t, err)
	closed = false
	require.NoError(t, db.CancelClaim(ctx, unmerged, "workspace_preparation_failed", closeIssue))
	require.False(t, closed)
}

func TestRunsPerBaseMigration(t *testing.T) {
	db, _ := testStore(t)
	ctx := t.Context()
	migrate := func(direction string) error {
		sql, err := os.ReadFile("../../app/db/039_runs_per_base." + direction + ".sql")
		require.NoError(t, err)
		_, err = db.conn.Exec(ctx, string(sql))
		if err != nil {
			_, rollbackErr := db.conn.Exec(ctx, "ROLLBACK")
			require.NoError(t, rollbackErr)
		}
		return err
	}
	require.NoError(t, migrate("down"))
	statuses := []string{"ready", "claimed", "pm_started", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge", "blocked", "done", "cancelled"}
	for i, status := range statuses {
		r := projectionSeed(t, db, i+1, "ready", nil)
		watcherExec(t, db, `UPDATE agent_runs SET status=$2,
			block_reason=CASE WHEN $2='blocked' THEN 'pre-cutover blocker' END,
			pr_number=CASE WHEN $2 IN ('pr_open','pr_watching','ready_to_merge') THEN 17 END,
			metadata=metadata||'{"review_backend":"noninteractive"}' WHERE run_id=$1`, r.RunID, status)
	}
	watcherExec(t, db, "UPDATE agent_runs SET parent_branch='develop', pr_number=17 WHERE status='pr_open'")
	for _, issue := range []int{7, 10} {
		legacy, err := db.ResolveRun(ctx, "", "o/r", issue)
		require.NoError(t, err)
		require.NoError(t, db.RecordIssueSnapshot(ctx, legacy, IssueSnapshot{Title: "Historical evidence", State: "OPEN"}))
	}
	watcherExec(t, db, `INSERT INTO run_events(agent_run_id,kind,actor,generation,payload)
		SELECT run_id,'run_enqueued','launcher',(metadata->>'orchestration_generation')::uuid,'{}'
		FROM agent_runs WHERE status='blocked'`)
	snapshot := func() string {
		t.Helper()
		var raw string
		require.NoError(t, db.conn.QueryRow(ctx, `SELECT jsonb_build_object('runs',
			(SELECT jsonb_agg(r ORDER BY run_id) FROM agent_runs r),
			'events',(SELECT jsonb_agg(e ORDER BY event_id) FROM run_events e),
 'work',(SELECT jsonb_agg(w ORDER BY id) FROM work_records w),
 'snapshots',(SELECT jsonb_agg(s ORDER BY work_record_id) FROM issue_snapshots s))::text`).Scan(&raw))
		return raw
	}
	historical := snapshot()
	for _, migration := range []struct{ direction, index, key string }{
		{"up", "agent_runs_repository_issue_base_key", "repository_full_name, github_issue_number, parent_branch"},
		{"down", "agent_runs_repository_issue_key", "repository_full_name, github_issue_number"},
		{"up", "agent_runs_repository_issue_base_key", "repository_full_name, github_issue_number, parent_branch"},
	} {
		require.NoError(t, migrate(migration.direction))
		require.Equal(t, historical, snapshot())
		var definition string
		require.NoError(t, db.conn.QueryRow(ctx, "SELECT indexdef FROM pg_indexes WHERE indexname=$1", migration.index).Scan(&definition))
		require.Contains(t, definition, "CREATE UNIQUE INDEX")
		require.Contains(t, definition, "("+migration.key+")")
	}
	alt := launcherClaim(t, db, 1)
	alt.Parent = "develop"
	run, err := db.EnqueueRun(ctx, alt, nil)
	require.NoError(t, err)
	_, err = db.EnqueueRun(ctx, alt, nil)
	var conflict *ExistingRunError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, run.ID, conflict.Run.ID)
	both := snapshot()
	require.ErrorContains(t, migrate("down"), "while an issue has several runs")
	require.Equal(t, both, snapshot())
	var index string
	require.NoError(t, db.conn.QueryRow(ctx, "SELECT indexdef FROM pg_indexes WHERE indexname='agent_runs_repository_issue_base_key'").Scan(&index))
	require.Contains(t, index, "repository_full_name, github_issue_number, parent_branch")
	legacy, err := db.ResolveRun(ctx, "", "o/r", 7)
	require.NoError(t, err)
	require.Equal(t, "develop", legacy.Parent)
	require.Equal(t, 17, *legacy.PR)
	legacyWatcher, err := db.WatcherRun(legacy.ID)
	require.NoError(t, err)
	require.Equal(t, 17, *legacyWatcher.PRNumber)
	blocked, err := db.ResolveRun(ctx, "", "o/r", 10)
	require.NoError(t, err)
	resumed, err := db.CommandResume(blocked.ID, false, "test", "verified historical blocker", nil)
	require.NoError(t, err)
	require.Equal(t, "ready", resumed.Status)
}

func TestMergeCloseSerializesWithAdmission(t *testing.T) {
	db, url := testStore(t)
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close(context.Background()) })
	peer := &Store{conn: conn, Identity: db.Identity}
	first, err := db.AcquireClaim(ctx, launcherClaim(t, db, 1))
	require.NoError(t, err)
	merged, err := db.MarkDone(first.ID, nil, []string{"claimed"})
	require.NoError(t, err)
	request := launcherClaim(t, peer, 1)
	request.Parent = "develop"

	reserved, release := make(chan struct{}), make(chan struct{}, 1)
	defer func() {
		select {
		case release <- struct{}{}:
		default:
		}
	}()
	admitted := make(chan error, 1)
	go func() {
		_, err := peer.EnqueueRun(ctx, request, func(LauncherRun, bool) error {
			close(reserved)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		admitted <- err
	}()
	<-reserved
	// The admission callback holds the issue lock before its row is visible.
	var locked bool
	require.NoError(t, db.conn.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended('o/r#1',0))").Scan(&locked))
	require.False(t, locked)
	checked := make(chan error, 1)
	go func() {
		ok, err := db.CloseMergedIssue(merged, func() (bool, error) {
			return false, fmt.Errorf("close attempted after a sibling was admitted")
		})
		if err == nil && !ok {
			err = fmt.Errorf("expected a successful deferred close")
		}
		checked <- err
	}()
	release <- struct{}{}
	require.NoError(t, <-admitted)
	require.NoError(t, <-checked)
}
