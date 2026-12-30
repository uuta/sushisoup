package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestCommandMarkBlocked(t *testing.T) {
	s, _ := testStore(t)
	for i, status := range []string{"ready", "claimed", "pm_started", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge", "blocked", "done", "cancelled"} {
		t.Run("commands-mark-blocked-from-"+status, func(t *testing.T) {
			issue := i + 1
			seedCommandRun(t, s, issue)
			launcherExec(t, s, `UPDATE agent_runs SET status=$1,block_reason=CASE WHEN $1='blocked' THEN 'old' END,locked_by='owner',lease_until=now()+interval '1 hour',pr_review_fix_rounds=2 WHERE github_issue_number=$2`, status, issue)
			before, err := s.reviewRun("o/r", issue)
			require.NoError(t, err)
			reason := "  Specific owner's ~~~ prerequisite 界\u3000"
			run, err := s.commandMarkBlocked(testRunID(t, s, "o/r", issue), reason)
			if status == "ready" || status == "pm_started" || status == "done" || status == "cancelled" {
				require.ErrorContains(t, err, "refusing to move")
				require.ErrorContains(t, err, "its status is '"+status+"'")
				after, e := s.reviewRun("o/r", issue)
				require.NoError(t, e)
				require.True(t, pyjson.Equal(before, after))
				return
			}
			require.NoError(t, err)
			require.Equal(t, "blocked", run.Get("status"))
			require.Equal(t, reason, run.Get("block_reason"))
			require.Nil(t, run.Get("locked_by"))
			require.Nil(t, run.Get("lease_until"))
			for _, key := range []string{"pr_number", "pr_review_fix_rounds", "metadata", "runner_id", "machine_id"} {
				require.True(t, pyjson.Equal(before.Get(key), run.Get(key)), key)
			}
			persisted, err := s.reviewRun("o/r", issue)
			require.NoError(t, err)
			require.True(t, pyjson.Equal(run, persisted))
		})
	}
	for _, reason := range []string{"", "\u3000\x1c"} {
		_, err := s.commandMarkBlocked(testRunID(t, s, "o/r", 1), reason)
		require.EqualError(t, err, "block_reason is required when status is blocked")
	}
	_, err := s.commandMarkBlocked(testRunID(t, s, "o/r", 99), "blocker")
	require.EqualError(t, err, "agent_runs row was not found")
}
func TestCommandMarkPROpen(t *testing.T) {
	s, _ := testStore(t)
	for i, status := range []string{"ready", "claimed", "pm_started", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge", "blocked", "done", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			issue := i + 1
			seedCommandRun(t, s, issue)
			launcherExec(t, s, `UPDATE agent_runs SET status=$1,block_reason=CASE WHEN $1 IN ('blocked','fixing') THEN 'old' END,locked_by='owner',lease_until=now()+interval '1 hour',pr_review_fix_rounds=2 WHERE github_issue_number=$2`, status, issue)
			before, err := s.reviewRun("o/r", issue)
			require.NoError(t, err)
			run, err := s.commandMarkPROpen(testRunID(t, s, "o/r", issue), 8, nil)
			if status != "reviewing" && status != "fixing" {
				require.ErrorContains(t, err, "refusing to move")
				after, e := s.reviewRun("o/r", issue)
				require.NoError(t, e)
				require.True(t, pyjson.Equal(before, after))
				return
			}
			require.NoError(t, err)
			require.Equal(t, "pr_open", run.Get("status"))
			require.True(t, pyjson.Equal(8, run.Get("pr_number")))
			require.Nil(t, run.Get("block_reason"))
			for _, key := range []string{"locked_by", "lease_until", "pr_review_fix_rounds"} {
				require.True(t, pyjson.Equal(before.Get(key), run.Get(key)), key)
			}
			metadata := reviewObject(run.Get("metadata"))
			require.Equal(t, "preserve", metadata.Get("unmanaged"))
			require.True(t, pyjson.Equal(pyjson.O("pr_number", 8), metadata.Get("pr_open")))
			again, e := s.commandMarkPROpen(testRunID(t, s, "o/r", issue), 8, nil)
			require.ErrorContains(t, e, "refusing to move")
			require.Nil(t, again)
		})
	}
	for _, pr := range []int{0, -1} {
		_, err := s.commandMarkPROpen(testRunID(t, s, "o/r", 2), pr, nil)
		require.EqualError(t, err, "pr_number must be positive when set")
	}
	_, err := s.commandMarkPROpen(testRunID(t, s, "o/r", 99), 7, nil)
	require.EqualError(t, err, "agent_runs row was not found")
}
func TestCommandMetadata(t *testing.T) {
	s, _ := testStore(t)
	seedCommandRun(t, s, 1)
	seedCommandRun(t, s, 2)
	for _, value := range []*pyjson.Object{pyjson.O("slack_blocked_notified", pyjson.O("generation", 1)), pyjson.O("slack_blocked_notified", pyjson.O("generation", 2)), pyjson.O("slack_pr_open_notified", pyjson.O("pr_number", 7))} {
		require.NoError(t, s.CommandMergeMetadata(testRunID(t, s, "o/r", 1), value))
	}
	run, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	metadata := reviewObject(run.Get("metadata"))
	require.Equal(t, "preserve", metadata.Get("unmanaged"))
	require.True(t, pyjson.Equal(pyjson.O("generation", 2), metadata.Get("slack_blocked_notified")))
	require.True(t, pyjson.Equal(pyjson.O("pr_number", 7), metadata.Get("slack_pr_open_notified")))
	other, err := s.reviewRun("o/r", 2)
	require.NoError(t, err)
	require.Nil(t, reviewObject(other.Get("metadata")).Get("slack_blocked_notified"))
	require.EqualError(t, s.CommandMergeMetadata(testRunID(t, s, "o/r", 99), pyjson.O()), "agent_runs row was not found")
	for _, tc := range []struct {
		repo  string
		issue int
	}{{"bad", 1}, {"o/ r", 1}, {"o/r", 0}} {
		_, err = s.commandMarkBlocked(testRunID(t, s, tc.repo, tc.issue), "reason")
		require.Error(t, err)
		_, err = s.commandMarkPROpen(testRunID(t, s, tc.repo, tc.issue), 7, nil)
		require.Error(t, err)
		require.Error(t, s.CommandMergeMetadata(testRunID(t, s, tc.repo, tc.issue), pyjson.O()))
	}
}

