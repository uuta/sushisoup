package store

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/reviewprocess"
)

func readEvidence(t *testing.T, s *Store, repo string, issue int) []map[string]any {
	t.Helper()
	raw, err := s.RunEvidence(context.Background(), testRunID(t, s, repo, issue))
	require.NoError(t, err)
	var v struct {
		Generations []map[string]any `json:"generations"`
	}
	require.NoError(t, json.Unmarshal(raw, &v))
	return v.Generations
}

func TestRunEvidenceAndUsage(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	a := seedEngineerSubmission(t, s, false)
	launcherExec(t, s, `UPDATE pm_step_executions SET input=input||jsonb_build_object('head_sha',$1::text)`, a.Head)
	require.Nil(t, readEvidence(t, s, "o/r", 1)[0]["submitted_head_sha"], "PM input is not an Engineer submission")
	r, err := s.ResolveRun(ctx, "", "o/r", 1)
	require.NoError(t, err)
	require.NoError(t, s.RecordIssueSnapshot(ctx, r, IssueSnapshot{Title: "Captured contract", Body: "Original", State: "OPEN"}))
	launcherExec(t, s, `INSERT INTO engineer_submissions(submission_id,agent_run_id,pm_step_execution_id,run_generation,base_sha,submitted_head_sha,result_kind,verification_evidence,payload_sha256)
 SELECT $1::uuid,run_id,$2::uuid,$3::uuid,$4,$5,'candidate','{"commands":["fixture"],"outcomes":["passed"]}',repeat('a',64) FROM agent_runs`, a.IDs[0], a.Step, a.Generation, a.Base, a.Head)
	launcherExec(t, s, `INSERT INTO review_executions(execution_id,agent_run_id,generation,head_sha,request_sha256,state,artifact_relative_path,deadline_at,candidate_submission_id,events)
 SELECT $1::uuid,run_id,1,$2,repeat('c',64),'queued','tmp/review-executions/'||$1::text,now()+interval '1 hour',$3::uuid,
 '{"requirements_policy_attempt_1":{"call":"requirements","attempt":1,"engine":"claude","model":"observed-model","effort":"high"}}' FROM agent_runs`, a.IDs[3], a.Head, a.IDs[0])
	launcherExec(t, s, `INSERT INTO review_results(execution_id,review_mode,status,summary,result_sha256,reviewed_diff_bytes,total_input_bytes,model_call_count,floor_model_calls,optional_model_calls,manager_model_calls,queue_wait_seconds,floor_runtime_seconds,optional_runtime_seconds,manager_runtime_seconds,total_runtime_seconds)
 VALUES ($1,'initial','clean','Reviewed',repeat('d',64),0,0,1,1,0,0,0,0,0,0,0)`, a.IDs[3])
	launcherExec(t, s, `INSERT INTO review_finding_dispositions(execution_id,candidate_id,source_lenses,disposition,reason,title)
 VALUES ($1,'sha256:'||repeat('e',64),ARRAY['requirements'],'rejected','Already covered','A finding')`, a.IDs[3])
	launcherExec(t, s, `INSERT INTO review_comments(agent_run_id,github_comment_id,body_hash,pr_number,source,watcher_verdict,initial_watcher_verdict,pm_decision,verification_summary,verification_refs)
 SELECT run_id,42,'hash',5,'top_level','valid_optional','valid_optional','valid_must_fix','Checked finding','["file:1"]' FROM agent_runs`)
	var work string
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT id::text FROM work_records`).Scan(&work))
	// The PR gained a commit after Engineer submission. A stored head alone
	// must not be reported as merged until the merge record exists.
	mergedHead := "e271fc3000000000000000000000000000000000"
	launcherExec(t, s, `UPDATE work_records SET head_sha=$1 WHERE id=$2`, mergedHead, work)
	beforeMerge := readEvidence(t, s, "o/r", 1)[0]
	require.Equal(t, a.Head, beforeMerge["submitted_head_sha"])
	require.Contains(t, beforeMerge, "merged_head_sha")
	require.Nil(t, beforeMerge["merged_head_sha"])
	merged := time.Now().Add(-time.Hour)
	launcherExec(t, s, `INSERT INTO merge_records(work_record_id,merged_at,merge_commit_sha,landing_shas,merge_method,base_branch,observed_at,escape_window_days,window_ends_at) VALUES ($1,$2,repeat('f',40),ARRAY[repeat('f',40)],'squash','main',$2,7,$3)`, work, merged, merged.Add(7*24*time.Hour))
	// Both attempts count and an idempotent repeat cannot double bill.
	reasoning := int64(12)
	for attempt := 1; attempt <= 2; attempt++ {
		outcome := "failed"
		if attempt == 2 {
			outcome = "completed"
		}
		u := ModelCallUsage{Source: "review", ExecutionID: a.IDs[3], CallName: "requirements", Attempt: attempt, Engine: "codex", Model: "model-c", Effort: "low", Outcome: outcome, ObservedAt: time.Now(), Usage: reviewprocess.Usage{InputFresh: 40, CacheRead: 80, CacheWrite: 7, Output: 30, Reasoning: &reasoning}}
		require.NoError(t, s.RecordModelCallUsage(u))
		require.NoError(t, s.RecordModelCallUsage(u))
	}
	require.NoError(t, s.RecordModelCallUsage(ModelCallUsage{Source: "pm", ExecutionID: a.Step, CallName: "planning", Attempt: 1, Engine: "claude", Model: "model-a", Effort: "high", Outcome: "completed", ObservedAt: time.Now(), Usage: reviewprocess.Usage{InputFresh: 10, CacheRead: 20, CacheWrite: 3, Output: 4}}))
	var count int
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM model_call_usage`).Scan(&count))
	require.Equal(t, 3, count)
	g := readEvidence(t, s, "o/r", 1)
	require.Len(t, g, 1)
	v := g[0]
	require.Equal(t, "Captured contract", v["issue_snapshot"].(map[string]any)["title"])
	require.Len(t, v["issue_snapshot_hash"], 64)
	require.Equal(t, a.Base, v["base_sha"])
	require.Equal(t, a.Head, v["submitted_head_sha"])
	require.Equal(t, mergedHead, v["merged_head_sha"])
	require.NotContains(t, v, "head_sha")
	require.NotNil(t, v["merge_record"])
	require.Len(t, v["findings_by_lens"].(map[string]any)["requirements"], 1)
	call := v["review_calls"].([]any)[0].(map[string]any)["call"].(map[string]any)
	require.Equal(t, "observed-model", call["model"])
	require.Equal(t, "high", call["effort"])
	require.Len(t, v["pm_watcher_disagreements"], 1)
	totals := v["token_totals"].(map[string]any)
	bySource := totals["by_source"].([]any)
	require.Len(t, bySource, 2)
	require.Equal(t, float64(80), bySource[1].(map[string]any)["input_fresh"])
	require.Equal(t, float64(160), bySource[1].(map[string]any)["cache_read"])
	require.Equal(t, float64(14), bySource[1].(map[string]any)["cache_write"])
	require.Equal(t, float64(60), bySource[1].(map[string]any)["output"])
	require.Equal(t, float64(24), bySource[1].(map[string]any)["reasoning"])
	require.Equal(t, float64(10), bySource[0].(map[string]any)["input_fresh"])
	require.Equal(t, float64(20), bySource[0].(map[string]any)["cache_read"])
	require.Equal(t, float64(3), bySource[0].(map[string]any)["cache_write"])
	require.Equal(t, float64(4), bySource[0].(map[string]any)["output"])
	require.Nil(t, bySource[0].(map[string]any)["reasoning"])
	require.Len(t, totals["by_engine_model"], 2)
	require.Empty(t, v["escape_observations"])
	require.Equal(t, false, v["window_closed"])
	require.NoError(t, s.SaveEscapePass(ctx, work, time.Now(), []EscapeObservation{{Kind: "follow_up", EvidenceURL: "follow"}, {Kind: "revert", EvidenceURL: "revert"}}))
	v = readEvidence(t, s, "o/r", 1)[0]
	require.Len(t, v["escape_observations"], 1)
	require.Len(t, v["follow_up"], 1)
	require.Equal(t, false, v["window_closed"])
	require.NoError(t, s.SaveEscapePass(ctx, work, merged.Add(7*24*time.Hour), nil))
	require.Equal(t, true, readEvidence(t, s, "o/r", 1)[0]["window_closed"])
	// Submitted heads and token totals are generation scoped; merge evidence is shared.
	launcherExec(t, s, `UPDATE agent_runs SET metadata=jsonb_set(metadata,'{orchestration_generation}',to_jsonb(gen_random_uuid()::text))`)
	gs := readEvidence(t, s, "o/r", 1)
	require.Len(t, gs, 2)
	for _, g := range gs {
		if g["run_generation"] != a.Generation {
			require.Nil(t, g["base_sha"])
			require.Nil(t, g["submitted_head_sha"])
			require.Equal(t, mergedHead, g["merged_head_sha"])
			require.Empty(t, g["token_totals"].(map[string]any)["by_source"])
		}
	}
}

