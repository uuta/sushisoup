package store

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func watcherExec(t *testing.T, s *Store, sql string, args ...any) {
	t.Helper()
	_, err := s.conn.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}
func watcherRun(t *testing.T, s *Store) *pyjson.Object {
	t.Helper()
	row, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	return row
}
func watcherError(t *testing.T, err error, class, message string) {
	t.Helper()
	var typed *reviewprotocol.Error
	require.ErrorAs(t, err, &typed)
	require.Equal(t, class, typed.Class)
	require.Equal(t, message, typed.Message)
}

const watcherGeneration = "d81cb84c-803b-4e70-835a-99702c108cac"

func watcherSeed(t *testing.T, s *Store, issue int) {
	t.Helper()
	projectionSeed(t, s, issue, "engineering", nil)
	watcherExec(t, s, "UPDATE agent_runs SET status='pr_watching',pr_number=7,metadata=metadata || '{\"review_backend\":\"noninteractive\"}' WHERE github_issue_number=$1", issue)
}
func watcherExpectedMetadata(extra ...any) *pyjson.Object {
	obj := pyjson.O("orchestration_mode", "finite_steps", "orchestration_generation", watcherGeneration, "unmanaged", "preserve", "review_backend", "noninteractive")
	more := pyjson.O(extra...)
	for _, f := range more.Fields {
		obj.Set(f.Key, f.Value)
	}
	return obj
}

// app.agent_runs.update_pr_fields, mark_blocked, mark_done; test_pr_watcher:7117.
func TestWatcherUpdate(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	watcherExec(t, s, `UPDATE agent_runs SET locked_by='worker',lease_until=now()+interval '1 hour',
 block_reason='old',metadata=metadata || '{"unrelated":{"keep":true},"pr_watcher":{"old":true}}'`)
	status := "pr_open"
	row, err := s.UpdatePRFields(testRunID(t, s, "o/r", 1), PRFields{Status: &status, IncrementFixRounds: true, Metadata: fixtureAs[WatcherMetadata](pyjson.O("pr_watcher", pyjson.O("verified", true)))})
	require.NoError(t, err)
	require.Equal(t, "pr_open", fixtureJSON(row).Get("status"))
	require.Nil(t, fixtureJSON(row).Get("phase"))
	require.True(t, pyjson.Equal(fixtureJSON(row).Get("pr_number"), 7))
	require.True(t, pyjson.Equal(fixtureJSON(row).Get("pr_review_fix_rounds"), 1))
	require.Nil(t, fixtureJSON(row).Get("block_reason"))
	require.Equal(t, "worker", fixtureJSON(row).Get("locked_by"))
	require.NotNil(t, fixtureJSON(row).Get("lease_until"))
	require.True(t, pyjson.Equal(watcherRun(t, s).Get("metadata"), watcherExpectedMetadata("unrelated", pyjson.O("keep", true), "pr_watcher", pyjson.O("verified", true))))
	pr := 45
	row, err = s.UpdatePRFields(testRunID(t, s, "o/r", 1), PRFields{PRNumber: &pr, AllowedFromStatuses: []string{}})
	require.NoError(t, err)
	require.True(t, pyjson.Equal(fixtureJSON(row).Get("pr_number"), 45))
	require.Equal(t, "pr_open", fixtureJSON(row).Get("status"))
	require.True(t, pyjson.Equal(fixtureJSON(row).Get("pr_review_fix_rounds"), 1))
	before := watcherRun(t, s)
	_, err = s.UpdatePRFields(testRunID(t, s, "o/r", 1), PRFields{AllowedFromStatuses: []string{"engineering", "reviewing"}})
	watcherError(t, err, "RuntimeError", "refusing to move "+testRunID(t, s, "o/r", 1)+" to None: its status is 'pr_open', which is not one of engineering, reviewing")
	require.True(t, pyjson.Equal(before, watcherRun(t, s)))
	row, err = s.MarkBlocked(testRunID(t, s, "o/r", 1), "reason", fixtureAs[WatcherMetadata](pyjson.O("blocked", true)), []string{"pr_open"})
	require.NoError(t, err)
	require.Equal(t, "blocked", fixtureJSON(row).Get("status"))
	require.Equal(t, "reason", fixtureJSON(row).Get("block_reason"))
	require.Nil(t, fixtureJSON(row).Get("locked_by"))
	require.Nil(t, fixtureJSON(row).Get("lease_until"))
	_, err = s.MarkBlocked(testRunID(t, s, "o/r", 1), "again", nil, []string{"pr_open"})
	watcherError(t, err, "RuntimeError", "refusing to move "+testRunID(t, s, "o/r", 1)+" to 'blocked': its status is 'blocked', which is not one of pr_open")
	watcherExec(t, s, "UPDATE agent_runs SET locked_by='worker',lease_until=now()+interval '1 hour'")
	row, err = s.MarkDone(testRunID(t, s, "o/r", 1), nil, []string{"blocked"})
	require.NoError(t, err)
	require.Equal(t, "done", fixtureJSON(row).Get("status"))
	require.Nil(t, fixtureJSON(row).Get("block_reason"))
	require.Nil(t, fixtureJSON(row).Get("locked_by"))
	require.Nil(t, fixtureJSON(row).Get("lease_until"))
	_, err = s.MarkDone(testRunID(t, s, "o/r", 1), nil, []string{"blocked"})
	watcherError(t, err, "RuntimeError", "refusing to move "+testRunID(t, s, "o/r", 1)+" to 'done': its status is 'done', which is not one of blocked")
	for _, allowed := range [][]string{nil, {"pr_open"}} {
		_, err = s.UpdatePRFields(testRunID(t, s, "o/r", 99), PRFields{AllowedFromStatuses: allowed})
		watcherError(t, err, "AgentRunNotFound", "agent_runs row was not found")
	}
}

