package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// Ignore fixture setup; inspect every actual status change made by the operation.
func transitionHistoryStart(t *testing.T, s *Store) int64 {
	t.Helper()
	var id int64
	require.NoError(t, s.conn.QueryRow(context.Background(), `SELECT COALESCE(max(history_id),0) FROM run_status_history`).Scan(&id))
	return id
}
func requireListedHistory(t *testing.T, s *Store, after int64, want ...string) {
	t.Helper()
	rows, err := s.conn.Query(context.Background(), `SELECT COALESCE(previous_status,''),new_status FROM run_status_history WHERE history_id>$1 AND event_kind<>'baseline' AND previous_status IS DISTINCT FROM new_status ORDER BY history_id`, after)
	require.NoError(t, err)
	defer rows.Close()
	var got []string
	for rows.Next() {
		var from, to string
		require.NoError(t, rows.Scan(&from, &to))
		require.True(t, allowedRunTransition(from, to), "%s -> %s", from, to)
		got = append(got, from+" -> "+to)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, want, got)
	t.Logf("run_status_history: transitions=%v; unlisted=0", got)
}

func TestBlockedWatcherTransitionHistory(t *testing.T) {
	for _, target := range watcherStatuses {
		t.Run(target, func(t *testing.T) {
			s, _ := testStore(t)
			watcherSeed(t, s, 1)
			watcherExec(t, s, `UPDATE agent_runs SET status='blocked',block_reason='owner decision'`)
			before := watcherRun(t, s)
			after := transitionHistoryStart(t, s)
			reason := "owner decision"
			row, err := s.UpdatePRFields(testRunID(t, s, "o/r", 1), PRFields{Status: &target, BlockReason: &reason, AllowedFromStatuses: []string{"blocked"}})
			if target == "done" || target == "cancelled" {
				require.NoError(t, err)
				require.Equal(t, target, fixtureJSON(row).Get("status"))
				requireListedHistory(t, s, after, "blocked -> "+target)
			} else if target == "blocked" {
				require.NoError(t, err)
				requireListedHistory(t, s, after)
			} else {
				require.Error(t, err)
				require.True(t, pyjson.Equal(before, watcherRun(t, s)))
				requireListedHistory(t, s, after)
			}
		})
	}
	t.Run("merge", func(t *testing.T) {
		s, _ := testStore(t)
		watcherSeed(t, s, 1)
		watcherExec(t, s, `UPDATE agent_runs SET status='blocked',block_reason='owner decision'`)
		after := transitionHistoryStart(t, s)
		row, err := s.MarkDone(testRunID(t, s, "o/r", 1), fixtureAs[WatcherMetadata](pyjson.O()), []string{"blocked"})
		require.NoError(t, err)
		require.Equal(t, "done", fixtureJSON(row).Get("status"))
		requireListedHistory(t, s, after, "blocked -> done")
	})
	t.Run("closed issue", func(t *testing.T) {
		s, _ := testStore(t)
		watcherSeed(t, s, 1)
		watcherExec(t, s, `UPDATE agent_runs SET status='blocked',block_reason='owner decision'`)
		after := transitionHistoryStart(t, s)
		row, err := s.CancelClosedIssue(fixtureAs[WatcherRun](watcherRun(t, s)))
		require.NoError(t, err)
		require.Equal(t, "cancelled", fixtureJSON(row).Get("status"))
		requireListedHistory(t, s, after, "blocked -> cancelled")
	})
}

func TestContractResetLauncherRepairHistory(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	run, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
	require.NoError(t, err)
	require.NoError(t, s.RecordIssueSnapshot(ctx, run, IssueSnapshot{Body: "original", State: "OPEN"}))
	watcherExec(t, s, `UPDATE agent_runs SET status='blocked',pr_number=7,pr_review_fix_rounds=3,block_reason='cap',metadata=metadata || '{"pr_review_fix_limit_reason":"cap"}'`)
	after := transitionHistoryStart(t, s)
	ready, err := s.ResetPRReviewContract(fixtureAs[WatcherRun](watcherRun(t, s)), "updated contract", time.Now().Add(time.Hour).Format(time.RFC3339Nano))
	require.NoError(t, err)
	require.NotNil(t, ready)
	require.Equal(t, "ready", fixtureJSON(ready).Get("status"))
	require.True(t, pyjson.Equal(0, fixtureJSON(ready).Get("pr_review_fix_rounds")))
	// The next launcher cycle reclaims without any owner resume command.
	reclaimed, err := s.ClaimReady(ctx, run, time.Now())
	require.NoError(t, err)
	require.NotNil(t, reclaimed)
	require.Equal(t, "pr_open", reclaimed.Status)
	ack, err := s.AcknowledgePRReviewContractComment(fixtureAs[WatcherRun](watcherRun(t, s)))
	require.NoError(t, err)
	require.NotNil(t, ack)
	fixing, err := s.MarkPRWatcherFixing(testRunID(t, s, "o/r", 1), fixtureInteger(7), PRFields{IncrementFixRounds: true})
	require.NoError(t, err)
	require.Equal(t, "fixing", fixtureJSON(fixing).Get("status"))
	require.True(t, pyjson.Equal(1, fixtureJSON(fixing).Get("pr_review_fix_rounds")))
	requireListedHistory(t, s, after, "blocked -> ready", "ready -> pr_open", "pr_open -> fixing")
}