func TestRunEvidenceMissingSnapshot(t *testing.T) {
	s, _ := testStore(t)
	for _, issue := range []int{99, 1} {
		if issue == 1 {
			_, err := s.AcquireClaim(context.Background(), launcherClaim(t, s, 1))
			require.NoError(t, err)
		}
		g := readEvidence(t, s, "o/r", issue)
		require.Len(t, g, 1)
		require.Contains(t, g[0], "submitted_head_sha")
		require.Nil(t, g[0]["submitted_head_sha"])
		require.Contains(t, g[0], "merged_head_sha")
		require.Nil(t, g[0]["merged_head_sha"])
		require.NotContains(t, g[0], "head_sha")
		require.Nil(t, g[0]["issue_snapshot"])
		require.Nil(t, g[0]["issue_snapshot_hash"])
		require.Equal(t, false, g[0]["window_closed"])
		require.Empty(t, g[0]["escape_observations"])
		require.Empty(t, g[0]["watcher_reconciliation"])
		require.Empty(t, g[0]["pm_watcher_disagreements"])
	}
}

func TestRunEvidenceValidationAndReconciliation(t *testing.T) {
	s, _ := testStore(t)
	r, err := s.AcquireClaim(context.Background(), launcherClaim(t, s, 1))
	require.NoError(t, err)
	require.NoError(t, s.RecordIssueSnapshot(context.Background(), r, IssueSnapshot{Title: "contract", State: "OPEN"}))
	// PM recording leaves needs_pm_validation unchanged. These are completed
	// validations, not substantive disagreements, for every PM decision.
	for i, tc := range []struct{ decision, resolution string }{
		{"valid_must_fix", "unresolved"},
		{"valid_optional", "rejected"},
		{"invalid", "rejected"},
		{"needs_user_judgment", "needs_user_judgment"},
	} {
		launcherExec(t, s, `INSERT INTO review_comments(agent_run_id,github_comment_id,body_hash,pr_number,source,
            watcher_verdict,initial_watcher_verdict,pm_decision,resolution_status,resolved_at,
            verification_summary,verification_refs,user_question)
            SELECT run_id,$1,'hash',5,'top_level','needs_pm_validation','needs_pm_validation',$2,$3,
            CASE WHEN $3='unresolved' THEN NULL ELSE now() END,'Checked finding','["file:1"]','Which behavior is required?'
            FROM agent_runs`, i+1, tc.decision, tc.resolution)
	}
	v := readEvidence(t, s, "o/r", 1)[0]
	require.Len(t, v["watcher_findings"], 4)
	require.Empty(t, v["pm_watcher_disagreements"])
	require.Empty(t, v["watcher_reconciliation"])

	// Reconciliation can dispute the claimed resolution without changing the
	// classification columns. Read the stored observation and its reason offline.
	launcherExec(t, s, `UPDATE review_comments SET resolution_status='addressed',resolved_at=now(),addressed_by_commit_sha=repeat('a',40) WHERE github_comment_id=1`)
	const reconciliation = `{"addressed_divergent":[{"comment_key":"1:hash","reason":"addressed commit is not reachable from PR head"}],
        "rejected_divergent":[{"comment_key":"2:hash","reason":"recorded rejection reply is missing or edited"}],
        "addressed_unverifiable":[{"comment_key":"other","reason":"prior GitHub read failed"}],"total":4}`
	launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata || jsonb_build_object('pr_watcher',jsonb_build_object('review_comments',$1::jsonb))`, reconciliation)
	v = readEvidence(t, s, "o/r", 1)[0]
	disagreements := v["pm_watcher_disagreements"].([]any)
	require.Equal(t, []any{
		map[string]any{"kind": "addressed_divergent", "comment_key": "1:hash", "reason": "addressed commit is not reachable from PR head"},
		map[string]any{"kind": "rejected_divergent", "comment_key": "2:hash", "reason": "recorded rejection reply is missing or edited"},
	}, disagreements)
	stored, err := json.Marshal(v["watcher_reconciliation"])
	require.NoError(t, err)
	require.JSONEq(t, reconciliation, string(stored), "retain all persisted reconciliation evidence without rechecking GitHub")
}

func TestModelUsageMigration(t *testing.T) {
	s, _ := testStore(t)
	for _, direction := range []string{"down", "up"} {
		raw, err := os.ReadFile("../../app/db/025_model_call_usage." + direction + ".sql")
		require.NoError(t, err)
		launcherExec(t, s, string(raw))
	}
	var count int
	require.NoError(t, s.conn.QueryRow(context.Background(), `SELECT count(*) FROM model_call_usage`).Scan(&count))
	require.Zero(t, count)
}