// app.agent_runs.mark_pr_watcher_fixing: fixed sources and durable receipt fence.
func TestWatcherFixing(t *testing.T) {
	s, url := testStore(t)
	watcherSeed(t, s, 1)
	for _, source := range []string{"pr_open", "pr_watching", "ready_to_merge"} {
		watcherExec(t, s, "UPDATE agent_runs SET status=$1,locked_by='worker',lease_until=now()+interval '1 hour',metadata=metadata - 'pr_watcher_delivery',pr_review_fix_rounds=0", source)
		row, err := s.MarkPRWatcherFixing(testRunID(t, s, "o/r", 1), fixtureInteger(7), PRFields{IncrementFixRounds: true, ClearLease: true, Metadata: fixtureAs[WatcherMetadata](pyjson.O("pr_watcher_delivery", pyjson.O("state", "pending")))})
		require.NoError(t, err)
		require.Equal(t, "fixing", fixtureJSON(row).Get("status"))
		require.True(t, pyjson.Equal(fixtureJSON(row).Get("pr_review_fix_rounds"), 1))
		require.True(t, pyjson.Equal(fixtureJSON(row).Get("pr_number"), 7))
		require.Nil(t, fixtureJSON(row).Get("locked_by"))
		require.Nil(t, fixtureJSON(row).Get("lease_until"))
		// Re-read a committed pending receipt from a fresh connection.
		conn, err := pgx.Connect(context.Background(), url)
		require.NoError(t, err)
		durable, err := reviewOne(conn, "SELECT * FROM agent_runs WHERE github_issue_number=1")
		require.NoError(t, err)
		require.NoError(t, conn.Close(context.Background()))
		require.Equal(t, "pending", reviewObject(reviewObject(durable.Get("metadata")).Get("pr_watcher_delivery")).Get("state"))
	}
	watcherExec(t, s, "UPDATE agent_runs SET status='pr_open',locked_by='worker',lease_until=now()+interval '1 hour',metadata=metadata || '{\"pr_watcher_delivery\":{\"state\":\"delivered\"}}'")
	before := watcherRun(t, s)
	reason := "watcher reason"
	row, err := s.MarkPRWatcherFixing(testRunID(t, s, "o/r", 1), big.NewInt(7), PRFields{BlockReason: &reason})
	require.NoError(t, err)
	require.Equal(t, "fixing", fixtureJSON(row).Get("status"))
	require.Equal(t, "watcher reason", fixtureJSON(row).Get("block_reason"))
	for _, key := range []string{"pr_number", "pr_review_fix_rounds", "locked_by", "lease_until", "metadata"} {
		require.True(t, pyjson.Equal(before.Get(key), watcherRun(t, s).Get(key)), key)
	}

	for _, tc := range []struct {
		status  string
		pr      any
		receipt string
	}{
		{"claimed", nil, ""}, {"engineering", nil, ""}, {"pr_watching", 8, ""},
		{"pr_open", 7, "pending"}, {"pr_open", 7, "uncertain"},
	} {
		t.Run(tc.status+"/"+pyjson.Str(tc.pr)+"/"+tc.receipt, func(t *testing.T) {
			watcherExec(t, s, "UPDATE agent_runs SET status=$1,pr_number=$2,metadata=metadata || jsonb_build_object('pr_watcher_delivery',jsonb_build_object('state',$3::text))", tc.status, tc.pr, tc.receipt)
			before := watcherRun(t, s)
			_, err := s.MarkPRWatcherFixing(testRunID(t, s, "o/r", 1), fixtureInteger(7), PRFields{IncrementFixRounds: true})
			watcherError(t, err, "RuntimeError", "refusing PR-watcher fixing transition for "+testRunID(t, s, "o/r", 1)+": expected recorded PR #7 in pr_open, pr_watching, ready_to_merge, found status "+pyjson.Repr(tc.status)+" and pr_number "+pyjson.Repr(tc.pr))
			require.True(t, pyjson.Equal(before, watcherRun(t, s)))
		})
	}
	_, err = s.MarkPRWatcherFixing(testRunID(t, s, "o/r", 99), fixtureInteger(7), PRFields{})
	watcherError(t, err, "AgentRunNotFound", "agent_runs row was not found")
}

