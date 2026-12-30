package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

const selectionExecution = "71990bd6-b087-449a-9be4-540b94275a00"
const selectionOwner = "71990bd6-b087-449a-9be4-540b94275a02"

func seedReviewSelection(t *testing.T, s *Store, issue int, id string) {
	t.Helper()
	_, err := s.AcquireClaim(context.Background(), launcherClaim(t, s, issue))
	require.NoError(t, err)
	launcherExec(t, s, `UPDATE agent_runs SET status='reviewing',metadata=metadata||jsonb_build_object('review_execution_id',$1::text,'local_review_generation',1) WHERE github_issue_number=$2`, id, issue)
	insertQueuedReview(t, s, issue, id)
}

func insertQueuedReview(t *testing.T, s *Store, issue int, id string) {
	t.Helper()
	launcherExec(t, s, `INSERT INTO review_executions(execution_id,agent_run_id,generation,head_sha,request_sha256,state,artifact_relative_path,deadline_at) SELECT $1::uuid,run_id,1,repeat('a',40),repeat('b',64),'queued','tmp/review-executions/'||$1::text,now()+interval '1 hour' FROM agent_runs WHERE github_issue_number=$2`, id, issue)
}
func selectionJob(t *testing.T, s *Store) *pyjson.Object {
	t.Helper()
	row, err := reviewOne(s.conn, `SELECT * FROM review_executions WHERE execution_id=$1`, selectionExecution)
	require.NoError(t, err)
	require.NotNil(t, row)
	return row
}
func TestReviewSelection(t *testing.T) {
	s, _ := testStore(t)
	seedReviewSelection(t, s, 1, selectionExecution)
	t.Run("review-status-invalid-repository", func(t *testing.T) {
		for _, repo := range []string{"invalid", "o/ r", "o/r/extra"} {
			_, err := s.ResolveRun(t.Context(), "", repo, 1)
			require.EqualError(t, err, "repository_full_name must be owner/name with no whitespace")
		}
		_, err := s.ResolveRun(t.Context(), "", "o/r", 0)
		require.EqualError(t, err, "--issue is required without --run and must be positive")
	})
	t.Run("review-status-missing-run", func(t *testing.T) {
		_, err := s.ReviewRunSnapshot(testRunID(t, s, "o/r", 99))
		require.EqualError(t, err, "agent_runs row was not found")
	})
	t.Run("review-selection-no-current", func(t *testing.T) {
		run, err := s.ReviewRunSnapshot(testRunID(t, s, "o/r", 1))
		require.NoError(t, err)
		require.Equal(t, "reviewing", run.Status)
		launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata||'{"local_review_generation":2}'`)
		job, err := s.ReviewCurrent(testRunID(t, s, "o/r", 1))
		require.NoError(t, err)
		require.Nil(t, job)
		launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata||'{"local_review_generation":1}'`)
	})
	t.Run("review-selection-non-active", func(t *testing.T) {
		for i, status := range []string{"ready", "claimed", "pm_started", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge", "blocked", "done", "cancelled"} {
			_, err := s.AcquireClaim(context.Background(), launcherClaim(t, s, i+2))
			require.NoError(t, err)
			launcherExec(t, s, `UPDATE agent_runs SET status=$1,block_reason=CASE WHEN $1='blocked' THEN 'reason' END,pr_number=CASE WHEN $1 IN ('pr_open','pr_watching','ready_to_merge') THEN 7 END WHERE github_issue_number=$2`, status, i+2)
		}
		rows, err := s.ReviewActive()
		require.NoError(t, err)
		counts := map[string]int{}
		for _, r := range rows {
			counts[r.Status]++
		}
		require.Equal(t, map[string]int{"claimed": 1, "pm_started": 1, "engineering": 1, "reviewing": 2, "fixing": 1, "pr_open": 1, "pr_watching": 1, "ready_to_merge": 1}, counts)
	})
	t.Run("review-updated-order", func(t *testing.T) {
		// The update trigger stamps transaction time; use separate transactions, not a sleep.
		launcherExec(t, s, `UPDATE agent_runs SET status=status WHERE github_issue_number=1`)
		rows, err := s.ReviewActive()
		require.NoError(t, err)
		require.Equal(t, 1, rows[len(rows)-1].Issue)
	})
}
func TestReviewClaim(t *testing.T) {
	for _, name := range []string{"claim", "review-recovery-claim-pr", "review-recovery-claim-not-reviewing", "review-claim-current-split", "other-runner", "other-machine", "review-retry-not-due", "expired"} {
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			seedReviewSelection(t, s, 1, selectionExecution)
			switch name {
			case "review-recovery-claim-pr":
				launcherExec(t, s, `UPDATE agent_runs SET pr_number=7`)
			case "review-recovery-claim-not-reviewing":
				launcherExec(t, s, `UPDATE agent_runs SET status='engineering'`)
			case "review-claim-current-split":
				launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata||'{"review_execution_id":"71990bd6-b087-449a-9be4-540b94275a01"}'`)
			case "other-runner":
				launcherExec(t, s, `UPDATE agent_runs SET runner_id='other'`)
			case "other-machine":
				launcherExec(t, s, `UPDATE agent_runs SET machine_id='other'`)
			case "review-retry-not-due":
				launcherExec(t, s, `UPDATE review_executions SET outcome='retryable',next_action='retry',retry_not_before=now()+interval '1 hour',attempt_count=1`)
			case "expired":
				launcherExec(t, s, `UPDATE review_executions SET deadline_at=now()-interval '1 second'`)
			}
			before := selectionJob(t, s)
			if name == "review-claim-current-split" {
				current, err := s.ReviewCurrent(testRunID(t, s, "o/r", 1))
				require.NoError(t, err)
				require.Equal(t, selectionExecution, current.ExecutionID)
			}
			job, err := s.ReviewClaim(testRunID(t, s, "o/r", 1), selectionOwner)
			require.NoError(t, err)
			if name != "claim" {
				require.Nil(t, job)
				require.True(t, pyjson.Equal(before, selectionJob(t, s)))
			} else {
				require.Equal(t, "running", job.State)
				require.Equal(t, selectionOwner, *job.OwnerToken)
				require.Equal(t, 1, job.AttemptCount)
				require.NotNil(t, job.StartedAt)
				again, err := s.ReviewClaim(testRunID(t, s, "o/r", 1), "71990bd6-b087-449a-9be4-540b94275a03")
				require.NoError(t, err)
				require.Nil(t, again)
			}
		})
	}
}
func TestReviewAdvisoryLock(t *testing.T) {
	s, raw := testStore(t)
	other, err := OpenWithLookup(context.Background(), func(k string) string {
		return map[string]string{"SUSHISOUP_DATABASE_URL": raw, "SUSHISOUP_RUNNER_ID": s.Identity.Runner, "SUSHISOUP_MACHINE_ID": s.Identity.Machine}[k]
	})
	require.NoError(t, err)
	defer other.Close()
	held, err := s.ReviewAdvisoryLock()
	require.NoError(t, err)
	require.True(t, held)
	held, err = other.ReviewAdvisoryLock()
	require.NoError(t, err)
	require.False(t, held)
	other.Identity.Machine = "different-machine"
	held, err = other.ReviewAdvisoryLock()
	require.NoError(t, err)
	require.True(t, held)
	other.Identity.Machine = s.Identity.Machine
	s.Close()
	// PostgreSQL releases session locks after processing the disconnect.
	require.Eventually(t, func() bool {
		held, err = other.ReviewAdvisoryLock()
		return err == nil && held
	}, 500*time.Millisecond, time.Millisecond)
	require.NoError(t, err)
}
func TestReviewRecover(t *testing.T) {
	for _, name := range []string{"review-recovery-foreign-running", "review-other-running-owner", "same-owner", "other-machine"} {
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			seedReviewSelection(t, s, 1, selectionExecution)
			launcherExec(t, s, `UPDATE review_executions SET state='running',owner_token=$1`, selectionOwner)
			if name == "review-other-running-owner" {
				launcherExec(t, s, `UPDATE agent_runs SET runner_id='other'`)
			}
			if name == "other-machine" {
				launcherExec(t, s, `UPDATE agent_runs SET machine_id='other'`)
			}
			owner := "71990bd6-b087-449a-9be4-540b94275a03"
			if name == "same-owner" {
				owner = selectionOwner
			}
			before := selectionJob(t, s)
			require.NoError(t, s.ReviewRecover(owner))
			job := selectionJob(t, s)
			if name != "review-recovery-foreign-running" {
				require.True(t, pyjson.Equal(before, job))
				return
			}
			// Literals replace ReviewExecutions.recover_interrupted.
			require.Equal(t, "uncertain", job.Get("state"))
			require.Equal(t, "uncertain_writer", job.Get("outcome"))
			require.Equal(t, "service_interrupted_inspect_processes", job.Get("error_code"))
			require.Equal(t, "inspect_writer", job.Get("next_action"))
			require.NotNil(t, job.Get("completed_at"))
		})
	}
}
func TestReviewRetry(t *testing.T) {
	for _, name := range []string{"queued", "review-retry-exhausted", "review-retry-assignment-changed", "review-retry-input-changed", "review-retry-deadline-too-close", "execution-changed", "generation-changed"} {
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			seedReviewSelection(t, s, 1, selectionExecution)
			_, err := s.ReviewClaim(testRunID(t, s, "o/r", 1), selectionOwner)
			require.NoError(t, err)
			reason := ""
			switch name {
			case "review-retry-exhausted":
				launcherExec(t, s, `UPDATE review_executions SET attempt_count=2`)
				reason = "attempt_exhausted"
			case "review-retry-assignment-changed":
				launcherExec(t, s, `UPDATE agent_runs SET status='engineering'`)
				reason = "assignment_changed"
			case "generation-changed":
				launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata||'{"local_review_generation":2}'`)
				reason = "assignment_changed"
			case "review-retry-input-changed":
				launcherExec(t, s, `UPDATE review_executions SET request_sha256=repeat('f',64)`)
				reason = "input_changed"
			case "review-retry-deadline-too-close":
				launcherExec(t, s, `UPDATE review_executions SET deadline_at=now()+interval '1 second'`)
				reason = "deadline_too_close"
			case "execution-changed":
				launcherExec(t, s, `UPDATE review_executions SET owner_token='71990bd6-b087-449a-9be4-540b94275a03'`)
				reason = "execution_changed"
			}
			before := selectionJob(t, s)
			job, got, err := s.ReviewRetry(testRunID(t, s, "o/r", 1), selectionExecution, selectionOwner, "nonzero_exit", strings.Repeat("a", 40), strings.Repeat("b", 64))
			require.NoError(t, err)
			require.Equal(t, reason, got)
			after := selectionJob(t, s)
			require.Equal(t, before.Get("deadline_at"), after.Get("deadline_at"))
			require.Equal(t, before.Get("attempt_count"), after.Get("attempt_count"))
			if reason != "" {
				require.Nil(t, job)
				require.Equal(t, before.Get("state"), after.Get("state"))
				if name != "execution-changed" {
					require.Equal(t, reason, reviewObject(reviewObject(after.Get("events")).Get("retry_rejected")).Get("reason"))
				}
				return
			}
			require.Equal(t, "queued", job.State)
			require.Nil(t, job.OwnerToken)
			require.Equal(t, "retryable", *job.Outcome)
			require.Equal(t, "retry", *job.NextAction)
			// ReviewExecutions.schedule_retry uses a stored two-second backoff.
			at, err := job.RetryNotBefore.Time()
			require.NoError(t, err)
			var now time.Time
			require.NoError(t, s.conn.QueryRow(reviewContext, `SELECT now()`).Scan(&now))
			require.WithinDuration(t, now.Add(2*time.Second), at, 500*time.Millisecond)
			claim, err := s.ReviewClaim(testRunID(t, s, "o/r", 1), selectionOwner)
			require.NoError(t, err)
			require.Nil(t, claim)
			launcherExec(t, s, `UPDATE review_executions SET retry_not_before=now()-interval '1 second'`)
			claim, err = s.ReviewClaim(testRunID(t, s, "o/r", 1), selectionOwner)
			require.NoError(t, err)
			require.Equal(t, 2, claim.AttemptCount)
			require.Nil(t, claim.RetryNotBefore)
			require.Nil(t, claim.Outcome)
			require.Nil(t, claim.NextAction)
			require.Equal(t, before.Get("deadline_at"), string(claim.DeadlineAt))
		})
	}
}
func TestReviewRecoveryOutcomes(t *testing.T) {
	for _, tc := range []struct{ name, state, outcome, next, status string }{
		{"review-queue-deadline", "queued", "", "", "blocked"},
		{"review-recovery-pending-failed-verification_required", "failed", "verification_required", "verify", "blocked"},
		{"provider_sign_in_failed", "failed", "verification_required", "verify", "blocked"},
		{"review-recovery-pending-failed-human_attention", "failed", "human_attention", "human", "blocked"},
		{"review-recovery-pending-uncertain-uncertain_writer", "uncertain", "uncertain_writer", "inspect_writer", "blocked"},
		{"review-recovery-pending-completed-verification_required", "completed", "verification_required", "verify", "reviewing"},
		{"review-recovery-pending-obsolete-stale", "obsolete", "stale", "obsolete", "engineering"},
		{"retry-exhaustion-details", "failed", "human_attention", "human", "blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testStore(t)
			seedReviewSelection(t, s, 1, selectionExecution)
			if tc.state == "queued" {
				require.NoError(t, s.ReviewQueueExpired(selectionExecution))
			} else {
				launcherExec(t, s, `UPDATE review_executions SET state=$1,outcome=$2,next_action=$3,result_sha256=repeat('0',64)`, tc.state, tc.outcome, tc.next)
			}
			if tc.name == "retry-exhaustion-details" {
				launcherExec(t, s, `UPDATE review_executions SET events='{"retry_rejected":{"reason":"attempt_exhausted"},"failed_call":{"role":"review.standard.requirements","engine":"codex","model":"gpt-6.1-sol","effort":"low"}}'`)
			}
			if tc.name == "provider_sign_in_failed" {
				launcherExec(t, s, `UPDATE review_executions SET error_code='provider_sign_in_failed'`)
			}
			reason, err := s.ReviewBlockFailed(testRunID(t, s, "o/r", 1))
			require.NoError(t, err)
			require.NoError(t, s.ReviewContinue(testRunID(t, s, "o/r", 1)))
			run, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			require.Equal(t, tc.status, run.Get("status"))
			if tc.status == "blocked" {
				require.Equal(t, reason, run.Get("block_reason"))
				require.Contains(t, reason, "no automatic retry")
				require.Nil(t, run.Get("locked_by"))
				require.Nil(t, run.Get("lease_until"))
			} else {
				require.Empty(t, reason)
			}
			if tc.name == "retry-exhaustion-details" {
				require.Contains(t, reason, "bounded confirmed-dead retry allowance is exhausted")
				require.Contains(t, reason, "role=review.standard.requirements engine=codex model=gpt-6.1-sol effort=low")
			}
			if tc.name == "provider_sign_in_failed" {
				require.Contains(t, reason, "provider_sign_in_failed")
			}
			before := selectionJob(t, s)
			require.NoError(t, s.ReviewQueueExpired(selectionExecution))
			require.True(t, pyjson.Equal(before, selectionJob(t, s)))
			reason, err = s.ReviewBlockFailed(testRunID(t, s, "o/r", 1))
			require.NoError(t, err)
			require.Empty(t, reason)
		})
	}
}

