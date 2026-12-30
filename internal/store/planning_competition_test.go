package store

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestPlanningChallengerMigration(t *testing.T) {
	s, _ := testStore(t)
	version, dirty, err := s.Schema(t.Context())
	require.NoError(t, err)
	require.GreaterOrEqual(t, sushisoup.ExpectedSchemaVersion(), 38)
	require.Equal(t, sushisoup.ExpectedSchemaVersion(), version)
	require.False(t, dirty)
	var pgVersion int
	require.NoError(t, s.conn.QueryRow(t.Context(), "SELECT current_setting('server_version_num')::integer").Scan(&pgVersion))
	t.Logf("disposable PostgreSQL server_version_num=%d", pgVersion)
	migrate := func(direction string) error {
		raw, err := os.ReadFile("../../app/db/038_planning_challenger." + direction + ".sql")
		require.NoError(t, err)
		_, err = s.conn.Exec(t.Context(), string(raw))
		return err
	}
	require.NoError(t, migrate("down"))
	var before int
	require.NoError(t, s.conn.QueryRow(t.Context(), "SELECT count(*) FROM model_catalog").Scan(&before))
	require.NoError(t, migrate("up"))
	var catalog, overrides int
	require.NoError(t, s.conn.QueryRow(t.Context(), "SELECT (SELECT count(*) FROM model_catalog), (SELECT count(*) FROM model_role_settings)").Scan(&catalog, &overrides))
	require.Equal(t, before, catalog)
	require.Zero(t, overrides)
	for _, policy := range [][]string{
		{"codex", DefaultPMModel, "medium"}, {"claude", "claude-opus-5-5", "high"},
		{"opencode", "anthropic/fixture", "high"}, {"agy", "gemini-4-carbon", "high"}, {"sakana", "fugu-max", "high"},
	} {
		_, err := s.ModelSettings(t.Context(), "catalog-add", policy)
		require.NoError(t, err)
		_, err = s.ModelSettings(t.Context(), "set", append([]string{"pm.challenger"}, policy...))
		require.NoError(t, err)
		settings, err := modelOverrides(s.conn)
		require.NoError(t, err)
		require.Equal(t, []any{policy[0], policy[1], policy[2]}, settings.Get("pm.challenger"))
	}
	var violation *pgconn.PgError
	require.ErrorAs(t, migrate("down"), &violation)
	require.Equal(t, "model_role_settings_role_check", violation.ConstraintName)
	settings, err := modelOverrides(s.conn)
	require.NoError(t, err)
	require.Equal(t, []any{"sakana", "fugu-max", "high"}, settings.Get("pm.challenger"))
	_, err = s.ModelSettings(t.Context(), "reset", []string{"pm.challenger"})
	require.NoError(t, err)
	require.NoError(t, migrate("down"))
	_, err = s.conn.Exec(t.Context(), "INSERT INTO model_role_settings(role,engine,model,effort) VALUES ('pm.challenger','codex','gpt-6.1-sol','medium')")
	require.ErrorAs(t, err, &violation)
	require.Equal(t, "model_role_settings_role_check", violation.ConstraintName)
	require.NoError(t, migrate("up"))
	_, err = s.conn.Exec(t.Context(), "INSERT INTO model_role_settings(role,engine,model,effort) VALUES ('engineer','sakana','fugu-max','high')")
	require.ErrorAs(t, err, &violation)
	require.Equal(t, "model_role_settings_sakana_engineer_check", violation.ConstraintName)
}