// app.agent_runs.record_issue_label_projection_observation.
func TestWatcherProjection(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	watcherExec(t, s, `UPDATE agent_runs SET branch_name='feat/1',metadata=metadata || '{"keep":true,"github_issue_label_projection":"legacy"}'`)
	apply := func(status string, pr int, branch, at string, obs *pyjson.Object) (*WatcherRun, bool, error) {
		return s.RecordIssueLabelProjectionObservation(testRunID(t, s, "o/r", 1), status, pr, branch, at, *fixtureAs[IssueLabelProjection](obs))
	}
	_, applied, err := apply("pr_watching", 7, "feat/1", "2026-09-10", pyjson.O("observed_at", "2026-09-10", "head_sha", "a"))
	require.NoError(t, err)
	require.True(t, applied)
	require.True(t, pyjson.Equal(watcherRun(t, s).Get("metadata"), watcherExpectedMetadata("keep", true, ProjectionKey, pyjson.O("observed_at", "2026-09-10", "head_sha", "a"))))
	// Equal timestamps apply and shallow-merge the nested observation.
	_, applied, err = apply("pr_watching", 7, "feat/1", "2026-09-10", pyjson.O("head_sha", "b"))
	require.NoError(t, err)
	require.True(t, applied)
	require.Equal(t, "b", reviewObject(reviewObject(watcherRun(t, s).Get("metadata")).Get(ProjectionKey)).Get("head_sha"))
	before := watcherRun(t, s)
	for _, tc := range []struct {
		status     string
		pr         int
		branch, at string
	}{
		{"pr_open", 7, "feat/1", "2026-09-11"}, {"pr_watching", 8, "feat/1", "2026-09-11"},
		{"pr_watching", 7, "other", "2026-09-11"}, {"pr_watching", 7, "feat/1", "2026-09-09"},
	} {
		_, applied, err = apply(tc.status, tc.pr, tc.branch, tc.at, pyjson.O("head_sha", "bad"))
		require.NoError(t, err)
		require.False(t, applied)
		require.True(t, pyjson.Equal(before, watcherRun(t, s)))
	}
	_, _, err = s.RecordIssueLabelProjectionObservation(testRunID(t, s, "o/r", 99), "pr_open", 7, "feat/1", "z", *fixtureAs[IssueLabelProjection](pyjson.O()))
	watcherError(t, err, "AgentRunNotFound", "agent_runs row was not found")
}

