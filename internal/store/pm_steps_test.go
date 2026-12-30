package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

const pmTestID = "c651f8de-61ba-46bc-bd4b-cf9ded865c9f"

func seedPMStep(t *testing.T, s *Store) {
	t.Helper()
	seedCommandRun(t, s, 1)
	launcherExec(t, s, `UPDATE agent_runs SET status='claimed'`)
	launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input_sha256,input,state,deadline_at) SELECT $1::uuid,run_id,(metadata->>'orchestration_generation')::uuid,'planning','fixture',repeat('0',64),'{}','queued',now()+interval '1 hour' FROM agent_runs`, pmTestID)
}
func pmTestStep(t *testing.T, s *Store) *pyjson.Object {
	t.Helper()
	row, err := s.engineerStep(pmTestID)
	require.NoError(t, err)
	require.NotNil(t, row)
	return row
}
func TestPMAdvisoryLock(t *testing.T) {
	t.Run("pm-startup-advisory", func(t *testing.T) {
		s, raw := testStore(t)
		other, err := OpenWithLookup(context.Background(), func(k string) string {
			return map[string]string{"SUSHISOUP_DATABASE_URL": raw, "SUSHISOUP_RUNNER_ID": s.Identity.Runner, "SUSHISOUP_MACHINE_ID": s.Identity.Machine}[k]
		})
		require.NoError(t, err)
		defer other.Close()
		held, err := s.PMAdvisoryLock()
		require.NoError(t, err)
		require.True(t, held)
		held, err = other.PMAdvisoryLock()
		require.NoError(t, err)
		require.False(t, held)
		other.Identity.Machine = "other"
		held, err = other.PMAdvisoryLock()
		require.NoError(t, err)
		require.True(t, held)
	})
}
func TestPMClaim(t *testing.T) {
	t.Run("first-enqueued", func(t *testing.T) {
		s, _ := testStore(t)
		seedPMStep(t, s)
		const earlier = "c651f8de-61ba-46bc-bd4b-cf9ded865c90"
		launcherExec(t, s, `UPDATE pm_step_executions SET enqueued_at=now()-interval '1 minute'`)
		launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input_sha256,input,state,deadline_at,enqueued_at) SELECT $1::uuid,agent_run_id,run_generation,step_kind,'earlier',input_sha256,input,'queued',deadline_at,now()-interval '2 minutes' FROM pm_step_executions`, earlier)
		for _, id := range []string{earlier, pmTestID} {
			row, err := s.pmClaim(selectionOwner)
			require.NoError(t, err)
			require.NotNil(t, row)
			require.Equal(t, id, row.Get("step_execution_id"))
			require.Equal(t, "running", row.Get("state"))
		}
	})
	for _, name := range []string{"claim", "pm-pass-other-runner", "pm-pass-other-machine", "pm-pass-stale-generation", "expired-without-expiry-pass", "pm-pass-claim-skips-locked-run"} {
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			seedPMStep(t, s)
			switch name {
			case "pm-pass-other-runner":
				launcherExec(t, s, `UPDATE agent_runs SET runner_id='other'`)
			case "pm-pass-other-machine":
				launcherExec(t, s, `UPDATE agent_runs SET machine_id='other'`)
			case "expired-without-expiry-pass":
				launcherExec(t, s, `UPDATE pm_step_executions SET deadline_at=now()-interval '1 minute'`)
			case "pm-pass-stale-generation":
				launcherExec(t, s, `UPDATE pm_step_executions SET run_generation=gen_random_uuid()`)
			}
			if name == "pm-pass-claim-skips-locked-run" {
				tx, err := s.conn.Begin(reviewContext)
				require.NoError(t, err)
				defer tx.Rollback(reviewContext)
				_, err = tx.Exec(reviewContext, `SELECT run_id FROM agent_runs FOR UPDATE`)
				require.NoError(t, err)
				// A second connection to the same test-owned DB exercises SKIP LOCKED.
				conn, err := pgx.ConnectConfig(reviewContext, s.conn.Config())
				require.NoError(t, err)
				defer conn.Close(reviewContext)
				other := &Store{conn: conn, Identity: s.Identity}
				row, err := other.pmClaim(selectionOwner)
				require.NoError(t, err)
				require.Nil(t, row)
				require.Equal(t, "queued", pmTestStep(t, s).Get("state"))
				return
			}
			before := pmTestStep(t, s)
			row, err := s.pmClaim(selectionOwner)
			require.NoError(t, err)
			if name != "claim" {
				require.Nil(t, row)
				require.True(t, pyjson.Equal(before, pmTestStep(t, s)))
				runs, e := s.PMRuns()
				require.NoError(t, e)
				if name != "pm-pass-stale-generation" && name != "expired-without-expiry-pass" {
					require.Empty(t, runs)
				}
				return
			}
			require.Equal(t, "running", row.Get("state"))
			require.Equal(t, selectionOwner, row.Get("owner_token"))
			require.NotNil(t, row.Get("started_at"))
			again, err := s.pmClaim(selectionOwner)
			require.NoError(t, err)
			require.Nil(t, again)
		})
	}
}