func TestReviewOwnerFence(t *testing.T) {
	s, _ := testStore(t)
	seedReviewSelection(t, s, 1, selectionExecution)
	_, err := s.ReviewClaim(testRunID(t, s, "o/r", 1), selectionOwner)
	require.NoError(t, err)
	before := selectionJob(t, s)
	old := "71990bd6-b087-449a-9be4-540b94275a03"
	require.NoError(t, s.ReviewEvent(selectionExecution, old, "requirements_completed"))
	err = s.ReviewCallEvent(selectionExecution, old, "manager_policy_attempt_1", ReviewCall{Call: "manager"})
	require.EqualError(t, err, "review model event ownership changed")
	code, outcome, next := "nonzero_exit", "verification_required", "verify"
	job, err := s.ReviewTransition(selectionExecution, old, "running", "failed", ReviewTransition{Code: &code, Outcome: &outcome, Next: &next})
	require.NoError(t, err)
	require.Nil(t, job)
	require.True(t, pyjson.Equal(before, selectionJob(t, s)))

	completion := ReviewCall{SHA256: strings.Repeat("a", 64), CompletedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	require.NoError(t, s.ReviewCallEvent(selectionExecution, selectionOwner, "requirements_completed_attempt_1", completion))
	digest := strings.Repeat("c", 64)
	anchors := &ReviewArtifactHashes{Version: 1, Manager: digest, Lenses: map[string]string{"requirements": completion.SHA256}}
	completed, consume := "completed", "consume"
	job, err = s.ReviewTransition(selectionExecution, selectionOwner, "running", "publishing", ReviewTransition{SHA: &digest, Outcome: &completed, Next: &consume, Artifacts: anchors})
	require.NoError(t, err)
	require.Equal(t, anchors, job.Events.Artifacts)
	require.Equal(t, completion, job.Events.Calls["requirements_completed_attempt_1"])
}

func TestReviewAuditRowsAreExcludedFromDispatchAndRecovery(t *testing.T) {
	for _, tc := range []struct{ mode, backend string }{
		{"legacy_pm", "noninteractive"},
		{"legacy_pm", "tmux"},
		{"finite_steps", "tmux"},
	} {
		t.Run(tc.mode+"/"+tc.backend, func(t *testing.T) {
			s, _ := testStore(t)
			launcherExec(t, s, `INSERT INTO agent_runs
   (repository_full_name,github_issue_number,parent_branch,branch_name,status,runner_id,machine_id,worktree_basename,tmux_window,metadata)
   VALUES ('o/r',1,'main','feat/1','reviewing',$1,$2,'1','test',
     jsonb_build_object('orchestration_mode',$3::text,'review_backend',$4::text,
      'orchestration_generation',$5::text,'review_execution_id',$6::text,'local_review_generation',1))`,
				s.Identity.Runner, s.Identity.Machine, tc.mode, tc.backend, selectionOwner, selectionExecution)
			insertQueuedReview(t, s, 1, selectionExecution)
			run, err := s.ReviewRunSnapshot(testRunID(t, s, "o/r", 1))
			require.NoError(t, err)
			require.Equal(t, tc.backend, run.Metadata.Backend)
			rows, err := s.ReviewActive()
			require.NoError(t, err)
			require.Empty(t, rows)
			claimed, err := s.ReviewClaim(testRunID(t, s, "o/r", 1), selectionOwner)
			require.NoError(t, err)
			require.Nil(t, claimed)
			launcherExec(t, s, `UPDATE review_executions SET state='running',owner_token=$1,events='{"historical_event":{"text":"日本語","count":5}}'`, selectionOwner)
			before := selectionJob(t, s)
			require.NoError(t, s.ReviewRecover("71990bd6-b087-449a-9be4-540b94275a03"))
			require.True(t, pyjson.Equal(before, selectionJob(t, s)))

			// Preserve SQL field order, timestamps, nulls, and uninterpreted events in status.
			current, err := s.ReviewCurrent(testRunID(t, s, "o/r", 1))
			require.NoError(t, err)
			require.Equal(t, "running", current.State)
			expected, err := pyjson.Encode(before, pyjson.Unicode)
			require.NoError(t, err)
			raw, err := json.Marshal(current)
			require.NoError(t, err)
			status, err := pyjson.Decode(raw)
			require.NoError(t, err)
			statusObject := status.(*pyjson.Object)
			require.True(t, pyjson.Equal(1, statusObject.Get("local_review_budget_cycle")))
			require.True(t, pyjson.Equal(0, statusObject.Get("local_review_fix_rounds_used")))
			statusObject.Delete("local_review_budget_cycle")
			statusObject.Delete("local_review_fix_rounds_used")
			actual, err := pyjson.Encode(status, pyjson.Unicode)
			require.NoError(t, err)
			require.Equal(t, string(expected), string(actual))
		})
	}
}
