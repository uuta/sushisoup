package store

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func seedPRPreparation(t *testing.T, s *Store) *pyjson.Object {
	t.Helper()
	seedCommandResult(t, s, "clean", "")
	launcherExec(t, s, `UPDATE pm_step_executions SET state='failed',effect_state='applied'`)
	input := pyjson.O("review_status", "clean", "source_review_status", "clean", "next_step", "open_pr", "head_sha", strings.Repeat("a", 40), "review_summary", "Review complete")
	_, err := s.applyCurrentResult(testRunID(t, s, "o/r", 1), selectionExecution, strings.Repeat("a", 40), func(tx *ReviewTx, run, _ *pyjson.Object) error {
		return tx.PMEnqueueReviewTriage(fixturePMRow[PMRun](t, run), selectionExecution, fixtureProtocol(t, input))
	})
	require.NoError(t, err)
	job, err := s.pmClaim(selectionOwner)
	require.NoError(t, err)
	id, generation := pyjson.Str(job.Get("step_execution_id")), pyjson.Str(job.Get("run_generation"))
	_, err = s.pmComplete(id, selectionOwner, generation, pyjson.O("action", "prepare_pr", "summary", "Ready", "instructions", nil, "title", nil, "body", nil, "human_attention_reason", nil))
	require.NoError(t, err)
	job, err = s.pmBeginEffect(id)
	require.NoError(t, err)
	require.NoError(t, s.PMFinishTriage(testRunID(t, s, "o/r", 1), pyjson.Str(job.Get("step_execution_id")), "pr_preparation", fixtureProtocol(t, input)))
	job, err = s.pmClaim(selectionOwner)
	require.NoError(t, err)
	require.Equal(t, "pr_preparation", job.Get("step_kind"))
	return job
}

