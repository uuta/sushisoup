package store

import (
	"crypto/sha256"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestPlanningChallengerMigration(t *testing.T) {
	s, _ := testStore(t)
	require.Equal(t, 38, sushisoup.ExpectedSchemaVersion())
	migrate := func(direction string) error {
		t.Helper()
		sql, err := os.ReadFile("../../app/db/038_planning_challenger." + direction + ".sql")
		require.NoError(t, err)
		_, err = s.conn.Exec(t.Context(), string(sql))
		if err != nil {
			// The migration's explicit transaction is aborted on constraint failure.
			_, rollbackErr := s.conn.Exec(t.Context(), "ROLLBACK")
			require.NoError(t, rollbackErr)
		}
		return err
	}
	before, err := s.ModelSettings(t.Context(), "show", nil)
	require.NoError(t, err)
	require.Nil(t, before.Roles[2].Override)
	require.NoError(t, migrate("down"))
	_, err = s.ModelSettings(t.Context(), "set", []string{"pm.challenger", "codex", DefaultPMModel, "high"})
	require.Error(t, err)
	require.NoError(t, migrate("up"))
	after, err := s.ModelSettings(t.Context(), "show", nil)
	require.NoError(t, err)
	require.Equal(t, before, after)

	for _, policy := range []ReviewModelPolicy{
		{"codex", DefaultPMModel, "high"}, {"claude", "claude-opus-5-5", "high"},
		{"opencode", "fixture/opencode", "high"}, {"agy", "fixture-agy", "default"}, {"sakana", "fixture-sakana", "xhigh"},
	} {
		require.NoError(t, s.SetVerifiedModel(t.Context(), "pm.challenger", policy.Engine, policy.Model, policy.Effort))
		snapshot, err := s.ModelSettings(t.Context(), "show", nil)
		require.NoError(t, err)
		require.Equal(t, ModelRoleSetting{Role: "pm.challenger", Default: ReviewModelPolicy{DefaultPMEngine, DefaultPMModel, DefaultPMEffort}, Override: &policy, Effective: policy}, snapshot.Roles[2])
	}
	var pg *pgconn.PgError
	require.ErrorAs(t, migrate("down"), &pg)
	require.Equal(t, "23514", pg.Code)
	require.Equal(t, "model_role_settings_role_check", pg.ConstraintName)
	snapshot, err := s.ModelSettings(t.Context(), "show", nil)
	require.NoError(t, err)
	require.Equal(t, &ReviewModelPolicy{"sakana", "fixture-sakana", "xhigh"}, snapshot.Roles[2].Override)
	_, err = s.ModelSettings(t.Context(), "reset", []string{"pm.challenger"})
	require.NoError(t, err)
	require.NoError(t, migrate("down"))
}

func TestEnqueuePlanningChallengerSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		engine, model, effort string
		distinct              bool
	}{
		{name: "default"},
		{"effort only", "codex", DefaultPMModel, "high", false},
		{"same engine different model", "codex", "fixture-model", "high", true},
		{"different engine", "claude", "claude-opus-5-5", "medium", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := t.Context()
			if tc.engine != "" {
				require.NoError(t, s.SetVerifiedModel(ctx, "pm.challenger", tc.engine, tc.model, tc.effort))
			}
			run, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
			require.NoError(t, err)
			input := map[string]any{"issue_contract": "fixture contract", "base_sha": "base"}
			require.NoError(t, s.EnqueuePlanning(ctx, run, input))
			require.NotContains(t, input, "challenger_policy")
			job, err := s.PMClaim(selectionOwner)
			require.NoError(t, err)
			want := map[string]any{"issue_contract": "fixture contract", "base_sha": "base"}
			if tc.distinct {
				want["challenger_policy"] = []any{tc.engine, tc.model, tc.effort}
			}
			raw, err := CanonicalBytes(want)
			require.NoError(t, err)
			require.JSONEq(t, string(raw), string(job.Input))
			readHash := func(id string) string {
				t.Helper()
				var hash string
				require.NoError(t, s.conn.QueryRow(ctx, "SELECT input_sha256 FROM pm_step_executions WHERE step_execution_id=$1", id).Scan(&hash))
				return hash
			}
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(raw)), readHash(job.ID))

			require.NoError(t, s.SetVerifiedModel(ctx, "pm", "claude", "claude-opus-5-5", "high"))
			require.NoError(t, s.SetVerifiedModel(ctx, "pm.challenger", "opencode", "fixture/new", "high"))
			require.NoError(t, s.EnqueuePlanning(ctx, run, input))
			require.NoError(t, s.PMFail(job.ID, selectionOwner, job.Generation, string(reviewprotocol.CodeDeadlineExceededBeforeStart), false))
			retried, err := s.PMRetryBeforeStart(job.ID)
			require.NoError(t, err)
			require.True(t, retried)
			retry, err := s.PMClaim(selectionOwner)
			require.NoError(t, err)
			require.Equal(t, job.Input, retry.Input)
			require.Equal(t, readHash(job.ID), readHash(retry.ID))
			require.Equal(t, job.Policy(), retry.Policy())
		})
	}
}

