package store

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func seedPMRetry(t *testing.T, s *Store, kind, code string) {
	t.Helper()
	seedCommandResult(t, s, "clean", "")
	launcherExec(t, s, `UPDATE pm_step_executions SET state='failed',effect_state='applied'`)
	if kind == "fix_handoff" || kind == "pr_preparation" || kind == "review_selection" {
		launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,source_review_execution_id,dedupe_key,input_sha256,input,state,deadline_at) SELECT 'c651f8de-61ba-46bc-bd4b-cf9ded865c90',run_id,(metadata->>'orchestration_generation')::uuid,'triage',$1,'parent',repeat('a',64),'{}','failed',now() FROM agent_runs`, selectionExecution)
		launcherExec(t, s, `UPDATE pm_step_executions SET effect_state='applied'`)
	}
	launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,source_review_execution_id,parent_step_execution_id,dedupe_key,input_sha256,input,state,error_code,deadline_at,engine,model,effort)
 SELECT $1::uuid,run_id,(metadata->>'orchestration_generation')::uuid,$2,
 CASE WHEN $2 <> 'planning' THEN $3::uuid END,
 CASE WHEN $2 IN ('fix_handoff','pr_preparation') THEN 'c651f8de-61ba-46bc-bd4b-cf9ded865c90'::uuid WHEN $2='review_selection' THEN 'c651f8de-61ba-46bc-bd4b-cf9ded865c90'::uuid END,
 'original',repeat('b',64),'{"contract":"preserve","base_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}','failed',$4,now()-interval '1 second','codex','recorded-model','medium' FROM agent_runs`, pmTestID, kind, selectionExecution, code)
}
func retryStep(t *testing.T, s *Store) *pyjson.Object {
	t.Helper()
	row, err := reviewOne(s.conn, `SELECT * FROM pm_step_executions WHERE dedupe_key='original:retry'`)
	require.NoError(t, err)
	require.NotNil(t, row)
	return row
}
func TestPMRetryBeforeStart(t *testing.T) {
	for _, kind := range []string{"planning", "triage", "fix_handoff", "pr_preparation"} {
		for _, code := range []string{"queue_deadline_exceeded", "service_shutdown_before_start", "deadline_exceeded_before_start"} {
			t.Run(kind+"/"+code, func(t *testing.T) {
				s, _ := testStore(t)
				seedPMRetry(t, s, kind, code)
				// Change the live PM override after failure. Recorded settings must win.
				launcherExec(t, s, `INSERT INTO model_role_settings(role,engine,model,effort) VALUES ('pm','claude','claude-opus-5-5','high')`)
				before := pmTestStep(t, s)
				run, err := s.reviewRun("o/r", 1)
				require.NoError(t, err)
				start := time.Now()
				handled, err := s.PMRetryBeforeStart(pmTestID)
				require.NoError(t, err)
				require.True(t, handled)
				retry := retryStep(t, s)
				require.Equal(t, "queued", retry.Get("state"))
				require.Equal(t, "pending", retry.Get("effect_state"))
				require.Nil(t, retry.Get("process_pid"))
				for _, field := range []string{"agent_run_id", "run_generation", "step_kind", "input", "input_sha256", "parent_step_execution_id", "source_review_execution_id", "engine", "model", "effort"} {
					require.True(t, pyjson.Equal(before.Get(field), retry.Get(field)), field)
				}
				deadline, err := ReviewTime(retry.Get("deadline_at"))
				require.NoError(t, err)
				require.WithinDuration(t, start.Add(900*time.Second), deadline, 5*time.Second)
				original := pmTestStep(t, s)
				require.Equal(t, code, original.Get("error_code"))
				require.Equal(t, "failed", original.Get("state"))
				require.Equal(t, "applied", original.Get("effect_state"))
				require.NotNil(t, original.Get("effect_applied_at"))
				after, err := s.reviewRun("o/r", 1)
				require.NoError(t, err)
				require.True(t, pyjson.Equal(run, after))
				handled, err = s.PMRetryBeforeStart(pmTestID)
				require.NoError(t, err)
				require.True(t, handled)
				rows, err := reviewAll(s.conn, `SELECT * FROM pm_step_executions WHERE step_execution_id=$1 OR dedupe_key='original:retry'`, pmTestID)
				require.NoError(t, err)
				require.Len(t, rows, 2)
				// Even a preexisting retry identity is idempotent (ON CONFLICT).
				launcherExec(t, s, `UPDATE pm_step_executions SET effect_state='pending',effect_applied_at=NULL WHERE step_execution_id=$1`, pmTestID)
				handled, err = s.PMRetryBeforeStart(pmTestID)
				require.NoError(t, err)
				require.True(t, handled)
				require.True(t, pyjson.Equal(retry, retryStep(t, s)))
			})
		}
	}
}
func TestPMRetryNullPolicy(t *testing.T) {
	s, _ := testStore(t)
	seedPMRetry(t, s, "planning", "queue_deadline_exceeded")
	launcherExec(t, s, `UPDATE pm_step_executions SET engine=NULL,model=NULL,effort=NULL WHERE step_execution_id=$1`, pmTestID)
	launcherExec(t, s, `INSERT INTO model_role_settings(role,engine,model,effort) VALUES ('pm','claude','claude-opus-5-5','high')`)
	handled, err := s.PMRetryBeforeStart(pmTestID)
	require.NoError(t, err)
	require.True(t, handled)
	retry := retryStep(t, s)
	for _, key := range []string{"engine", "model", "effort"} {
		require.Nil(t, retry.Get(key), key)
	}
	job, err := s.EngineerStep(pyjson.Str(retry.Get("step_execution_id")))
	require.NoError(t, err)
	require.Equal(t, []string{"codex", "gpt-6.1-sol", "low"}, job.Policy())
}
func TestPMRetryFences(t *testing.T) {
	for _, tc := range []struct {
		name, sql string
		handled   bool
	}{
		{"done", `UPDATE agent_runs SET status='done'`, true},
		{"cancelled", `UPDATE agent_runs SET status='cancelled'`, true},
		{"generation", `UPDATE agent_runs SET metadata=jsonb_set(metadata,'{orchestration_generation}',to_jsonb(gen_random_uuid()::text))`, true},
		{"runner", `UPDATE agent_runs SET runner_id='other'`, true},
		{"machine", `UPDATE agent_runs SET machine_id='other'`, true},
		{"process", `UPDATE pm_step_executions SET process_pid=123,process_group_id=123 WHERE step_execution_id='c651f8de-61ba-46bc-bd4b-cf9ded865c9f'`, false},
		{"effect", `UPDATE pm_step_executions SET effect_state='applied'`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testStore(t)
			seedPMRetry(t, s, "planning", "queue_deadline_exceeded")
			launcherExec(t, s, tc.sql)
			before := pmTestStep(t, s)
			run, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			n := engineerCount(t, s, "pm_step_executions")
			handled, err := s.PMRetryBeforeStart(pmTestID)
			require.NoError(t, err)
			require.Equal(t, tc.handled, handled)
			require.True(t, pyjson.Equal(before, pmTestStep(t, s)))
			after, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			require.True(t, pyjson.Equal(run, after))
			require.Equal(t, n, engineerCount(t, s, "pm_step_executions"))
		})
	}
}
func TestPMRetryExcludedFailures(t *testing.T) {
	for _, code := range []string{"queue_deadline_exceeded", "service_shutdown_before_start", "deadline_exceeded_before_start", "service_restarted_with_unconfirmed_writer", "deadline_exceeded", "pr_create_failed"} {
		for _, kind := range []string{"planning", "review_selection"} {
			if kind == "planning" && strings.Contains(code, "before_start") || kind == "planning" && code == "queue_deadline_exceeded" {
				continue
			}
			t.Run(kind+"/"+code, func(t *testing.T) {
				s, _ := testStore(t)
				seedPMRetry(t, s, kind, code)
				handled, err := s.PMRetryBeforeStart(pmTestID)
				require.NoError(t, err)
				require.False(t, handled)
				blocked, err := s.pmBlock(pmTestID, "Inspect "+code, code, true, nil)
				require.NoError(t, err)
				require.True(t, blocked)
				run, err := s.reviewRun("o/r", 1)
				require.NoError(t, err)
				require.Equal(t, "blocked", run.Get("status"))
				rows, err := reviewAll(s.conn, `SELECT * FROM pm_step_executions WHERE dedupe_key LIKE '%:retry'`)
				require.NoError(t, err)
				require.Empty(t, rows)
			})
		}
	}
}
func TestPMRetrySecondFailure(t *testing.T) {
	s, _ := testStore(t)
	seedPMRetry(t, s, "planning", "queue_deadline_exceeded")
	handled, err := s.PMRetryBeforeStart(pmTestID)
	require.NoError(t, err)
	require.True(t, handled)
	retry := retryStep(t, s)
	id := pyjson.Str(retry.Get("step_execution_id"))
	launcherExec(t, s, `UPDATE pm_step_executions SET state='failed',error_code='queue_deadline_exceeded' WHERE step_execution_id=$1`, id)
	handled, err = s.PMRetryBeforeStart(id)
	require.NoError(t, err)
	require.False(t, handled)
	blocked, err := s.pmBlock(id, "Automatic retry already made", "queue_deadline_exceeded", true, nil)
	require.NoError(t, err)
	require.True(t, blocked)
	require.Equal(t, "uncertain", retryStep(t, s).Get("effect_state"))
}