func seedPREffect(t *testing.T, s *Store) *pyjson.Object {
	t.Helper()
	job := seedPRPreparation(t, s)
	id, generation := pyjson.Str(job.Get("step_execution_id")), pyjson.Str(job.Get("run_generation"))
	_, err := s.pmComplete(id, selectionOwner, generation, pyjson.O("action", "open_pr", "summary", "Ready", "instructions", nil, "title", "Fixture PR 日本語", "body", "Verified fixture body\n\nCloses #1", "human_attention_reason", nil))
	require.NoError(t, err)
	job, err = s.pmBeginEffect(id)
	require.NoError(t, err)
	return job
}
func TestPMFinishPR(t *testing.T) {
	for _, name := range []string{"create", "existing", "stale-generation", "parent-unapplied", "parent-action", "review-not-clean", "review-unapplied", "already-open", "run-write-refused"} {
		t.Run("pm-pr-"+name, func(t *testing.T) {
			s, _ := testStore(t)
			job := seedPREffect(t, s)
			id := pyjson.Str(job.Get("step_execution_id"))
			switch name {
			case "stale-generation":
				launcherExec(t, s, `UPDATE pm_step_executions SET run_generation=gen_random_uuid() WHERE step_kind='pr_preparation'`)
			case "parent-unapplied":
				launcherExec(t, s, `UPDATE pm_step_executions SET effect_state='pending' WHERE step_kind='triage'`)
			case "parent-action":
				launcherExec(t, s, `UPDATE pm_step_executions SET result='{"action":"fix"}' WHERE step_kind='triage'`)
			case "review-not-clean":
				launcherExec(t, s, `UPDATE review_results SET status='fix_required'`)
			case "review-unapplied":
				launcherExec(t, s, `UPDATE review_results SET applied_at=NULL`)
			case "already-open":
				launcherExec(t, s, `UPDATE agent_runs SET pr_number=9`)
			case "run-write-refused":
				launcherExec(t, s, `CREATE FUNCTION refuse_pr_finish() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.status='pr_open' THEN RETURN NULL; END IF; RETURN NEW; END $$; CREATE TRIGGER refuse_pr_finish BEFORE UPDATE ON agent_runs FOR EACH ROW EXECUTE FUNCTION refuse_pr_finish()`)
			}
			err := s.PMFinishPR(id, 7)
			current, e := s.engineerStep(id)
			require.NoError(t, e)
			run, e := s.reviewRun("o/r", 1)
			require.NoError(t, e)
			if name != "create" && name != "existing" {
				require.EqualError(t, err, "review PR authorization changed")
				require.Equal(t, "applying", current.Get("effect_state"))
				require.Nil(t, current.Get("effect_applied_at"))
				require.NotEqual(t, "pr_open", run.Get("status"))
				return
			}
			// Literals replace app.pm_steps.finish_pr_effect's atomic step/run writes.
			require.NoError(t, err)
			require.Equal(t, "completed", current.Get("state"))
			require.Equal(t, "applied", current.Get("effect_state"))
			require.NotNil(t, current.Get("effect_applied_at"))
			require.Equal(t, "pr_open", run.Get("status"))
			require.True(t, pyjson.Equal(7, run.Get("pr_number")))
			require.Nil(t, run.Get("block_reason"))
			meta := reviewObject(run.Get("metadata"))
			require.Equal(t, selectionExecution, meta.Get("review_execution_consumed"))
			require.True(t, pyjson.Equal(pyjson.O("pr_number", 7), meta.Get("pr_open")))
			require.Error(t, s.PMFinishPR(id, 8))
			run, e = s.reviewRun("o/r", 1)
			require.NoError(t, e)
			require.True(t, pyjson.Equal(7, run.Get("pr_number")))
		})
	}
}
func TestPMPRBlock(t *testing.T) {
	for _, code := range []string{"pr_reviewed_head_missing", "pr_local_head_changed", "pr_local_head_verification_failed", "pr_discovery_failed", "pr_identity_ambiguous", "pr_coordinates_mismatch", "pr_branch_publication_failed", "pr_remote_head_verification_failed", "pr_remote_head_unavailable", "pr_remote_head_changed", "pr_writer_not_started", "effect_pr_writer_completion_unverified", "effect_pr_coordinates_mismatch", "effect_pr_create_failed", "effect_pr_create_deadline_exceeded", "effect_pr_created_identity_unverified"} {
		t.Run(code, func(t *testing.T) {
			s, _ := testStore(t)
			job := seedPREffect(t, s)
			id := pyjson.Str(job.Get("step_execution_id"))
			uncertain := strings.HasPrefix(code, "effect_")
			if uncertain {
				require.NoError(t, s.PMRecordEffectProcess(id, 123, 123, time.Now().Add(time.Minute)))
			}
			blocked, err := s.pmBlock(id, "Inspect PR", code, uncertain, nil)
			require.NoError(t, err)
			require.True(t, blocked)
			row, err := s.engineerStep(id)
			require.NoError(t, err)
			// app.pm_steps.block_effect_if_current: refusals are applied; writers stay uncertain.
			state := "applied"
			if uncertain {
				state = "uncertain"
			}
			require.Equal(t, "completed", row.Get("state"))
			require.Equal(t, state, row.Get("effect_state"))
			require.Equal(t, code, row.Get("error_code"))
			run, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			require.Equal(t, "blocked", run.Get("status"))
			require.Equal(t, "Inspect PR", run.Get("block_reason"))
			require.Nil(t, run.Get("pr_number"))
			require.Nil(t, run.Get("lease_until"))
		})
	}
}

