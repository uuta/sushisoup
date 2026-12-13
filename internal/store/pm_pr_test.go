package store

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func seedPREffect(t *testing.T, s *Store) *pyjson.Object {
	t.Helper()
	seedCommandResult(t, s, "clean", "")
	launcherExec(t, s, `UPDATE pm_step_executions SET state='failed',effect_state='applied'`)
	input := pyjson.O("review_status", "clean", "source_review_status", "clean", "next_step", "open_pr", "head_sha", strings.Repeat("a", 40), "review_summary", "Review complete")
	_, err := s.applyCurrentResult("o/r", 1, selectionExecution, strings.Repeat("a", 40), func(tx *ReviewTx, run, _ *pyjson.Object) error {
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
	require.NoError(t, s.PMFinishTriage("o/r", 1, pyjson.Str(job.Get("step_execution_id")), "pr_preparation", fixtureProtocol(t, input)))
	job, err = s.pmClaim(selectionOwner)
	require.NoError(t, err)
	require.Equal(t, "pr_preparation", job.Get("step_kind"))
	id = pyjson.Str(job.Get("step_execution_id"))
	_, err = s.pmComplete(id, selectionOwner, generation, pyjson.O("action", "open_pr", "summary", "Ready", "instructions", nil, "title", "Fixture PR 日本語", "body", "Verified fixture body\n\nCloses #1", "human_attention_reason", nil))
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
				require.EqualError(t, err, "clean-review PR authorization changed")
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