func TestEnqueuePlanningChallengerSnapshot(t *testing.T) {
	for _, fixture := range []struct {
		name                string
		primary, challenger []string
		want                []string
	}{
		{name: "unset", want: []string{"claude", "claude-opus-5-5", "medium"}},
		{name: "exact match", challenger: []string{"codex", DefaultPMModel, "low"}},
		{name: "primary override only", primary: []string{"claude", "claude-opus-5-5", "high"}},
		{name: "effort only", challenger: []string{"codex", DefaultPMModel, "high"}},
		{name: "different engine", challenger: []string{"claude", "claude-opus-5-5", "high"}, want: []string{"claude", "claude-opus-5-5", "high"}},
		{name: "different model", challenger: []string{"codex", "fixture", "low"}, want: []string{"codex", "fixture", "low"}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := t.Context()
			if fixture.primary != nil {
				_, err := s.ModelSettings(ctx, "set", append([]string{"pm"}, fixture.primary...))
				require.NoError(t, err)
			}
			if fixture.challenger != nil {
				_, err := s.ModelSettings(ctx, "catalog-add", fixture.challenger)
				require.NoError(t, err)
				_, err = s.ModelSettings(ctx, "set", append([]string{"pm.challenger"}, fixture.challenger...))
				require.NoError(t, err)
			}
			run, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
			require.NoError(t, err)
			input := map[string]any{"issue_contract": "contract"}
			require.NoError(t, s.EnqueuePlanning(ctx, run, input))
			require.NotContains(t, input, "challenger_policy")
			step, err := s.PMClaim(selectionOwner)
			require.NoError(t, err)
			expected := map[string]any{"issue_contract": "contract"}
			if fixture.want != nil {
				expected["challenger_policy"] = fixture.want
			}
			raw, err := CanonicalBytes(expected)
			require.NoError(t, err)
			require.JSONEq(t, string(raw), string(step.Input))
			wantPrimary := fixture.primary
			if wantPrimary == nil {
				wantPrimary = []string{"codex", "gpt-6.1-sol", "low"}
			}
			require.Equal(t, wantPrimary, []string{step.Engine, step.Model, step.Effort})
			var hash string
			require.NoError(t, s.conn.QueryRow(ctx, "SELECT input_sha256 FROM pm_step_executions WHERE step_execution_id=$1", step.ID).Scan(&hash))
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(raw)), hash)
			switch fixture.name {
			case "unset":
				_, err = s.ModelSettings(ctx, "set", []string{"pm", "claude", "claude-opus-5-5", "medium"})
			case "exact match":
				_, err = s.ModelSettings(ctx, "reset", []string{"pm.challenger"})
			default:
				return
			}
			require.NoError(t, err)
			require.NoError(t, s.EnqueuePlanning(ctx, run, input))
			var count int
			require.NoError(t, s.conn.QueryRow(ctx, "SELECT count(*) FROM pm_step_executions WHERE agent_run_id=$1", run.ID).Scan(&count))
			require.Equal(t, 1, count)
			var reenqueuedID, reenqueuedHash string
			var reenqueuedInput []byte
			require.NoError(t, s.conn.QueryRow(ctx, "SELECT step_execution_id, input_sha256, input FROM pm_step_executions WHERE agent_run_id=$1", run.ID).Scan(&reenqueuedID, &reenqueuedHash, &reenqueuedInput))
			require.Equal(t, step.ID, reenqueuedID)
			require.JSONEq(t, string(step.Input), string(reenqueuedInput))
			require.Equal(t, hash, reenqueuedHash)
			require.NoError(t, s.PMFail(step.ID, selectionOwner, step.Generation, string(reviewprotocol.CodeDeadlineExceededBeforeStart), false))
			retried, err := s.PMRetryBeforeStart(step.ID)
			require.NoError(t, err)
			require.True(t, retried)
			retry, err := s.PMClaim(selectionOwner)
			require.NoError(t, err)
			require.Equal(t, step.Input, retry.Input)
			require.Equal(t, step.Policy(), retry.Policy())
			var retryHash string
			require.NoError(t, s.conn.QueryRow(ctx, "SELECT input_sha256 FROM pm_step_executions WHERE step_execution_id=$1", retry.ID).Scan(&retryHash))
			require.Equal(t, hash, retryHash)
		})
	}
}