func TestPMPRFormatRetry(t *testing.T) {
	for _, mode := range []string{"success", "resume", "head changed", "request changed", "generation changed", "uncertain", "request changed after queue", "pre-start retry"} {
		t.Run(mode, func(t *testing.T) {
			s, _ := testStore(t)
			first := fixturePMRow[PMStep](t, seedPRPreparation(t, s))
			require.NotEmpty(t, first.PRFormatRequest)
			reject := func(step *PMStep, reason string) {
				t.Helper()
				require.NoError(t, s.PMRecordProcess(step.ID, selectionOwner, step.Generation, 200, 200))
				require.NoError(t, s.PMRejectPRFormat(step.ID, selectionOwner, step.Generation, step.PRFormatRequest, reason))
			}
			retry := func(step *PMStep) bool {
				t.Helper()
				handled, err := s.PMRetryBeforeStart(step.ID)
				require.NoError(t, err)
				return handled
			}
			if mode == "pre-start retry" {
				require.NoError(t, s.PMFail(first.ID, selectionOwner, first.Generation, "deadline_exceeded_before_start", false))
				require.True(t, retry(first))
				preStartKey := first.DedupeKey
				var err error
				first, err = s.PMClaim(selectionOwner)
				require.NoError(t, err)
				require.Equal(t, preStartKey+":retry", first.DedupeKey)
			}
			const firstRule = "open_pr requires a visible outcome lead before verification evidence"
			const secondRule = "open_pr verification evidence must be inside the drawer"
			reject(first, firstRule)
			switch mode {
			case "head changed":
				launcherExec(t, s, `UPDATE review_executions SET head_sha=repeat('f',40)`)
			case "request changed":
				launcherExec(t, s, `UPDATE review_executions SET request_sha256=repeat('f',64)`)
			case "generation changed":
				launcherExec(t, s, `UPDATE agent_runs SET metadata=jsonb_set(metadata,'{orchestration_generation}',to_jsonb(gen_random_uuid()))`)
			case "uncertain":
				launcherExec(t, s, `UPDATE pm_step_executions SET state='uncertain' WHERE step_execution_id=$1`, first.ID)
			}
			handled := retry(first)
			if mode == "request changed after queue" {
				launcherExec(t, s, `UPDATE review_executions SET request_sha256=repeat('f',64)`)
			}
			second, err := s.PMClaim(selectionOwner)
			require.NoError(t, err)
			switch mode {
			case "generation changed", "uncertain":
				require.Equal(t, mode != "uncertain", handled)
				require.Nil(t, second)
				return
			case "head changed", "request changed":
				require.True(t, handled)
				require.Nil(t, second)
				run, e := s.ReadPMRun(testRunID(t, s, "o/r", 1))
				require.NoError(t, e)
				require.Equal(t, "blocked", run.Status)
				require.Contains(t, *run.BlockReason, firstRule)
				resumed, e := s.CommandResume(testRunID(t, s, "o/r", 1), false, "owner", "Reviewed the mismatch")
				require.NoError(t, e)
				require.Equal(t, "ready", resumed.Status)
				return
			}
			require.True(t, handled)
			require.NotNil(t, second)
			require.Equal(t, first.DedupeKey+":retry", second.DedupeKey)
			require.Equal(t, first.Input, second.Input)
			require.Equal(t, first.Policy(), second.Policy())
			require.Equal(t, first.SourceReviewID, second.SourceReviewID)
			if mode == "request changed after queue" {
				require.NotEqual(t, first.PRFormatRequest, second.PRFormatRequest)
				require.NoError(t, s.PMFail(second.ID, selectionOwner, second.Generation, "request_or_head_changed", false))
				require.True(t, retry(second))
				run, e := s.ReadPMRun(testRunID(t, s, "o/r", 1))
				require.NoError(t, e)
				require.Equal(t, "blocked", run.Status)
				require.Contains(t, *run.BlockReason, prFormatStaleSuffix)
				return
			}
			require.Equal(t, first.PRFormatRequest, second.PRFormatRequest)
			require.Contains(t, string(second.Result), firstRule)
			failed, err := s.EngineerStep(first.ID)
			require.NoError(t, err)
			require.Equal(t, "failed", failed.State)
			require.Equal(t, "applied", failed.EffectState)
			require.Contains(t, string(failed.Result), firstRule)
			if mode == "resume" {
				reject(second, secondRule)
				require.True(t, retry(second))
				run, e := s.ReadPMRun(testRunID(t, s, "o/r", 1))
				require.NoError(t, e)
				require.Equal(t, "blocked", run.Status)
				require.Contains(t, *run.BlockReason, secondRule)
				pending, e := s.PMClaim(selectionOwner)
				require.NoError(t, e)
				require.Nil(t, pending)
				resumed, e := s.CommandResume(testRunID(t, s, "o/r", 1), false, "owner", "Retry the PR wording")
				require.NoError(t, e)
				require.Equal(t, "reviewing", resumed.Status)
				second, e = s.PMClaim(selectionOwner)
				require.NoError(t, e)
				require.NotNil(t, second)
				require.Equal(t, first.Input, second.Input)
				require.Equal(t, first.SourceReviewID, second.SourceReviewID)
				require.Equal(t, first.Generation, second.Generation)
				require.Contains(t, string(second.Result), secondRule)
			}
			value := pyjson.O("action", "open_pr", "summary", "Ready", "instructions", nil, "title", "Fixture PR", "body", "Visible outcome", "human_attention_reason", nil)
			completed, err := s.PMComplete(second.ID, selectionOwner, second.Generation, fixtureProtocol(t, value))
			require.NoError(t, err)
			require.NotNil(t, completed)
			_, err = s.PMBeginEffect(second.ID)
			require.NoError(t, err)
			require.NoError(t, s.PMFinishPR(second.ID, 7))
			run, err := s.ReadPMRun(testRunID(t, s, "o/r", 1))
			require.NoError(t, err)
			require.Equal(t, "pr_open", run.Status)
		})
	}
}