func TestMarkPROpenTransitionHistory(t *testing.T) {
	for _, status := range watcherStatuses {
		t.Run(status, func(t *testing.T) {
			s, _ := testStore(t)
			seedCommandRun(t, s, 1)
			watcherExec(t, s, `UPDATE agent_runs SET status=$1,block_reason=CASE WHEN $1='blocked' THEN 'owner decision' END`, status)
			after := transitionHistoryStart(t, s)
			row, err := s.commandMarkPROpen(testRunID(t, s, "o/r", 1), 7, nil)
			if status == "reviewing" || status == "fixing" {
				require.NoError(t, err)
				require.Equal(t, "pr_open", row.Get("status"))
				requireListedHistory(t, s, after, status+" -> pr_open")
			} else {
				require.Error(t, err)
				require.Equal(t, status, watcherRun(t, s).Get("status"))
				requireListedHistory(t, s, after)
			}
		})
	}
}

func TestPMStartedCannotApplyReviewHistory(t *testing.T) {
	for _, result := range []string{"clean", "fix_required", "blocked"} {
		t.Run(result, func(t *testing.T) {
			s, _ := testStore(t)
			blocker := ""
			if result == "blocked" {
				blocker = "product"
			}
			seedCommandResult(t, s, result, blocker)
			watcherExec(t, s, `UPDATE agent_runs SET status='pm_started'`)
			after := transitionHistoryStart(t, s)
			_, err := s.applyCurrentResult(testRunID(t, s, "o/r", 1), selectionExecution, strings.Repeat("a", 40), nil)
			require.ErrorContains(t, err, "not eligible")
			require.Equal(t, "pm_started", watcherRun(t, s).Get("status"))
			requireListedHistory(t, s, after)
		})
	}
}

func TestPMStartedCannotBlockHistory(t *testing.T) {
	for _, operation := range []string{"human", "uncertain", "command"} {
		t.Run(operation, func(t *testing.T) {
			s, _ := testStore(t)
			seedPMStep(t, s)
			watcherExec(t, s, `UPDATE agent_runs SET status='pm_started'`)
			watcherExec(t, s, `UPDATE pm_step_executions SET state='failed',effect_state='applying',error_code='fixture'`)
			after := transitionHistoryStart(t, s)
			switch operation {
			case "human":
				require.Error(t, s.PMFinishHuman(pmTestID, "reason"))
			case "uncertain":
				applied, err := s.pmBlock(pmTestID, "reason", "uncertain", true, nil)
				require.NoError(t, err)
				require.False(t, applied)
			case "command":
				_, err := s.commandMarkBlocked(testRunID(t, s, "o/r", 1), "reason")
				require.Error(t, err)
			}
			require.Equal(t, "pm_started", watcherRun(t, s).Get("status"))
			requireListedHistory(t, s, after)
		})
	}
}

func TestPMStartedCannotEnqueueReviewHistory(t *testing.T) {
	s, _ := testStore(t)
	candidate := seedEngineerSubmission(t, s, false)
	_, _, err := s.submitEngineer(candidate, false)
	require.NoError(t, err)
	spec, err := reviewprotocol.Specification(reviewprotocol.Standard)
	require.NoError(t, err)
	raw, err := reviewJSON(spec)
	require.NoError(t, err)
	selection, err := reviewOne(s.conn, `UPDATE review_workflow_selections SET workflow_identifier='noninteractive',workflow_version='v1',workflow_configuration=$1::jsonb,selected_at=now() RETURNING *`, raw)
	require.NoError(t, err)
	request, err := reviewprotocol.ResolveRequest(reviewObject(selection.Get("review_input")), spec)
	require.NoError(t, err)
	hash, err := CommandHash(request)
	require.NoError(t, err)
	watcherExec(t, s, `UPDATE agent_runs SET status='pm_started'`)
	after := transitionHistoryStart(t, s)
	err = lockReviewRun(s, testRunID(t, s, "o/r", 1), reviewOne, func(tx *ReviewTx, run *pyjson.Object) error {
		return s.pmEnqueueReview(tx, run, selection, candidate.Head, hash)
	})
	require.ErrorContains(t, err, "not eligible")
	require.Zero(t, engineerCount(t, s, "review_executions"))
	require.Equal(t, "pm_started", watcherRun(t, s).Get("status"))
	requireListedHistory(t, s, after)
}

func TestBlockedWatcherUpdateWithoutCallerGuard(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	watcherExec(t, s, `UPDATE agent_runs SET status='blocked',block_reason='owner decision'`)
	after := transitionHistoryStart(t, s)
	for _, target := range []string{"pr_open", "pr_watching", "ready_to_merge", "ready"} {
		_, err := s.UpdatePRFields(testRunID(t, s, "o/r", 1), PRFields{Status: &target})
		require.ErrorContains(t, err, "refusing to move")
		require.Equal(t, "blocked", watcherRun(t, s).Get("status"))
	}
	requireListedHistory(t, s, after)
}
