package store

import (
	"errors"
	"math"
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestReviewPublication(t *testing.T) {
	for _, state := range []string{"complete", "obsolete", "rollback", "hash-conflict", "invalid-metrics"} {
		t.Run(state, func(t *testing.T) {
			s, _ := testStore(t)
			seedReviewSelection(t, s, 1, selectionExecution)
			launcherExec(t, s, `UPDATE review_executions SET state='publishing',result_sha256=repeat('c',64),outcome='completed',next_action='consume'`)
			before := selectionJob(t, s)
			code := "late_failure"
			got, err := s.ReviewTransition(selectionExecution, selectionOwner, "running", "failed", ReviewTransition{Code: &code})
			require.NoError(t, err)
			require.Nil(t, got)
			require.True(t, pyjson.Equal(before, selectionJob(t, s)))
			finding := pyjson.O("id", "f1", "title", "日本語 defect", "description", "Failure", "location", "file:1", "severity", "high", "evidence", "Observed", "contract", "AC")
			candidate, err := reviewprotocol.FindingCandidateID(finding)
			require.NoError(t, err)
			doc := pyjson.O("status", "fix_required", "blocker_kind", nil, "summary", "Review complete", "unverifiable_external", []any{"Device test"}, "verification", []any{"Local test", "CI"}, "must_fix", []any{finding}, "optional", []any{}, "dispositions", []any{pyjson.O("candidate_id", candidate, "source_lenses", []any{"requirements"}, "disposition", "accepted_must_fix", "reason", "Violation", "result_finding_index", 0)})
			request := pyjson.O("lenses", []any{"requirements", "correctness", "security", "reuse", "resilience"}, "optional_lenses", pyjson.O(), "dropped_lenses", pyjson.O("concurrency", "No evidence"))
			decisions := pyjson.O("reuse", pyjson.O("launched", true, "reason", "Contract evidence"))
			metrics := pyjson.O("reviewed_diff_bytes", 42, "input_bytes_by_lens", pyjson.O("requirements", 10, "reuse", 20), "model_call_count", 5, "model_calls_by_stage", pyjson.O("floor", 3, "optional", 1, "manager", 1), "queue_wait_seconds", 0.25, "floor_runtime_seconds", 0.5, "optional_runtime_seconds", 0.75, "manager_runtime_seconds", 1.25, "total_runtime_seconds", 2.5)
			wantMetrics := map[string]any{"reviewed_diff_bytes": 42, "total_input_bytes": 30, "model_call_count": 5, "floor_model_calls": 3, "optional_model_calls": 1, "manager_model_calls": 1, "total_runtime_seconds": 2.5}
			var wantReuseBytes any = 20
			if state == "invalid-metrics" {
				decisions.Set("reuse", pyjson.O("launched", true, "reason", " \t\n "))
				decisions.Set("resilience", pyjson.O("launched", false, "reason", "bad\x00reason"))
				metrics.Set("reviewed_diff_bytes", -1)
				metrics.Set("model_call_count", int64(math.MaxInt32)+1)
				metrics.Set("model_calls_by_stage", pyjson.O("floor", -1, "optional", "bad", "manager", 1))
				metrics.Set("input_bytes_by_lens", pyjson.O("requirements", int64(math.MaxInt64)-10, "reuse", 20, "correctness", -1, "security", new(big.Int).Lsh(big.NewInt(1), 64)))
				metrics.Set("total_runtime_seconds", -2.5)
				wantMetrics = map[string]any{"reviewed_diff_bytes": 0, "total_input_bytes": int64(math.MaxInt64) - 10, "model_call_count": 0, "floor_model_calls": 0, "optional_model_calls": 0, "manager_model_calls": 1, "total_runtime_seconds": 0}
				wantReuseBytes = nil
			}
			candidates := []any{pyjson.O("candidate_id", candidate, "finding", finding)}
			sentinel := errors.New("rollback publication")
			err = s.ReviewLockedSnapshot(testRunID(t, s, "o/r", 1), func(tx *ReviewTx, run *ReviewRunSnapshot) error {
				job, err := tx.ExecutionForUpdate(selectionExecution)
				require.NoError(t, err)
				require.Equal(t, "publishing", job.State)
				absent, err := tx.ExecutionForUpdate("71990bd6-b087-449a-9be4-540b94275aff")
				require.NoError(t, err)
				require.Nil(t, absent)
				for range 2 {
					require.NoError(t, tx.PersistReviewResult(NewReviewPublication(job, doc, request, decisions, metrics, candidates)))
				}
				if state == "hash-conflict" {
					different := strings.Repeat("d", 64)
					job.ResultSHA256 = &different
					return tx.PersistReviewResult(NewReviewPublication(job, doc, request, decisions, metrics, candidates))
				}
				if state == "obsolete" {
					return tx.PublishObsolete(selectionExecution)
				}
				require.NoError(t, tx.PublishComplete(selectionExecution))
				if state == "rollback" {
					return sentinel
				}
				return nil
			})
			if state == "rollback" || state == "hash-conflict" {
				if state == "rollback" {
					require.ErrorIs(t, err, sentinel)
				} else {
					require.EqualError(t, err, "execution already has a different durable review result")
				}
				require.Equal(t, "publishing", selectionJob(t, s).Get("state"))
				var count int
				require.NoError(t, s.conn.QueryRow(reviewContext, `SELECT count(*) FROM review_results`).Scan(&count))
				require.Zero(t, count)
				return
			}
			require.NoError(t, err)
			job := selectionJob(t, s)
			require.NotNil(t, job.Get("completed_at"))
			if state != "obsolete" {
				require.Equal(t, "completed", job.Get("state"))
				require.NotNil(t, reviewObject(job.Get("events")).Get("result_published"))
			} else {
				require.Equal(t, "obsolete", job.Get("state"))
				require.Equal(t, "assignment_changed", job.Get("error_code"))
				require.Equal(t, "stale", job.Get("outcome"))
				require.Equal(t, "obsolete", job.Get("next_action"))
			}
			result, err := reviewOne(s.conn, `SELECT * FROM review_results WHERE execution_id=$1`, selectionExecution)
			require.NoError(t, err)
			// Literals replace ReviewExecutions._persist_result normalized SQL projections.
			for key, want := range map[string]any{"review_mode": "initial", "status": "fix_required", "summary": "Review complete", "result_sha256": strings.Repeat("c", 64)} {
				require.True(t, pyjson.Equal(want, result.Get(key)), "%s: %v", key, result.Get(key))
			}
			for key, want := range wantMetrics {
				require.True(t, pyjson.Equal(want, result.Get(key)), "%s: %v", key, result.Get(key))
			}
			require.True(t, pyjson.Equal([]any{"Device test"}, result.Get("unverifiable_external")))
			if state == "obsolete" {
				require.Equal(t, "stale", result.Get("next_step"))
				require.NotNil(t, result.Get("applied_at"))
			} else {
				require.Nil(t, result.Get("applied_at"))
			}
			lenses, err := reviewAll(s.conn, `SELECT lens,tier,launch_state,reason,input_bytes FROM review_result_lenses ORDER BY lens`)
			require.NoError(t, err)
			require.Len(t, lenses, 6)
			byName := map[string]*pyjson.Object{}
			for _, lens := range lenses {
				byName[lens.Get("lens").(string)] = lens
			}
			require.Equal(t, "floor", byName["requirements"].Get("tier"))
			require.Equal(t, "launched", byName["requirements"].Get("launch_state"))
			require.Equal(t, "launched", byName["reuse"].Get("launch_state"))
			if state == "invalid-metrics" {
				require.Equal(t, "launched: no valid reason recorded", byName["reuse"].Get("reason"))
			}
			require.True(t, pyjson.Equal(wantReuseBytes, byName["reuse"].Get("input_bytes")))
			require.Nil(t, byName["correctness"].Get("input_bytes"))
			require.Nil(t, byName["security"].Get("input_bytes"))
			require.Equal(t, "skipped: no launch decision", byName["resilience"].Get("reason"))
			require.Nil(t, byName["resilience"].Get("input_bytes"))
			require.Equal(t, "No evidence", byName["concurrency"].Get("reason"))
			verifications, err := reviewAll(s.conn, `SELECT verification FROM review_result_verifications ORDER BY ordinal`)
			require.NoError(t, err)
			require.Len(t, verifications, 2)
			require.Equal(t, "Local test", verifications[0].Get("verification"))
			require.Equal(t, "CI", verifications[1].Get("verification"))
			dispositions, err := reviewAll(s.conn, `SELECT * FROM review_finding_dispositions`)
			require.NoError(t, err)
			require.Len(t, dispositions, 1)
			hash, err := reviewprotocol.FindingSHA256(finding)
			require.NoError(t, err)
			require.Equal(t, hash, dispositions[0].Get("result_finding_sha256"))
			require.Equal(t, candidate, dispositions[0].Get("candidate_id"))
			require.Equal(t, "日本語 defect", dispositions[0].Get("title"))
			require.Equal(t, "日本語 defect", dispositions[0].Get("result_title"))
		})
	}
}

func TestReviewSelectedFences(t *testing.T) {
	s, _ := testStore(t)
	seedReviewSelection(t, s, 1, selectionExecution)
	const submission = "71990bd6-b087-449a-9be4-540b94275a10"
	const step = "71990bd6-b087-449a-9be4-540b94275a11"
	submissionID := submission
	selected, err := s.ReviewSelected(selectionExecution, &submissionID)
	require.NoError(t, err)
	require.Nil(t, selected)
	launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input_sha256,input,state,deadline_at) SELECT $1::uuid,run_id,(metadata->>'orchestration_generation')::uuid,'planning','selection-test',repeat('0',64),'{}','queued',now()+interval '1 hour' FROM agent_runs`, step)
	launcherExec(t, s, `INSERT INTO engineer_submissions(submission_id,agent_run_id,pm_step_execution_id,run_generation,base_sha,submitted_head_sha,result_kind,verification_evidence,payload_sha256) SELECT $1::uuid,run_id,$2::uuid,(metadata->>'orchestration_generation')::uuid,repeat('a',40),repeat('a',40),'candidate','{"commands":["fixture"],"outcomes":["passed"]}',repeat('0',64) FROM agent_runs`, submission, step)
	launcherExec(t, s, `INSERT INTO review_workflow_selections(selection_id,candidate_submission_id,agent_run_id,pm_step_execution_id,review_execution_id,dedupe_key,review_input,input_sha256,workflow_identifier,workflow_version,workflow_configuration,selected_at) SELECT '71990bd6-b087-449a-9be4-540b94275a12',$1::uuid,run_id,$2::uuid,$3::uuid,'selection-test','{}',repeat('b',64),'noninteractive','v1','{}',now() FROM agent_runs`, submission, step, selectionExecution)
	t.Run("review-selection-undispatched", func(t *testing.T) {
		selected, err = s.ReviewSelected(selectionExecution, &submissionID)
		require.NoError(t, err)
		require.Nil(t, selected)
	})
	launcherExec(t, s, `UPDATE review_workflow_selections SET dispatched_at=now()`)
	selected, err = s.ReviewSelected(selectionExecution, &submissionID)
	require.NoError(t, err)
	require.NotNil(t, selected)
	t.Run("review-selection-missing", func(t *testing.T) {
		submissionID = "71990bd6-b087-449a-9be4-540b94275a13"
		selected, err = s.ReviewSelected(selectionExecution, &submissionID)
		require.NoError(t, err)
		require.Nil(t, selected)
	})
}