func TestCompletePlanningCompetitionEvidence(t *testing.T) {
	for _, tc := range []struct {
		name             string
		corrected, retry bool
	}{
		{name: "first synthesis completes"},
		{name: "corrected synthesis completes", corrected: true},
		{name: "corrected synthesis completes on pre-start retry", corrected: true, retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testCompletePlanningCompetitionEvidence(t, tc.corrected, tc.retry)
		})
	}
}

func testCompletePlanningCompetitionEvidence(t *testing.T, corrected, retry bool) {
	s, _ := testStore(t)
	ctx := t.Context()
	_, err := s.ModelSettings(ctx, "set", []string{"pm.challenger", "claude", "claude-opus-5-5", "high"})
	require.NoError(t, err)
	run, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
	require.NoError(t, err)
	require.NoError(t, s.RecordIssueSnapshot(ctx, run, IssueSnapshot{Title: "Competition test", State: "OPEN"}))
	require.NoError(t, s.EnqueuePlanning(ctx, run, map[string]any{"issue_contract": "contract"}))
	step, err := s.PMClaim(selectionOwner)
	require.NoError(t, err)
	candidateAttempt := 1
	if retry {
		original := step
		require.NoError(t, s.PMFail(original.ID, selectionOwner, original.Generation, string(reviewprotocol.CodeDeadlineExceededBeforeStart), false))
		handled, err := s.PMRetryBeforeStart(original.ID)
		require.NoError(t, err)
		require.True(t, handled)
		step, err = s.PMClaim(selectionOwner)
		require.NoError(t, err)
		require.NotEqual(t, original.ID, step.ID)
		require.Equal(t, original.DedupeKey+":retry", step.DedupeKey)
		candidateAttempt = 2
	}
	require.NoError(t, s.PMRecordProcess(step.ID, selectionOwner, step.Generation, 123, 456))
	require.NoError(t, s.PMCheckPlanningOwnership(step.ID, selectionOwner, step.Generation))
	launcherExec(t, s, "UPDATE agent_runs SET status='blocked',block_reason='fixture' WHERE run_id=$1", run.ID)
	require.Error(t, s.PMCheckPlanningOwnership(step.ID, selectionOwner, step.Generation))
	otherGeneration, err := UUID()
	require.NoError(t, err)
	launcherExec(t, s, `UPDATE agent_runs SET status='claimed',block_reason=NULL,
		metadata=metadata||jsonb_build_object('orchestration_generation',$2::text) WHERE run_id=$1`, run.ID, otherGeneration)
	require.Error(t, s.PMCheckPlanningOwnership(step.ID, selectionOwner, step.Generation))
	launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata||jsonb_build_object('orchestration_generation',$2::text) WHERE run_id=$1`, run.ID, step.Generation)
	var pid, pgid int
	require.NoError(t, s.conn.QueryRow(ctx, "SELECT process_pid,process_group_id FROM pm_step_executions WHERE step_execution_id=$1", step.ID).Scan(&pid, &pgid))
	require.Equal(t, []int{123, 456}, []int{pid, pgid})
	candidate := func(summary, path string) *pyjson.Object {
		return pyjson.O("action", "handoff_engineer", "summary", summary, "minimal_approach", "Implement narrowly",
			"touched_paths", []any{path}, "unrequested_scope_to_avoid", []any{}, "proof_matrix", []any{}, "human_attention_reason", nil)
	}
	candidates := PlanningCandidates{Primary: candidate("Primary", "main.go"), Challenger: candidate("Challenger", "main_test.go")}
	result := pmExecuteResult()
	bad := "Proof Matrix:\n```json\n" + `[{"surface":"root route","required_behavioral_proof":"git grep -n challenger_policy -- internal/store/launcher.go => a matching line is printed","regression_anchor":"base vs worktree"}]` + "\n```"
	result.Set("instructions", bad)
	encode := func() json.RawMessage {
		raw, err := pyjson.Encode(result, pyjson.Unicode)
		require.NoError(t, err)
		return raw
	}
	_, err = s.PMCompletePlanning(step.ID, selectionOwner, step.Generation, encode(), candidates)
	require.ErrorContains(t, err, `only source inspection for surface "root route"`)
	result.Set("instructions", "Proof Matrix:\n```json\n"+`[{"surface":"root route","required_behavioral_proof":"http GET / => status is 200","regression_anchor":"base vs worktree"}]`+"\n```")
	requireMissingUsage := func() {
		t.Helper()
		_, err := s.PMCompletePlanning(step.ID, selectionOwner, step.Generation, encode(), candidates)
		require.ErrorContains(t, err, "requires completed candidate and synthesis usage records")
		require.Empty(t, readEvidence(t, s, "o/r", 1)[0]["planning_events"])
		var state string
		require.NoError(t, s.conn.QueryRow(ctx, "SELECT state FROM pm_step_executions WHERE step_execution_id=$1", step.ID).Scan(&state))
		require.Equal(t, "running", state)
	}
	recordUsage := func(call string, attempt int, outcome string) {
		t.Helper()
		engine, model, effort := "codex", DefaultPMModel, DefaultPMEffort
		if call == pmprotocol.PlanningChallenger {
			engine, model, effort = "claude", "claude-opus-5-5", "high"
		}
		require.NoError(t, s.RecordModelCallUsage(ModelCallUsage{
			Source: "pm", ExecutionID: step.ID, CallName: call, Attempt: attempt, Engine: engine, Model: model, Effort: effort,
			Outcome: outcome, ObservedAt: time.Now(),
		}))
	}
	requireMissingUsage()
	recordUsage(pmprotocol.PlanningPrimary, candidateAttempt, "completed")
	recordUsage(pmprotocol.PlanningChallenger, candidateAttempt, "completed")
	wantSynthesis := "1:completed"
	if corrected {
		recordUsage(pmprotocol.PlanningSynthesis, 2, "completed")
		requireMissingUsage()
		recordUsage(pmprotocol.PlanningSynthesis, 1, "failed")
		wantSynthesis = "1:failed,2:completed"
	} else {
		recordUsage(pmprotocol.PlanningSynthesis, 1, "completed")
	}
	completed, err := s.PMCompletePlanning(step.ID, selectionOwner, step.Generation, encode(), candidates)
	require.NoError(t, err)
	require.Equal(t, "completed", completed.State)
	var synthesisAttempts string
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT string_agg(attempt::text || ':' || outcome, ',' ORDER BY attempt)
		FROM model_call_usage WHERE source='pm' AND source_execution_id=$1 AND run_generation=$2 AND call_name=$3`,
		step.ID, step.Generation, pmprotocol.PlanningSynthesis).Scan(&synthesisAttempts))
	require.Equal(t, wantSynthesis, synthesisAttempts)
	_, err = s.PMCompletePlanning(step.ID, selectionOwner, step.Generation, encode(), candidates)
	require.Error(t, err)
	g := readEvidence(t, s, "o/r", 1)
	events := g[0]["planning_events"].([]any)
	require.Len(t, events, 1)
	event := events[0].(map[string]any)
	require.Equal(t, RunEventPlanningCompetition, event["kind"])
	require.Equal(t, "pm-step-service", event["actor"])
	require.Equal(t, map[string]any{
		"step_id": step.ID, "final_action": "handoff_engineer", "primary_summary": "Primary", "challenger_summary": "Challenger",
		"primary_policy": []any{"codex", DefaultPMModel, DefaultPMEffort}, "challenger_policy": []any{"claude", "claude-opus-5-5", "high"},
		"primary_touched_paths": []any{"main.go"}, "challenger_touched_paths": []any{"main_test.go"},
	}, event["payload"])
	launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata||jsonb_build_object('orchestration_generation',$1::text)`, otherGeneration)
	g = readEvidence(t, s, "o/r", 1)
	require.Len(t, g, 2)
	for _, generation := range g {
		if generation["run_generation"] == otherGeneration {
			require.Equal(t, []any{}, generation["planning_events"])
		}
	}
}
