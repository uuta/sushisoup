package store

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func seedPRDescription(t *testing.T, s *Store) *PMStep {
	t.Helper()
	seedCommandResult(t, s, "clean", "")
	applyRound(t, s, selectionExecution, "open_pr", nil)
	finishReviewTriage(t, s, "pr_preparation")
	job, err := s.PMClaim(selectionOwner)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, "pr_preparation", job.Kind)
	require.NotEmpty(t, job.ReviewRequestSHA256)
	return job
}

func rejectPRDescription(t *testing.T, s *Store, job *PMStep, body, reason string) {
	t.Helper()
	require.NoError(t, s.PMRecordProcess(job.ID, selectionOwner, job.Generation, 123, 123))
	result := pyjson.O("action", "open_pr", "summary", "Ready", "title", "Fixture PR", "body", body, "instructions", nil, "human_attention_reason", nil)
	_, err := s.PMComplete(job.ID, selectionOwner, job.Generation, fixtureProtocol(t, result))
	require.EqualError(t, err, reason)
	require.NoError(t, s.PMRejectPRDescription(job.ID, selectionOwner, job.Generation, job.ReviewRequestSHA256, reason))
}

func TestPRDescriptionRetryAndResume(t *testing.T) {
	const missingLead = "open_pr requires a visible outcome lead before verification evidence"
	const looseEvidence = "open_pr verification evidence must be inside the drawer"
	for _, tc := range []struct {
		name                          string
		secondRejected, expiredResume bool
	}{
		{name: "retry succeeds"},
		{name: "resume after second rejection", secondRejected: true},
		{name: "resume start retry keeps feedback", secondRejected: true, expiredResume: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testStore(t)
			first := seedPRDescription(t, s)
			rejectPRDescription(t, s, first, "# Heading only", missingLead)
			handled, err := s.PMRetryBeforeStart(first.ID)
			require.NoError(t, err)
			require.True(t, handled)
			launcherExec(t, s, `INSERT INTO model_role_settings(role,engine,model,effort) VALUES ('pm','claude','claude-opus-5-5','high')`)
			job, err := s.PMClaim(selectionOwner)
			require.NoError(t, err)
			require.NotNil(t, job)
			require.NotEqual(t, first.ID, job.ID)
			require.Equal(t, first.DedupeKey+":retry", job.DedupeKey)
			require.Equal(t, missingLead, job.RetryReason)
			require.Equal(t, first.ReviewRequestSHA256, job.RetryRequestSHA256)
			require.Equal(t, first.Policy(), job.Policy())
			require.JSONEq(t, string(first.Input), string(job.Input))

			wantAttempts := 2
			if tc.secondRejected {
				rejectPRDescription(t, s, job, "The change works.\n\n## Tests\n\nPassed.", looseEvidence)
				handled, err = s.PMRetryBeforeStart(job.ID)
				require.NoError(t, err)
				require.True(t, handled)
				run, err := s.ReadPMRun("o/r", 1)
				require.NoError(t, err)
				require.Equal(t, "blocked", run.Status)
				require.Equal(t, prDescriptionBlock+looseEvidence, *run.BlockReason)
				queued, err := s.PMClaim(selectionOwner)
				require.NoError(t, err)
				require.Nil(t, queued)

				resumed, err := s.CommandResume("o/r", 1, false, "operator", "Correct the PR description")
				require.NoError(t, err)
				require.Equal(t, "reviewing", resumed.Status)
				job, err = s.PMClaim(selectionOwner)
				require.NoError(t, err)
				require.NotNil(t, job)
				require.Equal(t, job.ID, resumeAudit(t, resumed).Get("resumed_pr_preparation_step_id"))
				require.Equal(t, looseEvidence, job.RetryReason)
				wantAttempts++
				if tc.expiredResume {
					require.NoError(t, s.PMFail(job.ID, selectionOwner, job.Generation, "deadline_exceeded_before_start", false))
					handled, err = s.PMRetryBeforeStart(job.ID)
					require.NoError(t, err)
					require.True(t, handled)
					job, err = s.PMClaim(selectionOwner)
					require.NoError(t, err)
					require.NotNil(t, job)
					require.Equal(t, looseEvidence, job.RetryReason)
					require.Equal(t, first.ReviewRequestSHA256, job.RetryRequestSHA256)
					wantAttempts++
				}
			}
			require.Equal(t, "pr_preparation", job.Kind)
			require.Equal(t, first.SourceReviewID, job.SourceReviewID)
			require.Equal(t, first.Generation, job.Generation)
			require.Equal(t, first.Policy(), job.Policy())
			require.JSONEq(t, string(first.Input), string(job.Input))
			result := pyjson.O("action", "open_pr", "summary", "Ready", "title", "Fixture PR", "body", "The change works.", "instructions", nil, "human_attention_reason", nil)
			_, err = s.PMComplete(job.ID, selectionOwner, job.Generation, fixtureProtocol(t, result))
			require.NoError(t, err)
			effect, err := s.PMBeginEffect(job.ID)
			require.NoError(t, err)
			require.NotNil(t, effect)
			require.NoError(t, s.PMFinishPR(job.ID, 33))
			run, err := s.ReadPMRun("o/r", 1)
			require.NoError(t, err)
			require.Equal(t, "pr_open", run.Status)
			require.Equal(t, 33, *run.PRNumber)
			attempts, err := reviewAll(s.conn, `SELECT * FROM pm_step_executions WHERE step_kind='pr_preparation' ORDER BY enqueued_at`)
			require.NoError(t, err)
			require.Len(t, attempts, wantAttempts)
			require.Equal(t, missingLead, reviewObject(attempts[0].Get("result")).Get("rejection_reason"))
			require.Equal(t, "applied", attempts[0].Get("effect_state"))
			require.Equal(t, "completed", attempts[wantAttempts-1].Get("state"))
			require.Equal(t, 1, engineerCount(t, s, "review_executions"))
		})
	}
}