// The normalized publication helper keeps these consumer tests independent of models.
func seedCommandResult(t *testing.T, s *Store, status, blocker string) {
	t.Helper()
	seedReviewSelection(t, s, 1, selectionExecution)
	launcherExec(t, s, `UPDATE review_executions SET state='publishing',result_sha256=repeat('c',64),outcome='completed',next_action='consume'`)
	publishCommandResult(t, s, selectionExecution, status, blocker)
}

func publishCommandResult(t *testing.T, s *Store, execution, status, blocker string) {
	t.Helper()
	publishCommandResultForRun(t, s, testRunID(t, s, "o/r", 1), execution, status, blocker)
}

func publishCommandResultForRun(t *testing.T, s *Store, runID, execution, status, blocker string) {
	t.Helper()
	var kind any
	if blocker != "" {
		kind = blocker
	}
	doc := pyjson.O("status", status, "blocker_kind", kind, "summary", "Review complete", "verification", []any{"go test ./..."}, "must_fix", []any{}, "optional", []any{}, "dispositions", []any{})
	var candidates []any
	if status == "fix_required" {
		finding := pyjson.O("id", "f1", "title", "Fixture defect", "description", "Failure", "location", "file:1", "severity", "high", "evidence", "Observed", "contract", "AC")
		id, err := reviewprotocol.FindingCandidateID(finding)
		require.NoError(t, err)
		doc.Set("must_fix", []any{finding})
		doc.Set("dispositions", []any{pyjson.O("candidate_id", id, "source_lenses", []any{"requirements"}, "disposition", "accepted_must_fix", "reason", "Violation", "result_finding_index", 0)})
		candidates = []any{pyjson.O("candidate_id", id, "finding", finding)}
	}
	require.NoError(t, lockReviewRun(s, runID, reviewOne, func(tx *ReviewTx, _ *pyjson.Object) error {
		job, err := tx.ExecutionForUpdate(execution)
		if err != nil {
			return err
		}
		if err = tx.PersistReviewResult(NewReviewPublication(job, doc, pyjson.O("lenses", []any{}), pyjson.O(), pyjson.O(), candidates)); err != nil {
			return err
		}
		return tx.PublishComplete(execution)
	}))
}
func TestCommandCurrentResult(t *testing.T) {
	s, _ := testStore(t)
	seedCommandResult(t, s, "clean", "")
	result, err := s.CommandCurrentResult(testRunID(t, s, "o/r", 1))
	require.NoError(t, err)
	require.Equal(t, "completed", result.State)
	require.Equal(t, strings.Repeat("a", 40), result.HeadSHA)
	require.Equal(t, "clean", result.Status)
	require.Nil(t, result.AppliedAt)
	for _, sql := range []string{`UPDATE agent_runs SET metadata=metadata||'{"local_review_generation":2}'`, `UPDATE agent_runs SET metadata=metadata||'{"local_review_generation":1,"review_execution_id":"71990bd6-b087-449a-9be4-540b94275aff"}'`} {
		launcherExec(t, s, sql)
		result, err = s.CommandCurrentResult(testRunID(t, s, "o/r", 1))
		require.NoError(t, err)
		require.Nil(t, result)
	}
	result, err = s.CommandCurrentResult(testRunID(t, s, "other/repo", 1))
	require.NoError(t, err)
	require.Nil(t, result)
}
func TestApplyCurrentResult(t *testing.T) {
	for _, tc := range []struct {
		name, status, blocker, next, run string
		used                             int
	}{
		{"clean", "clean", "", "open_pr", "reviewing", 0},
		{"not-clean", "fix_required", "", "fix", "fixing", 1},
		{"verification", "blocked", "verification", "fix", "fixing", 1},
		{"product", "blocked", "product", "blocked", "blocked", 0},
		{"budget", "blocked", "verification", "blocked", "blocked", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testStore(t)
			seedCommandResult(t, s, tc.status, tc.blocker)
			if tc.name == "budget" {
				launcherExec(t, s, `UPDATE agent_runs SET local_review_fix_rounds_used=3`)
			}
			result, err := s.applyCurrentResult(testRunID(t, s, "o/r", 1), selectionExecution, strings.Repeat("a", 40), nil)
			require.NoError(t, err)
			require.Equal(t, tc.next, result.Get("next_step"))
			require.Equal(t, true, result.Get("first_application"))
			require.NotNil(t, result.Get("applied_at"))
			run, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			require.Equal(t, tc.run, run.Get("status"))
			require.True(t, pyjson.Equal(tc.used, run.Get("local_review_fix_rounds_used")))
			require.Equal(t, selectionExecution, reviewObject(run.Get("metadata")).Get("review_execution_consumed"))
			require.NotNil(t, selectionJob(t, s).Get("consumed_at"))
			replay, err := s.applyCurrentResult(testRunID(t, s, "o/r", 1), selectionExecution, strings.Repeat("a", 40), nil)
			require.NoError(t, err)
			require.Equal(t, false, replay.Get("first_application"))
			require.Equal(t, tc.next, replay.Get("next_step"))
			if tc.name == "clean" {
				opened, err := s.commandMarkPROpen(testRunID(t, s, "o/r", 1), 7, selectionExecution)
				require.NoError(t, err)
				require.Equal(t, "pr_open", opened.Get("status"))
			}
		})
	}
}
func TestCommandPRResultFences(t *testing.T) {
	for _, kind := range []string{"unapplied", "generation", "execution", "not-clean", "incomplete", "running-with-applied-result", "wrong-head", "ownership", "schema", "rollback"} {
		t.Run(kind, func(t *testing.T) {
			s, _ := testStore(t)
			status, blocker := "clean", ""
			if kind == "not-clean" {
				status, blocker = "blocked", "verification"
			}
			seedCommandResult(t, s, status, blocker)
			head := strings.Repeat("a", 40)
			switch kind {
			case "generation":
				launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata||'{"local_review_generation":2}'`)
			case "execution":
				launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata||'{"review_execution_id":"71990bd6-b087-449a-9be4-540b94275aff"}'`)
			case "incomplete":
				launcherExec(t, s, `UPDATE review_executions SET state='running',outcome=NULL,next_action=NULL`)
			case "ownership":
				launcherExec(t, s, `UPDATE agent_runs SET runner_id='other'`)
			case "wrong-head":
				head = strings.Repeat("b", 40)
			case "schema":
				launcherExec(t, s, `UPDATE review_results SET status='fix_required'`)
			}
			if kind != "unapplied" {
				var callback func(*ReviewTx, *pyjson.Object, *pyjson.Object) error
				sentinel := errors.New("rollback consumer")
				if kind == "rollback" {
					callback = func(*ReviewTx, *pyjson.Object, *pyjson.Object) error { return sentinel }
				}
				result, err := s.applyCurrentResult(testRunID(t, s, "o/r", 1), selectionExecution, head, callback)
				switch kind {
				case "incomplete", "ownership", "wrong-head", "schema":
					require.Error(t, err)
				case "rollback":
					require.ErrorIs(t, err, sentinel)
				default:
					require.NoError(t, err)
					if kind == "generation" || kind == "execution" {
						require.Equal(t, "stale", result.Get("next_step"))
					}
				}
			}
			if kind == "running-with-applied-result" {
				launcherExec(t, s, `UPDATE review_executions SET state='running',outcome=NULL,next_action=NULL`)
			}
			before, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			_, err = s.commandMarkPROpen(testRunID(t, s, "o/r", 1), 7, selectionExecution)
			require.Error(t, err)
			run, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			require.True(t, pyjson.Equal(before, run))
			require.Nil(t, run.Get("pr_number"))
			require.NotEqual(t, "pr_open", run.Get("status"))
			if kind == "unapplied" || kind == "rollback" || kind == "schema" || kind == "wrong-head" || kind == "ownership" || kind == "incomplete" {
				var applied bool
				require.NoError(t, s.conn.QueryRow(context.Background(), `SELECT applied_at IS NOT NULL FROM review_results`).Scan(&applied))
				require.False(t, applied)
			}
		})
	}
}