func TestInsertFiniteStepSupersededGeneration(t *testing.T) {
	s, _ := testStore(t)
	seedPMStep(t, s)
	input := pyjson.O()
	hash, err := CommandHash(input)
	require.NoError(t, err)
	launcherExec(t, s, `UPDATE pm_step_executions SET input_sha256=$1,run_generation=gen_random_uuid()`, hash)
	before := pmTestStep(t, s)
	err = lockReviewRun(s, testRunID(t, s, "o/r", 1), reviewOne, func(tx *ReviewTx, run *pyjson.Object) error {
		_, err := tx.insertFiniteStep(pyjson.Str(run.Get("run_id")), pyjson.Str(reviewObject(run.Get("metadata")).Get("orchestration_generation")), "c651f8de-61ba-46bc-bd4b-cf9ded865c90", "planning", "fixture", input, hash, time.Now().Add(time.Hour), nil, nil)
		return err
	})
	require.EqualError(t, err, "PM step belongs to a superseded run generation")
	require.True(t, pyjson.Equal(before, pmTestStep(t, s)))
	require.Equal(t, 1, engineerCount(t, s, "pm_step_executions"))
}

func TestPMRecoveryAndExpiry(t *testing.T) {
	for _, name := range []string{"pm-pass-recover", "pm-pass-expire", "pm-pass-recover-other-runner"} {
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			seedPMStep(t, s)
			if name == "pm-pass-expire" {
				launcherExec(t, s, `UPDATE pm_step_executions SET deadline_at=now()-interval '1 second'`)
				require.NoError(t, s.PMExpire())
			} else {
				launcherExec(t, s, `UPDATE pm_step_executions SET state='running',owner_token=$1,process_pid=123,process_group_id=123`, selectionOwner)
				if name == "pm-pass-recover-other-runner" {
					launcherExec(t, s, `UPDATE agent_runs SET runner_id='other'`)
				}
				require.NoError(t, s.PMRecover())
			}
			row := pmTestStep(t, s)
			// Literals replace PmStepExecutions.recover_interrupted/expire_queued.
			if name == "pm-pass-recover-other-runner" {
				require.Equal(t, "running", row.Get("state"))
				require.Nil(t, row.Get("error_code"))
				return
			}
			state, code := "uncertain", "service_restarted_with_unconfirmed_writer"
			if name == "pm-pass-expire" {
				state, code = "failed", "queue_deadline_exceeded"
			}
			require.Equal(t, state, row.Get("state"))
			require.Equal(t, code, row.Get("error_code"))
			require.NotNil(t, row.Get("completed_at"))
			failures, err := s.pmFailures(testRunID(t, s, "o/r", 1))
			require.NoError(t, err)
			require.Len(t, failures, 1)
		})
	}
}
func TestPMBlockGeneration(t *testing.T) {
	t.Run("pm-pass-block-generation-changed", func(t *testing.T) {
		s, _ := testStore(t)
		seedPMStep(t, s)
		launcherExec(t, s, `UPDATE pm_step_executions SET state='completed',effect_state='pending',result='{}',result_sha256=repeat('a',64),completed_at=now(); UPDATE agent_runs SET metadata=jsonb_set(metadata,'{orchestration_generation}',to_jsonb(gen_random_uuid()::text))`)
		blocked, err := s.pmBlock(pmTestID, "inspect writer", "effect_RuntimeError", true, nil)
		require.NoError(t, err)
		require.False(t, blocked)
		row := pmTestStep(t, s)
		require.Equal(t, "uncertain", row.Get("effect_state"))
		require.Equal(t, "effect_RuntimeError", row.Get("error_code"))
		run, err := s.reviewRun("o/r", 1)
		require.NoError(t, err)
		require.Equal(t, "claimed", run.Get("status"))
		require.Nil(t, run.Get("block_reason"))
	})
}
func TestPMEffectAndHumanFinish(t *testing.T) {
	s, _ := testStore(t)
	reason := `The Issue explicitly reserves the choice between "Hello" and "Hi" for the owner and prohibits guessing.`
	seedPMStep(t, s)
	job, err := s.pmClaim(selectionOwner)
	require.NoError(t, err)
	result := pyjson.O("action", "human_attention", "summary", "Attention", "instructions", nil, "title", nil, "body", nil, "human_attention_reason", reason)
	_, err = s.pmComplete(pmTestID, selectionOwner, pyjson.Str(job.Get("run_generation")), result)
	require.NoError(t, err)
	effects, err := s.pmEffects(testRunID(t, s, "o/r", 1))
	require.NoError(t, err)
	require.Len(t, effects, 1)
	row, err := s.pmBeginEffect(pmTestID)
	require.NoError(t, err)
	require.Equal(t, "applying", row.Get("effect_state"))
	row, err = s.pmBeginEffect(pmTestID)
	require.NoError(t, err)
	require.Nil(t, row)
	require.NoError(t, s.PMFinishHuman(pmTestID, reason))
	require.Equal(t, "applied", pmTestStep(t, s).Get("effect_state"))
	run, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	require.Equal(t, "blocked", run.Get("status"))
	require.Equal(t, reason, run.Get("block_reason"))
	require.Nil(t, run.Get("lease_until"))
	require.Equal(t, "human_attention", run.Get("block_source"))
	events, err := s.BlockedMonitorEvents(context.Background(), []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, "human_attention", events[0].Source)
	require.Equal(t, reason, events[0].Reason)
	// Reset clears current provenance. History remains an immutable snapshot.
	_, err = s.conn.Exec(context.Background(), `UPDATE agent_runs SET status='ready',block_reason=NULL WHERE github_issue_number=1;
 UPDATE agent_runs SET status='blocked',block_reason='request timed out' WHERE github_issue_number=1`)
	require.NoError(t, err)
	events, err = s.BlockedMonitorEvents(context.Background(), []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.Equal(t, "human_attention", events[0].Source)
	require.Empty(t, events[1].Source)
	require.Equal(t, "request timed out", events[1].Reason)
}
func TestPMApplyHookTransaction(t *testing.T) {
	s, _ := testStore(t)
	seedCommandResult(t, s, "clean", "")
	sentinel := errors.New("triage insertion refused")
	calls := 0
	hook := func(tx *ReviewTx, run, applied *pyjson.Object) error {
		calls++
		require.NotNil(t, tx)
		require.Equal(t, "reviewing", run.Get("status"))
		require.Equal(t, selectionExecution, reviewObject(run.Get("metadata")).Get("review_execution_consumed"))
		require.Equal(t, "open_pr", applied.Get("next_step"))
		_, present := applied.Lookup("first_application")
		require.False(t, present)
		return sentinel
	}
	_, err := s.applyCurrentResult(testRunID(t, s, "o/r", 1), selectionExecution, strings.Repeat("a", 40), hook)
	require.ErrorIs(t, err, sentinel)
	require.Equal(t, 1, calls)
	for _, query := range []string{`SELECT applied_at IS NULL FROM review_results`, `SELECT consumed_at IS NULL FROM review_executions`, `SELECT NOT(metadata ? 'review_execution_consumed') FROM agent_runs`} {
		var untouched bool
		require.NoError(t, s.conn.QueryRow(reviewContext, query).Scan(&untouched))
		require.True(t, untouched)
	}
	success := func(tx *ReviewTx, run, applied *pyjson.Object) error { hook(tx, run, applied); return nil }
	for i := 0; i < 2; i++ {
		applied, err := s.applyCurrentResult(testRunID(t, s, "o/r", 1), selectionExecution, strings.Repeat("a", 40), success)
		require.NoError(t, err)
		require.Equal(t, i == 0, applied.Get("first_application"))
	}
	require.Equal(t, 3, calls)
	launcherExec(t, s, `UPDATE agent_runs SET status='fixing'`)
	stale, err := s.applyCurrentResult(testRunID(t, s, "o/r", 1), selectionExecution, strings.Repeat("a", 40), success)
	require.NoError(t, err)
	require.Equal(t, "stale", stale.Get("next_step"))
	require.Equal(t, 3, calls)
}

func TestPMExternalSection(t *testing.T) {
	s, _ := testStore(t)
	seedPMStep(t, s)
	launcherExec(t, s, `INSERT INTO review_executions(execution_id,agent_run_id,generation,head_sha,request_sha256,state,artifact_relative_path,deadline_at) SELECT $1::uuid,run_id,1,repeat('a',40),repeat('b',64),'queued','tmp/review-executions/'||$1::text,now()+interval '1 hour' FROM agent_runs`, selectionExecution)
	launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input_sha256,input,state,deadline_at) SELECT 'c651f8de-61ba-46bc-bd4b-cf9ded865c90',agent_run_id,run_generation,'planning','parent',input_sha256,input,'failed',deadline_at FROM pm_step_executions`)
	launcherExec(t, s, `UPDATE pm_step_executions SET step_kind='pr_preparation',source_review_execution_id=$1::uuid,parent_step_execution_id='c651f8de-61ba-46bc-bd4b-cf9ded865c90',input='{"unverifiable_external":["Supervisor-owned: verify deployment smoke results."]}' WHERE step_execution_id=$2::uuid`, selectionExecution, pmTestID)
	job, err := s.pmClaim(selectionOwner)
	require.NoError(t, err)
	result := pyjson.O("action", "open_pr", "summary", "Ready", "instructions", nil, "title", "PR", "body", "Closes #1", "human_attention_reason", nil)
	row, err := s.pmComplete(pmTestID, selectionOwner, pyjson.Str(job.Get("run_generation")), result)
	require.NoError(t, err)
	// Literal replaces pm_steps.validate_result's unverifiable_external projection.
	require.Equal(t, "Closes #1\n\nSupervisor/human verifies these items before merge.\n- Supervisor-owned: verify deployment smoke results.", reviewObject(row.Get("result")).Get("body"))
	require.Equal(t, "Closes #1", result.Get("body"))
}

func TestPMShutdownFailure(t *testing.T) {
	t.Run("pm-pass-stop-after-claim", func(t *testing.T) {
		s, _ := testStore(t)
		seedPMStep(t, s)
		job, err := s.pmClaim(selectionOwner)
		require.NoError(t, err)
		require.NotNil(t, job)
		require.Equal(t, "running", job.Get("state"))
		generation := pyjson.Str(job.Get("run_generation"))
		require.NoError(t, s.PMFail(pmTestID, selectionOwner, generation, "service_shutdown_before_start", false))

		// Literals replace PmStepExecutions.fail after shutdown following claim.
		row := pmTestStep(t, s)
		require.Equal(t, "failed", row.Get("state"))
		require.Equal(t, "pending", row.Get("effect_state"))
		require.Equal(t, "service_shutdown_before_start", row.Get("error_code"))
		require.NotNil(t, row.Get("completed_at"))
		failures, err := s.pmFailures(testRunID(t, s, "o/r", 1))
		require.NoError(t, err)
		require.Len(t, failures, 1)
		require.Equal(t, pmTestID, failures[0].Get("step_execution_id"))
		require.Equal(t, "service_shutdown_before_start", failures[0].Get("error_code"))

		// The next pass handles the persisted failure without reclaiming it.
		blocked, err := s.pmBlock(pyjson.Str(failures[0].Get("step_execution_id")), "inspect shutdown", pyjson.Str(failures[0].Get("error_code")), true, nil)
		require.NoError(t, err)
		require.True(t, blocked)
		row = pmTestStep(t, s)
		require.Equal(t, "failed", row.Get("state"))
		require.Equal(t, "uncertain", row.Get("effect_state"))
		require.Equal(t, "service_shutdown_before_start", row.Get("error_code"))
		run, err := s.reviewRun("o/r", 1)
		require.NoError(t, err)
		require.Equal(t, "blocked", run.Get("status"))
		require.Equal(t, "inspect shutdown", run.Get("block_reason"))
		failures, err = s.pmFailures(testRunID(t, s, "o/r", 1))
		require.NoError(t, err)
		require.Empty(t, failures)
		job, err = s.pmClaim(selectionOwner)
		require.NoError(t, err)
		require.Nil(t, job)
	})
}

func TestPMFailureBlock(t *testing.T) {
	t.Run("pm-pass-one-failure", func(t *testing.T) {
		s, _ := testStore(t)
		seedPMStep(t, s)
		launcherExec(t, s, `UPDATE pm_step_executions SET state='failed',error_code='fixture_failure'`)
		blocked, err := s.pmBlock(pmTestID, "inspect writer", "fixture_failure", true, nil)
		require.NoError(t, err)
		require.True(t, blocked)
		row := pmTestStep(t, s)
		require.Equal(t, "uncertain", row.Get("effect_state"))
		require.Equal(t, "fixture_failure", row.Get("error_code"))
		run, err := s.reviewRun("o/r", 1)
		require.NoError(t, err)
		require.Equal(t, "blocked", run.Get("status"))
		require.Equal(t, "inspect writer", run.Get("block_reason"))
		require.Nil(t, run.Get("locked_by"))
		require.Nil(t, run.Get("lease_until"))
		failures, err := s.pmFailures(testRunID(t, s, "o/r", 1))
		require.NoError(t, err)
		require.Empty(t, failures)
	})
}

func TestPMReviewTriage(t *testing.T) {
	for _, name := range []string{"first", "replay", "stale", "head-changed", "fix", "exhausted", "blocked", "invalid-result", "enqueue-rollback", "pre-evidence"} {
		t.Run("pm-review-"+name, func(t *testing.T) {
			s, _ := testStore(t)
			status, blocker, next, mapped := "clean", "", "open_pr", "clean"
			if name == "fix" || name == "exhausted" {
				status = "fix_required"
				next = "fix"
				mapped = "fix_required"
			}
			if name == "blocked" {
				status = "blocked"
				blocker = "product"
			}
			if name == "blocked" || name == "exhausted" {
				next = "blocked"
				mapped = "blocked"
			}
			seedCommandResult(t, s, status, blocker)
			launcherExec(t, s, `UPDATE pm_step_executions SET state='failed',effect_state='applied'`)
			if name == "exhausted" {
				launcherExec(t, s, `UPDATE agent_runs SET local_review_fix_rounds_used=5`)
			}
			if name == "stale" {
				launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata||'{"local_review_generation":2}'`)
			}
			if name == "invalid-result" {
				launcherExec(t, s, `UPDATE review_results SET status='fix_required'`)
			}
			if name == "enqueue-rollback" {
				launcherExec(t, s, `CREATE FUNCTION refuse_triage() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.step_kind='triage' THEN RAISE EXCEPTION 'fixture enqueue refused'; END IF; RETURN NEW; END $$; CREATE TRIGGER refuse_triage BEFORE INSERT ON pm_step_executions FOR EACH ROW EXECUTE FUNCTION refuse_triage()`)
			}
			input := pyjson.O("review_status", mapped, "source_review_status", status, "next_step", next, "head_sha", strings.Repeat("a", 40), "review_summary", "Review complete", "must_fix", []any{}, "verification", []any{"go test ./..."})
			hook := func(tx *ReviewTx, run, applied *pyjson.Object) error {
				return tx.PMEnqueueReviewTriage(fixturePMRow[PMRun](t, run), selectionExecution, fixtureProtocol(t, input))
			}
			head := strings.Repeat("a", 40)
			if name == "head-changed" {
				head = strings.Repeat("b", 40)
			}
			applied, err := s.applyCurrentResult(testRunID(t, s, "o/r", 1), selectionExecution, head, hook)
			if name == "enqueue-rollback" || name == "invalid-result" || name == "head-changed" {
				require.Error(t, err)
				var untouched bool
				require.NoError(t, s.conn.QueryRow(reviewContext, `SELECT applied_at IS NULL FROM review_results`).Scan(&untouched))
				require.True(t, untouched)
				require.Nil(t, selectionJob(t, s).Get("consumed_at"))
				run, e := s.reviewRun("o/r", 1)
				require.NoError(t, e)
				require.Equal(t, "reviewing", run.Get("status"))
				require.Nil(t, reviewObject(run.Get("metadata")).Get("review_execution_consumed"))
				var n int
				require.NoError(t, s.conn.QueryRow(reviewContext, `SELECT count(*) FROM pm_step_executions WHERE step_kind='triage'`).Scan(&n))
				require.Zero(t, n)
				return
			}
			require.NoError(t, err)
			if name == "stale" {
				require.Equal(t, "stale", applied.Get("next_step"))
				return
			}
			require.Equal(t, next, applied.Get("next_step"))
			job, err := reviewOne(s.conn, `SELECT * FROM pm_step_executions WHERE step_kind='triage'`)
			require.NoError(t, err)
			require.NotNil(t, job)
			require.True(t, pyjson.Equal(input, job.Get("input")))
			require.Equal(t, selectionExecution, job.Get("source_review_execution_id"))
			require.Equal(t, "review:"+selectionExecution, job.Get("dedupe_key"))
			// app.pm_steps.enqueue_review_triage_locked: old evidence-free input remains immutable.
			if name == "pre-evidence" {
				input.Set("candidate_submission_id", "candidate")
				input.Set("submission_evidence", pyjson.O("commands", []any{"passed"}))
			}
			again, err := s.applyCurrentResult(testRunID(t, s, "o/r", 1), selectionExecution, head, hook)
			require.NoError(t, err)
			require.Equal(t, false, again.Get("first_application"))
			var n int
			require.NoError(t, s.conn.QueryRow(reviewContext, `SELECT count(*) FROM pm_step_executions WHERE step_kind='triage'`).Scan(&n))
			require.Equal(t, 1, n)
			persisted, err := s.engineerStep(pyjson.Str(job.Get("step_execution_id")))
			require.NoError(t, err)
			require.True(t, pyjson.Equal(job.Get("input"), persisted.Get("input")))
			run, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			used := 0
			if name == "fix" {
				used = 1
			}
			if name == "exhausted" {
				used = 5
			}
			require.True(t, pyjson.Equal(used, run.Get("local_review_fix_rounds_used")))
		})
	}
}