func TestPMRetryBacklog(t *testing.T) {
	s, _ := testStore(t)
	seedPMStep(t, s)
	launcherExec(t, s, `UPDATE pm_step_executions SET deadline_at=now()-interval '1 second'`)
	for _, key := range []string{"second", "third"} {
		launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input_sha256,input,state,deadline_at) SELECT gen_random_uuid(),agent_run_id,run_generation,step_kind,$1,input_sha256,input,'queued',deadline_at FROM pm_step_executions WHERE step_execution_id=$2`, key, pmTestID)
	}
	require.NoError(t, s.PMExpire())
	for remaining := 3; remaining > 0; remaining-- {
		failures, err := s.pmFailures(testRunID(t, s, "o/r", 1))
		require.NoError(t, err)
		require.Len(t, failures, remaining)
		handled, err := s.PMRetryBeforeStart(pyjson.Str(failures[0].Get("step_execution_id")))
		require.NoError(t, err)
		require.True(t, handled)
		require.NoError(t, s.PMExpire())
		run, err := s.reviewRun("o/r", 1)
		require.NoError(t, err)
		require.Equal(t, "claimed", run.Get("status"))
	}
	rows, err := reviewAll(s.conn, `SELECT * FROM pm_step_executions WHERE dedupe_key LIKE '%:retry' AND state='queued'`)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	failures, err := s.pmFailures(testRunID(t, s, "o/r", 1))
	require.NoError(t, err)
	require.Empty(t, failures)
}

func TestPMRetryTriageEnqueue(t *testing.T) {
	s, _ := testStore(t)
	seedCommandResult(t, s, "clean", "")
	launcherExec(t, s, `UPDATE pm_step_executions SET state='failed',effect_state='applied'`)
	input := pyjson.O("review_status", "clean", "source_review_status", "clean", "next_step", "open_pr", "head_sha", strings.Repeat("a", 40), "review_summary", "Review complete", "submission_evidence", pyjson.O("commands", []any{"passed"}), "candidate_submission_id", "candidate")
	hook := func(tx *ReviewTx, run, _ *pyjson.Object) error {
		return tx.PMEnqueueReviewTriage(fixturePMRow[PMRun](t, run), selectionExecution, fixtureProtocol(t, input))
	}
	_, err := s.applyCurrentResult(testRunID(t, s, "o/r", 1), selectionExecution, strings.Repeat("a", 40), hook)
	require.NoError(t, err)
	job, err := reviewOne(s.conn, `UPDATE pm_step_executions SET state='failed',error_code='queue_deadline_exceeded' WHERE step_kind='triage' RETURNING *`)
	require.NoError(t, err)
	id := pyjson.Str(job.Get("step_execution_id"))
	handled, err := s.PMRetryBeforeStart(id)
	require.NoError(t, err)
	require.True(t, handled)
	// Call the enqueue itself again through the evidence-aware InsertFiniteStep path.
	require.NoError(t, lockReviewRun(s, testRunID(t, s, "o/r", 1), reviewOne, func(tx *ReviewTx, run *pyjson.Object) error {
		return tx.PMEnqueueReviewTriage(fixturePMRow[PMRun](t, run), selectionExecution, fixtureProtocol(t, input))
	}))
	var n int
	require.NoError(t, s.conn.QueryRow(reviewContext, `SELECT count(*) FROM pm_step_executions WHERE step_kind='triage'`).Scan(&n))
	require.Equal(t, 2, n)
}

func TestPMRetryEngineerSubmission(t *testing.T) {
	for _, kind := range []string{"planning", "fix_handoff"} {
		t.Run(kind, func(t *testing.T) {
			s, _ := testStore(t)
			if kind == "fix_handoff" {
				seedCommandResult(t, s, "fix_required", "")
			}
			a := seedEngineerSubmission(t, s, kind == "fix_handoff")
			if kind == "fix_handoff" {
				launcherExec(t, s, `UPDATE review_results SET applied_at=now(),next_step='fix'`)
				launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,source_review_execution_id,dedupe_key,input_sha256,input,state,result,result_sha256,completed_at,effect_state,deadline_at) SELECT '71990bd6-b087-449a-9be4-540b94275a20',agent_run_id,run_generation,'triage',$1::uuid,'triage',input_sha256,input,state,'{"action":"fix"}',result_sha256,completed_at,effect_state,deadline_at FROM pm_step_executions WHERE step_execution_id=$2`, selectionExecution, a.Step)
				launcherExec(t, s, `UPDATE pm_step_executions SET step_kind='fix_handoff',source_review_execution_id=$1,parent_step_execution_id='71990bd6-b087-449a-9be4-540b94275a20' WHERE step_execution_id=$2`, selectionExecution, a.Step)
			}
			launcherExec(t, s, `UPDATE pm_step_executions SET state='failed',error_code='service_shutdown_before_start',effect_state='pending',result=NULL,result_sha256=NULL WHERE step_execution_id=$1`, a.Step)
			handled, err := s.PMRetryBeforeStart(a.Step)
			require.NoError(t, err)
			require.True(t, handled)
			retry, err := reviewOne(s.conn, `SELECT * FROM pm_step_executions WHERE dedupe_key LIKE '%:retry'`)
			require.NoError(t, err)
			require.NotNil(t, retry)
			a.Step = pyjson.Str(retry.Get("step_execution_id"))
			status := "claimed"
			if kind == "fix_handoff" {
				status = "fixing"
			}
			launcherExec(t, s, `UPDATE agent_runs SET status=$1`, status)
			launcherExec(t, s, `UPDATE pm_step_executions SET state='completed',result='{"action":"handoff_engineer"}',result_sha256=repeat('0',64),completed_at=now(),effect_state='applying' WHERE step_execution_id=$1`, a.Step)
			applied, err := s.PMFinishEngineer(a.Step, a.Generation, "")
			require.NoError(t, err)
			require.True(t, applied)
			_, created, err := s.submitEngineer(a, false)
			require.NoError(t, err)
			require.True(t, created)
		})
	}
}

func TestPMRetryRetirementRollback(t *testing.T) {
	s, _ := testStore(t)
	seedPMRetry(t, s, "planning", "queue_deadline_exceeded")
	before := pmTestStep(t, s)
	n := engineerCount(t, s, "pm_step_executions")
	launcherExec(t, s, `CREATE FUNCTION skip_retirement() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.effect_state='applied' THEN RETURN NULL; END IF; RETURN NEW; END $$; CREATE TRIGGER skip_retirement BEFORE UPDATE ON pm_step_executions FOR EACH ROW EXECUTE FUNCTION skip_retirement()`)
	_, err := s.PMRetryBeforeStart(pmTestID)
	require.EqualError(t, err, "PM retry failure retirement changed")
	require.Equal(t, n, engineerCount(t, s, "pm_step_executions"))
	require.True(t, pyjson.Equal(before, pmTestStep(t, s)))
}