// app.agent_runs list methods: all statuses, scopes, missing PRs and ordering.
func TestWatcherLists(t *testing.T) {
	s, _ := testStore(t)
	statuses := []string{"ready", "claimed", "pm_started", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge", "blocked", "done", "cancelled"}
	for i, status := range statuses {
		watcherSeed(t, s, i+1)
		watcherExec(t, s, `UPDATE agent_runs SET status=$1,block_reason=CASE WHEN $1='blocked' THEN 'inspect' ELSE NULL END,
  metadata=metadata || '{"orchestration_mode":"finite_steps","review_backend":"noninteractive"}'
  WHERE github_issue_number=$2`, status, i+1)
	}
	rows, err := s.ListMergeReconciliationRuns()
	require.NoError(t, err)
	var got []any
	for _, r := range rows {
		got = append(got, fixtureJSON(r).Get("status"))
	}
	require.Equal(t, []any{"claimed", "pm_started", "engineering", "reviewing", "fixing", "blocked"}, got)
	rows, err = s.ListPRWatchRuns()
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.Equal(t, "pr_open", fixtureJSON(rows[0]).Get("status"))
	require.Equal(t, "ready_to_merge", fixtureJSON(rows[2]).Get("status"))

	watcherExec(t, s, "UPDATE agent_runs SET runner_id='other'")
	rows, err = s.ListMergeReconciliationRuns()
	require.NoError(t, err)
	require.Empty(t, rows)
	rows, err = s.ListPRWatchRuns()
	require.NoError(t, err)
	require.Len(t, rows, 3)
	watcherExec(t, s, "UPDATE agent_runs SET runner_id='test-runner',machine_id='other'")
	rows, err = s.ListMergeReconciliationRuns()
	require.NoError(t, err)
	require.Empty(t, rows)
	watcherExec(t, s, "UPDATE agent_runs SET machine_id='test-machine',status='engineering',pr_number=NULL")
	rows, err = s.ListPRWatchRuns()
	require.NoError(t, err)
	require.Empty(t, rows)
	for _, mode := range []string{"legacy_pm", "finite_steps"} {
		for _, backend := range []string{"tmux", "noninteractive"} {
			t.Run(mode+"/"+backend, func(t *testing.T) {
				other, _ := testStore(t)
				raw, _ := reviewJSON(pyjson.O("orchestration_mode", mode, "orchestration_generation", watcherGeneration, "review_backend", backend))
				watcherExec(t, other, `INSERT INTO agent_runs(repository_full_name,github_issue_number,parent_branch,branch_name,status,runner_id,machine_id,worktree_basename,tmux_window,metadata)
    VALUES ('o/r',1,'main','feat/1','engineering','test-runner','test-machine','1','test',$1)`, raw)
				rows, err := other.ListMergeReconciliationRuns()
				require.NoError(t, err)
				if mode == "finite_steps" && backend == "noninteractive" {
					require.Len(t, rows, 1)
				} else {
					require.Empty(t, rows)
				}
				row, err := other.CompleteObservedMerge(fixtureAs[WatcherRun](watcherRun(t, other)), 45, fixtureAs[MergeObservation](pyjson.O()))
				require.NoError(t, err)
				if mode == "finite_steps" && backend == "noninteractive" {
					require.NotNil(t, row)
				} else {
					require.Nil(t, row)
				}
			})
		}
	}
}

// app.agent_runs.complete_observed_merge: generation/owner/lifecycle/association fences.
func TestWatcherCompleteMerge(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	for _, priorPR := range []any{nil, 7} {
		watcherExec(t, s, `UPDATE agent_runs SET status='fixing',pr_number=$1,locked_by='worker',lease_until=now()+interval '1 hour',
  metadata=metadata || '{"orchestration_mode":"finite_steps","review_backend":"noninteractive","orchestration_generation":"d81cb84c-803b-4e70-835a-99702c108cac","history":{"keep":true}}'`, priorPR)
		observed := watcherRun(t, s)
		for _, tc := range []struct {
			field string
			value any
		}{
			{"status", "engineering"}, {"pr_number", 8}, {"branch_name", "other"}, {"parent_branch", "develop"},
			{"runner_id", "other"}, {"machine_id", "other"},
			{"metadata", pyjson.O("orchestration_mode", "finite_steps", "review_backend", "noninteractive", "orchestration_generation", "bfce1df2-54dd-4657-a426-f67bdf5f820b")},
		} {
			value, old := tc.value, observed.Get(tc.field)
			if tc.field == "metadata" {
				value, _ = reviewJSON(value)
				old, _ = reviewJSON(old)
			}
			watcherExec(t, s, "UPDATE agent_runs SET "+tc.field+"=$1", value)
			row, err := s.CompleteObservedMerge(fixtureAs[WatcherRun](observed), 45, fixtureAs[MergeObservation](pyjson.O("outcome", "merged")))
			require.NoError(t, err)
			require.Nil(t, row, tc.field)
			watcherExec(t, s, "UPDATE agent_runs SET "+tc.field+"=$1", old)
		}
		row, err := s.CompleteObservedMerge(fixtureAs[WatcherRun](observed), 45, fixtureAs[MergeObservation](pyjson.O("outcome", "merged")))
		require.NoError(t, err)
		require.Equal(t, "done", fixtureJSON(row).Get("status"))
		require.True(t, pyjson.Equal(fixtureJSON(row).Get("pr_number"), 45))
		require.Nil(t, fixtureJSON(row).Get("locked_by"))
		require.Nil(t, fixtureJSON(row).Get("lease_until"))
		require.Nil(t, fixtureJSON(row).Get("block_reason"))
		require.True(t, pyjson.Equal(watcherRun(t, s).Get("local_review_fix_rounds_used"), observed.Get("local_review_fix_rounds_used")))
		require.True(t, pyjson.Equal(watcherRun(t, s).Get("metadata"), watcherExpectedMetadata("history", pyjson.O("keep", true), "external_merge", pyjson.O("outcome", "merged"))))
		row, err = s.CompleteObservedMerge(fixtureAs[WatcherRun](observed), 45, fixtureAs[MergeObservation](pyjson.O()))
		require.NoError(t, err)
		require.Nil(t, row)
	}
	for _, status := range []string{"done", "cancelled"} {
		watcherExec(t, s, "UPDATE agent_runs SET status=$1", status)
		row, err := s.CompleteObservedMerge(fixtureAs[WatcherRun](watcherRun(t, s)), 45, fixtureAs[MergeObservation](pyjson.O()))
		require.NoError(t, err)
		require.Nil(t, row)
	}
}

// app.agent_runs validators: Python whitespace and $ before a final newline.
func TestWatcherValidation(t *testing.T) {
	for _, tc := range []struct {
		repo  string
		valid bool
	}{
		{"o/r", true}, {"所有者/名前", true}, {"所有者/名前\n", false},
		{"o/r\n\n", false}, {"o/r\r\n", false}, {"o/r/x", false}, {"/r", false}, {"o/", false},
		{"o/ r", false}, {"o/r\u0085", false}, {"o/\u3000r", false}, {"o/\x1cr", false},
		{"o/r\u200b", true}, {"o/ré", true},
	} {
		err := RunSelection("", tc.repo, 1)
		if tc.valid {
			require.NoError(t, err, tc.repo)
		} else {
			require.Error(t, err)
		}
	}
	s := &Store{} // validation and false generations must never access SQL.
	for _, tc := range []struct {
		status  string
		reason  *string
		pr      int
		message string
	}{
		{"fixing", nil, 1, "update_pr_fields cannot enter fixing; use the dedicated local-review or PR-watcher transition"},
		{"unknown", nil, 1, "status must be one of: ready, claimed, pm_started, engineering, reviewing, fixing, pr_open, pr_watching, ready_to_merge, blocked, done, cancelled"},
		{"blocked", nil, 1, "block_reason is required when status is blocked"},
		{"pr_open", nil, 0, "pr_number must be positive when set"},
		{"pr_open", nil, -1, "pr_number must be positive when set"},
	} {
		_, err := s.UpdatePRFields(testRunID(t, s, "o/r", 1), PRFields{Status: &tc.status, PRNumber: &tc.pr, BlockReason: tc.reason})
		watcherError(t, err, "ValueError", tc.message)
	}
	for _, reason := range []string{"", " \u3000\x1c"} {
		_, err := s.MarkBlocked(testRunID(t, s, "o/r", 1), reason, nil, nil)
		watcherError(t, err, "ValueError", "block_reason is required when status is blocked")
	}
	for _, value := range []any{true, false, 0, -1, 7.0, "7", nil} {
		_, err := s.MarkPRWatcherFixing(testRunID(t, s, "o/r", 1), fixtureInteger(value), PRFields{})
		watcherError(t, err, "ValueError", "observed_pr_number must be a positive integer")
	}
	require.Error(t, RunSelection("", "bad", 1))
	require.Error(t, RunSelection("", "o/r", 0))
	for _, tc := range []struct {
		status          string
		pr              int
		branch, message string
	}{
		{"invalid", 1, "feat/1", "invalid expected_status: 'invalid'"},
		{"pr_open", 0, "feat/1", "expected_pr_number must be positive"},
		{"pr_open", 1, "", "expected_head_branch must be non-empty without whitespace"},
		{"pr_open", 1, "feat/1\n", "expected_head_branch must be non-empty without whitespace"},
		{"pr_open", 1, "feat/\u30001", "expected_head_branch must be non-empty without whitespace"},
	} {
		_, _, err := s.RecordIssueLabelProjectionObservation(testRunID(t, s, "o/r", 1), tc.status, tc.pr, tc.branch, "", *fixtureAs[IssueLabelProjection](pyjson.O()))
		watcherError(t, err, "ValueError", tc.message)
	}
	for _, value := range []any{nil, false, 0, "", []any{}, pyjson.O()} {
		row, err := s.CompleteObservedMerge(fixtureAs[WatcherRun](pyjson.O("metadata", pyjson.O("orchestration_generation", value))), 7, fixtureAs[MergeObservation](pyjson.O()))
		require.NoError(t, err)
		require.Nil(t, row)
	}
	_, err := s.CompleteObservedMerge(fixtureAs[WatcherRun](pyjson.O()), 0, fixtureAs[MergeObservation](pyjson.O()))
	watcherError(t, err, "ValueError", "github_issue_number must be a positive integer")
}

func TestWatcherFinalNewlineCoordinates(t *testing.T) {
	s, _ := testStore(t)
	for _, allowed := range [][]string{nil, {"pr_open"}} {
		_, err := s.UpdatePRFields(testRunID(t, s, "o/r\n", 1), PRFields{AllowedFromStatuses: allowed})
		watcherError(t, err, "AgentRunNotFound", "agent_runs row was not found")
	}
	_, err := s.MarkPRWatcherFixing(testRunID(t, s, "o/r\n", 1), fixtureInteger(7), PRFields{})
	watcherError(t, err, "AgentRunNotFound", "agent_runs row was not found")
}

// app.agent_runs.record_issue_label_projection_observation shares the projector lock key.
func TestWatcherProjectionLock(t *testing.T) {
	s, url := testStore(t)
	watcherSeed(t, s, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	locker, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer locker.Close(context.Background())
	tx, err := locker.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(context.Background())
	_, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('o/r#1',0))")
	require.NoError(t, err)
	result := make(chan error, 1)
	go func() {
		_, applied, err := s.RecordIssueLabelProjectionObservation(testRunID(t, s, "o/r", 1), "pr_watching", 7, "1", "z", *fixtureAs[IssueLabelProjection](pyjson.O("head_sha", "a")))
		if err == nil && !applied {
			err = fmt.Errorf("observation refused")
		}
		result <- err
	}()
	for {
		var waiting bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database()))`).Scan(&waiting)
		require.NoError(t, err)
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("observation did not wait for projector lock: %v", err)
		default:
		}
	}
	require.NoError(t, tx.Commit(ctx))
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

// tests/test_merge_reconciliation_postgres.py: late Engineer results and PM/review history.
func TestWatcherMergeHistory(t *testing.T) {
	t.Run("late-engineer-submission", func(t *testing.T) {
		s, _ := testStore(t)
		assignment := seedEngineerSubmission(t, s, false)
		row, err := s.CompleteObservedMerge(fixtureAs[WatcherRun](watcherRun(t, s)), 45, fixtureAs[MergeObservation](pyjson.O("outcome", "merged")))
		require.NoError(t, err)
		require.NotNil(t, row)
		_, _, err = s.submitEngineer(assignment, false)
		watcherError(t, err, "EngineerReportRejected", "engineer assignment has advanced")
		require.Equal(t, "done", watcherRun(t, s).Get("status"))
	})
	t.Run("preserve-review-and-pm-history", func(t *testing.T) {
		s, _ := testStore(t)
		job := seedPREffect(t, s)
		id := pyjson.Str(job.Get("step_execution_id"))
		watcherExec(t, s, "UPDATE pm_step_executions SET effect_state='pending' WHERE step_execution_id=$1", id)
		job, err := s.engineerStep(id)
		require.NoError(t, err)
		prior, err := reviewOne(s.conn, "SELECT * FROM review_results WHERE execution_id=$1", selectionExecution)
		require.NoError(t, err)
		require.NotNil(t, prior)
		observed := watcherRun(t, s)
		row, err := s.CompleteObservedMerge(fixtureAs[WatcherRun](observed), 45, fixtureAs[MergeObservation](pyjson.O("outcome", "merged")))
		require.NoError(t, err)
		require.NotNil(t, row)
		current, err := s.engineerStep(id)
		require.NoError(t, err)
		require.True(t, pyjson.Equal(job, current))
		result, err := reviewOne(s.conn, "SELECT * FROM review_results WHERE execution_id=$1", selectionExecution)
		require.NoError(t, err)
		require.True(t, pyjson.Equal(prior, result))
		stepRow, err := s.pmBeginEffect(id)
		require.NoError(t, err)
		require.Nil(t, stepRow)
		require.Error(t, s.PMFinishPR(id, 45))
		stepRow, err = s.pmClaim(selectionOwner)
		require.NoError(t, err)
		require.Nil(t, stepRow)
		applied, err := s.applyCurrentResult(testRunID(t, s, "o/r", 1), selectionExecution, strings.Repeat("a", 40), nil)
		require.NoError(t, err)
		require.Equal(t, "stale", applied.Get("next_step"))
		require.Equal(t, "done", watcherRun(t, s).Get("status"))
	})
}