func TestPRDescriptionRetryFences(t *testing.T) {
	for _, tc := range []struct {
		name, update         string
		blocked, replacement bool
	}{
		{name: "head", update: `UPDATE review_executions SET head_sha=repeat('d',40)`, blocked: true},
		{name: "request", update: `UPDATE review_executions SET request_sha256=repeat('d',64)`, blocked: true},
		{name: "replacement", update: `UPDATE review_executions SET request_sha256=repeat('d',64)`, replacement: true},
		{name: "generation", update: `UPDATE agent_runs SET metadata=jsonb_set(metadata,'{orchestration_generation}',to_jsonb(gen_random_uuid()::text))`},
		{name: "uncertain writer", update: `UPDATE pm_step_executions SET effect_state='uncertain',effect_started_at=now(),effect_process_pid=123,effect_process_group_id=123 WHERE step_kind='pr_preparation'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testStore(t)
			job := seedPRDescription(t, s)
			rejectPRDescription(t, s, job, "# Heading", "open_pr requires a visible outcome lead before verification evidence")
			launcherExec(t, s, tc.update)
			var replacementID string
			if tc.replacement {
				var err error
				replacementID, err = copyPMStep(s.conn, job.ID, "replacement")
				require.NoError(t, err)
			}
			handled, err := s.PMRetryBeforeStart(job.ID)
			require.NoError(t, err)
			require.True(t, handled)
			next, err := s.PMClaim(selectionOwner)
			require.NoError(t, err)
			if tc.replacement {
				require.NotNil(t, next)
				require.Equal(t, replacementID, next.ID)
			} else {
				require.Nil(t, next)
			}
			run, err := s.ReadPMRun("o/r", 1)
			require.NoError(t, err)
			if !tc.blocked {
				require.Equal(t, "reviewing", run.Status)
				return
			}
			require.Equal(t, "blocked", run.Status)
			require.Equal(t, prDescriptionFenceBlock, *run.BlockReason)
			resumed, err := s.CommandResume("o/r", 1, false, "operator", "Review coordinates were investigated")
			require.NoError(t, err)
			require.Equal(t, "ready", resumed.Status)
		})
	}
}