func TestPMFinishTriage(t *testing.T) {
	for _, action := range []string{"fix", "prepare_pr"} {
		t.Run("pm-applying-triage-"+action, func(t *testing.T) {
			s, _ := testStore(t)
			status, next, child := "clean", "open_pr", "pr_preparation"
			if action == "fix" {
				status = "fix_required"
				next = "fix"
				child = "fix_handoff"
			}
			seedCommandResult(t, s, status, "")
			launcherExec(t, s, `UPDATE pm_step_executions SET state='failed',effect_state='applied'`)
			input := pyjson.O("review_status", status, "source_review_status", status, "next_step", next, "head_sha", strings.Repeat("a", 40), "review_summary", "Review complete")
			_, err := s.applyCurrentResult(testRunID(t, s, "o/r", 1), selectionExecution, strings.Repeat("a", 40), func(tx *ReviewTx, run, _ *pyjson.Object) error {
				return tx.PMEnqueueReviewTriage(fixturePMRow[PMRun](t, run), selectionExecution, fixtureProtocol(t, input))
			})
			require.NoError(t, err)
			job, err := s.pmClaim(selectionOwner)
			require.NoError(t, err)
			require.Equal(t, "triage", job.Get("step_kind"))
			result := pyjson.O("action", action, "summary", "Review complete", "instructions", nil, "title", nil, "body", nil, "human_attention_reason", nil)
			id := pyjson.Str(job.Get("step_execution_id"))
			job, err = s.pmComplete(id, selectionOwner, pyjson.Str(job.Get("run_generation")), result)
			require.NoError(t, err)
			job, err = s.pmBeginEffect(id)
			require.NoError(t, err)
			require.Equal(t, "applying", job.Get("effect_state"))
			shared := input.Copy()
			shared.Set("triage_summary", "Review complete")
			if action == "fix" {
				shared.Set("base_sha", strings.Repeat("a", 40))
			}
			require.NoError(t, s.PMFinishTriage(testRunID(t, s, "o/r", 1), pyjson.Str(job.Get("step_execution_id")), child, fixtureProtocol(t, shared)))
			parent, err := s.engineerStep(id)
			require.NoError(t, err)
			require.Equal(t, "applied", parent.Get("effect_state"))
			row, err := reviewOne(s.conn, `SELECT * FROM pm_step_executions WHERE step_kind=$1`, child)
			require.NoError(t, err)
			require.NotNil(t, row)
			// app.pm_steps.finish_triage_effect: atomic child coordinates and immutable shared input.
			require.Equal(t, "queued", row.Get("state"))
			require.Equal(t, id, row.Get("parent_step_execution_id"))
			require.Equal(t, selectionExecution, row.Get("source_review_execution_id"))
			require.Equal(t, job.Get("run_generation"), row.Get("run_generation"))
			require.True(t, pyjson.Equal(shared, row.Get("input")))
			claimed, err := s.pmClaim(selectionOwner)
			require.NoError(t, err)
			require.Equal(t, child, claimed.Get("step_kind"))
			require.Error(t, s.PMFinishTriage(testRunID(t, s, "o/r", 1), pyjson.Str(job.Get("step_execution_id")), child, fixtureProtocol(t, shared)))
			var n int
			require.NoError(t, s.conn.QueryRow(reviewContext, `SELECT count(*) FROM pm_step_executions WHERE step_kind=$1`, child).Scan(&n))
			require.Equal(t, 1, n)
		})
	}
}