func TestEnqueuePlanningWithoutChallengerUsesCustomPrimary(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	primary := []string{"opencode", "fixture/custom", "high"}
	require.NoError(t, s.SetVerifiedModel(ctx, "pm", primary[0], primary[1], primary[2]))
	for issue := 1; issue <= 2; issue++ {
		if issue == 2 {
			require.NoError(t, s.SetVerifiedModel(ctx, "pm.challenger", "claude", "claude-opus-5-5", "medium"))
			_, err := s.ModelSettings(ctx, "reset", []string{"pm.challenger"})
			require.NoError(t, err)
		}
		run, err := s.AcquireClaim(ctx, launcherClaim(t, s, issue))
		require.NoError(t, err)
		require.NoError(t, s.EnqueuePlanning(ctx, run, map[string]any{"issue_contract": "fixture"}))
		job, err := s.PMClaim(selectionOwner)
		require.NoError(t, err)
		require.Equal(t, primary, job.Policy())
		require.JSONEq(t, `{"issue_contract":"fixture"}`, string(job.Input))
	}
}

func TestPlanningOwnerFenceAfterReclaim(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	run, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
	require.NoError(t, err)
	require.NoError(t, s.EnqueuePlanning(ctx, run, map[string]any{"issue_contract": "fixture"}))
	job, err := s.PMClaim(selectionOwner)
	require.NoError(t, err)
	require.NoError(t, s.PMRecordProcess(job.ID, selectionOwner, job.Generation, 123, 456))
	require.NoError(t, s.PMCheckPlanningOwner(job.ID, selectionOwner, job.Generation))
	launcherExec(t, s, `UPDATE agent_runs SET status='blocked', block_reason='fixture'`)
	_, err = s.CommandResume(run.Repo, run.Issue, false, "owner", "verified fixture")
	require.NoError(t, err)
	reclaimed, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
	require.NoError(t, err)
	require.NotEqual(t, job.Generation, reclaimed.Generation())
	var failure *reviewprotocol.Error
	require.ErrorAs(t, s.PMCheckPlanningOwner(job.ID, selectionOwner, job.Generation), &failure)
	require.Equal(t, string(reviewprotocol.CodeExecutionOwnershipChanged), failure.Code)
	var pid, pgid int
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT process_pid,process_group_id FROM pm_step_executions WHERE step_execution_id=$1`, job.ID).Scan(&pid, &pgid))
	require.Equal(t, 123, pid)
	require.Equal(t, 456, pgid)
}

func TestPlanningCompetitionCompletionAndEvidence(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	run, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
	require.NoError(t, err)
	require.NoError(t, s.SetVerifiedModel(ctx, "pm.challenger", "claude", "claude-opus-5-5", "medium"))
	require.NoError(t, s.EnqueuePlanning(ctx, run, map[string]any{"issue_contract": "fixture"}))
	job, err := s.PMClaim(selectionOwner)
	require.NoError(t, err)
	launcherExec(t, s, `INSERT INTO work_records(producer,repository,issue_number,agent_run_id) SELECT 'sushisoup',repository_full_name,github_issue_number,run_id FROM agent_runs`)
	otherGeneration := "00000000-0000-4000-8000-000000000001"
	launcherExec(t, s, `INSERT INTO issue_snapshots(work_record_id,run_generation,payload_sha256,title,body,state,labels)
		SELECT id,$1,repeat('a',64),'Older issue','Previous contract','OPEN','[]'::jsonb FROM work_records`, otherGeneration)

	result := pmExecuteResult()
	audit := PlanningCompetition{"Primary plan", "Challenger plan", []any{"primary.go"}, []any{"challenger.go"}}
	raw, err := pyjson.Encode(result, pyjson.Unicode)
	require.NoError(t, err)
	_, err = s.PMCompletePlanning(job.ID, selectionOwner, job.Generation, raw, audit)
	require.ErrorContains(t, err, "Proof Matrix")
	result.Set("instructions", "Proof Matrix:\n- behavioral_test | handler | Confirm the route declaration exists in handler.go | route declaration is present | existing routes")
	raw, err = pyjson.Encode(result, pyjson.Unicode)
	require.NoError(t, err)
	_, err = s.PMCompletePlanning(job.ID, selectionOwner, job.Generation, raw, audit)
	require.ErrorContains(t, err, "named test or an HTTP or UI action")
	result.Set("instructions", "Implement the handler.\n\nProof Matrix:\n- behavioral_test | handler | test TestHandlerMissingInput | returns 400 | valid input still returns 200")
	raw, err = pyjson.Encode(result, pyjson.Unicode)
	require.NoError(t, err)
	_, err = s.PMComplete(job.ID, selectionOwner, job.Generation, raw)
	require.ErrorContains(t, err, "audit evidence")

	require.NoError(t, s.PMRecordProcess(job.ID, selectionOwner, job.Generation, 123, 123))
	for _, call := range []struct{ name, engine, model, effort string }{
		{"planning_primary", DefaultPMEngine, DefaultPMModel, DefaultPMEffort},
		{"planning_challenger", "claude", "claude-opus-5-5", "medium"},
		{"planning_synthesis", DefaultPMEngine, DefaultPMModel, DefaultPMEffort},
	} {
		if call.name == "planning_synthesis" {
			_, err := s.PMCompletePlanning(job.ID, selectionOwner, job.Generation, raw, audit)
			var failure *reviewprotocol.Error
			require.ErrorAs(t, err, &failure)
			require.Equal(t, string(reviewprotocol.CodePlanningUsageMissing), failure.Code)
		}
		require.NoError(t, s.RecordModelCallUsage(ModelCallUsage{
			Source: "pm", ExecutionID: job.ID, CallName: call.name, Attempt: 1, Engine: call.engine, Model: call.model,
			Effort: call.effort, Outcome: "completed", ObservedAt: time.Now(), Usage: reviewprocess.Usage{Output: 7},
		}))
	}
	// Reject the event insert and verify the step transition rolls back with it.
	launcherExec(t, s, `ALTER TABLE run_events ADD CONSTRAINT reject_competition CHECK (kind <> 'planning_competition')`)
	_, err = s.PMCompletePlanning(job.ID, selectionOwner, job.Generation, raw, audit)
	require.Error(t, err)
	launcherExec(t, s, `ALTER TABLE run_events DROP CONSTRAINT reject_competition`)
	completed, err := s.PMCompletePlanning(job.ID, selectionOwner, job.Generation, raw, audit)
	require.NoError(t, err)
	require.Equal(t, "completed", completed.State)
	replay, err := s.PMCompletePlanning(job.ID, selectionOwner, job.Generation, raw, audit)
	require.NoError(t, err)
	require.Nil(t, replay)

	var count int
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(DISTINCT call_name) FROM model_call_usage WHERE source='pm' AND source_execution_id=$1`, job.ID).Scan(&count))
	require.Equal(t, 3, count)
	var actor string
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT actor FROM run_events WHERE kind='planning_competition' AND generation=$1`, job.Generation).Scan(&actor))
	require.Equal(t, "pm-step-service", actor)
	generations := readEvidence(t, s, run.Repo, run.Issue)
	require.Len(t, generations, 2)
	for _, generation := range generations {
		events := generation["planning_events"].([]any)
		if generation["run_generation"] == otherGeneration {
			require.Empty(t, events)
			continue
		}
		require.Equal(t, job.Generation, generation["run_generation"])
		require.Len(t, events, 1)
		event := events[0].(map[string]any)
		require.Equal(t, "planning_competition", event["kind"])
		require.Equal(t, map[string]any{
			"step_id": job.ID, "primary_policy": []any{DefaultPMEngine, DefaultPMModel, DefaultPMEffort},
			"challenger_policy": []any{"claude", "claude-opus-5-5", "medium"},
			"primary_summary":   "Primary plan", "challenger_summary": "Challenger plan",
			"primary_touched_paths": []any{"primary.go"}, "challenger_touched_paths": []any{"challenger.go"},
			"final_action": "handoff_engineer",
		}, event["payload"])
	}
}
