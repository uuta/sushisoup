package store

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func externalFixture(t *testing.T, db *Store, source string) LauncherRun {
	t.Helper()
	run := launcherClaim(t, db, 1)
	run.SourceRepository = source
	run.Approval = &ApprovedTask{Title: "Approved title", Body: "Owner's replacement\r\n", OriginalBody: new("Original source evidence")}
	run.Approval.Code = run.Approval.ApprovalCode(source, run.Repo, run.Issue, run.Parent)
	return run
}

func TestExternalRunMigrationAndConcurrentAdmission(t *testing.T) {
	db, address := testStore(t)
	ctx := t.Context()
	apply := func(direction string) error {
		raw, err := os.ReadFile("../../app/db/040_external_sources." + direction + ".sql")
		require.NoError(t, err)
		_, err = db.conn.Exec(ctx, string(raw))
		return err
	}
	require.NoError(t, apply("down"))
	id, err := UUID()
	require.NoError(t, err)
	launcherExec(t, db, `INSERT INTO agent_runs
	    (run_id, repository_full_name, github_issue_number, parent_branch, branch_name, status, runner_id, machine_id, worktree_basename, tmux_window, metadata)
	    VALUES ($1, 'o/r', 2, 'release', 'feat/2', 'done', $2, $3, '2', 'r-2', jsonb_build_object('orchestration_generation',$1::uuid,'orchestration_mode','finite_steps','review_backend','noninteractive'))`, id, db.Identity.Runner, db.Identity.Machine)
	require.NoError(t, apply("up"))
	historical, err := db.ResolveRun(ctx, id, "", 0)
	require.NoError(t, err)
	require.Equal(t, "release", historical.Parent)
	require.Equal(t, "feat/2", historical.Branch)
	require.Equal(t, "2", historical.Worktree)
	require.Equal(t, "done", historical.Status)
	require.True(t, historical.HasWritableTaskIssue())
	require.NoError(t, apply("down"))
	require.NoError(t, apply("up"))
	still, err := db.ResolveRun(ctx, id, "", 0)
	require.NoError(t, err)
	require.Equal(t, historical, still)

	requests := []LauncherRun{launcherClaim(t, db, 1), externalFixture(t, db, "upstream/one"), externalFixture(t, db, "another/two"), externalFixture(t, db, "upstream/one")}
	type result struct {
		run LauncherRun
		err error
	}
	start := make(chan struct{})
	done := make(chan result, len(requests))
	for _, request := range requests {
		writer, err := OpenWithLookup(ctx, func(key string) string {
			return map[string]string{"SUSHISOUP_DATABASE_URL": address, "SUSHISOUP_RUNNER_ID": db.Identity.Runner, "SUSHISOUP_MACHINE_ID": db.Identity.Machine}[key]
		})
		require.NoError(t, err)
		t.Cleanup(writer.Close)
		go func() {
			<-start
			run, err := writer.EnqueueRun(ctx, request, func(_ LauncherRun, siblings []LauncherRun) error {
				if len(siblings) != 0 {
					return fmt.Errorf("another source was counted as a sibling")
				}
				return nil
			})
			done <- result{run, err}
		}()
	}
	close(start)
	conflicts := 0
	seenIDs, seenBranches, seenPaths := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for range requests {
		r := <-done
		var duplicate *ExistingRunError
		if errors.As(r.err, &duplicate) {
			conflicts++
			require.Equal(t, "upstream/one", duplicate.Run.SourceRepository)
			continue
		}
		require.NoError(t, r.err)
		require.False(t, seenIDs[r.run.ID])
		require.False(t, seenBranches[r.run.Branch])
		require.False(t, seenPaths[r.run.Worktree])
		seenIDs[r.run.ID], seenBranches[r.run.Branch], seenPaths[r.run.Worktree] = true, true, true
		if r.run.HasWritableTaskIssue() {
			require.Equal(t, "feat/1", r.run.Branch)
		} else {
			require.Equal(t, "feat/1-"+r.run.ID[:8], r.run.Branch)
			require.Equal(t, "1-"+r.run.ID[:8], r.run.Worktree)
		}
	}

	require.Equal(t, 1, conflicts)
	duplicate := externalFixture(t, db, "upstream/one")
	duplicate.Approval.Body = "Edit after queue"
	duplicate.Approval.Code = duplicate.Approval.ApprovalCode(duplicate.SourceRepository, duplicate.Repo, duplicate.Issue, duplicate.Parent)
	_, err = db.EnqueueRun(ctx, duplicate)
	var conflict *ExistingRunError
	require.ErrorAs(t, err, &conflict)
	require.ErrorContains(t, apply("down"), "while external runs exist")
	launcherExec(t, db, "ROLLBACK")
	runs, err := db.ListClaimCandidates(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, runs, 4)
	for _, run := range runs {
		if run.ID == conflict.Run.ID {
			require.Equal(t, "Owner's replacement\r\n", run.Approval.Body)
		}
	}
	local, err := db.ResolveRun(ctx, "", "o/r", 1)
	require.NoError(t, err)
	require.True(t, local.HasWritableTaskIssue())
	projectable, err := db.ProjectionRuns(ctx, local.Run)
	require.NoError(t, err)
	require.Len(t, projectable, 1)
	require.Equal(t, local.ID, projectable[0].RunID)
}

func TestExternalTaskSurvivesResumeAndRewrite(t *testing.T) {
	db, _ := testStore(t)
	ctx := t.Context()
	request := externalFixture(t, db, "upstream/project")
	queued, err := db.EnqueueRun(ctx, request)
	require.NoError(t, err)
	claim := func() LauncherRun {
		runs, err := db.ListClaimCandidates(ctx, []string{"o/r"})
		require.NoError(t, err)
		require.Len(t, runs, 1)
		approved, err := runs[0].ApprovedSnapshot()
		require.NoError(t, err)
		require.Equal(t, request.Approval.Body, approved.Body)
		run, err := db.ClaimReady(ctx, runs[0], time.Now())
		require.NoError(t, err)
		untrusted := IssueSnapshot{Title: "Later title", Body: "Later body", Labels: []string{"base:other"}, State: "CLOSED"}
		require.NoError(t, db.RecordIssueSnapshot(ctx, run, untrusted))
		return run
	}
	first := claim()
	_, err = db.CommandMarkBlocked(first.ID, "no checks reported 15 minutes after PR creation")
	require.NoError(t, err)
	blockedEvidence, err := db.RunEvidence(ctx, first.ID)
	require.NoError(t, err)
	for _, field := range []string{`"base": "main"`, `"status": "blocked"`, `"source": "https://github.com/upstream/project/issues/1"`, `"block_reason": "no checks reported 15 minutes after PR creation"`, first.ID} {
		require.Contains(t, string(blockedEvidence), field)
	}
	_, err = db.CommandResume(first.ID, false, "owner", "decision resolved")
	require.NoError(t, err)
	reclaimed := claim()
	require.NotEqual(t, first.Generation(), reclaimed.Generation())
	require.Equal(t, queued.ID, reclaimed.ID)
	evidence, err := db.RunEvidence(ctx, queued.ID)
	require.NoError(t, err)
	require.Contains(t, string(evidence), `"source": "https://github.com/upstream/project/issues/1"`)
	require.Equal(t, 2, strings.Count(string(evidence), `"body": "Owner's replacement\r\n"`))
	require.NotContains(t, string(evidence), "Later title")
	require.NotContains(t, string(evidence), "Original source evidence")

	launcherExec(t, db, `UPDATE agent_runs SET status='engineering',metadata=metadata||'{"local_review_generation":0}',
		herdr_session='original',herdr_workspace_id='ws',herdr_pane_id='pane',herdr_agent_name='eng',herdr_terminal_id='term',
		engineer_engine='codex',engineer_model='pinned-engineer',engineer_effort='high' WHERE run_id=$1`, reclaimed.ID)
	launcherExec(t, db, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input_sha256,input,state,result,result_sha256,completed_at,effect_state,deadline_at)
		VALUES($1,$2,$3::uuid,'planning','claim:'||$3::text,repeat('0',64),jsonb_build_object('base_sha',$4::text),
		'completed','{"action":"handoff_engineer"}',repeat('0',64),now(),'applied',now()+interval '1 hour')`, submissionStep, reclaimed.ID, reclaimed.Generation(), localReviewHead)
	id := reviewRoundForRun(t, db, reclaimed.ID, submissionStep, localReviewHead, "fix_required", "", "initial")
	calls := 0
	measure := measureFixture(t, new(true), &calls)
	applyRoundForRun(t, db, reclaimed.ID, id, "fix", measure)
	finishReviewTriageForRun(t, db, reclaimed.ID, "fix_handoff")
	patch := completeReviewStep(t, db, "fix_handoff", "handoff_engineer")
	_, err = db.PMFinishEngineer(patch.ID, patch.Generation, "")
	require.NoError(t, err)
	id = reviewRoundForRun(t, db, reclaimed.ID, patch.ID, localReviewHead, "fix_required", "", "follow_up")
	applyRoundForRun(t, db, reclaimed.ID, id, "fix", measure)
	finishReviewTriageForRun(t, db, reclaimed.ID, "fix_handoff")
	rewrite := completeReviewStep(t, db, "fix_handoff", "handoff_engineer")
	input, err := protocolObject(rewrite.Input)
	require.NoError(t, err)
	require.Equal(t, request.Approval.Body, input.Get("issue_contract"))
	require.Equal(t, reclaimed.ID, input.Get("run_id"))
	require.Equal(t, true, input.Get("rewrite"))
	run, err := db.ReadPMRun(reclaimed.ID)
	require.NoError(t, err)
	plan, err := db.PMRewritePlan(run, rewrite)
	require.NoError(t, err)
	require.Equal(t, request.Approval.Title, plan.Title)
	require.Equal(t, request.Approval.Body, plan.Contract)
	require.Equal(t, "run "+reclaimed.ID, plan.URL)

}

func TestMissingExternalApprovalRefusesClaim(t *testing.T) {
	db, _ := testStore(t)
	ctx := t.Context()
	run, err := db.EnqueueRun(ctx, launcherClaim(t, db, 1))
	require.NoError(t, err)
	// An empty event is valid for a local run and invalid for an external one.
	launcherExec(t, db, `UPDATE agent_runs SET source_repository='upstream/project' WHERE run_id=$1`, run.ID)
	runs, err := db.ListClaimCandidates(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, runs, 1)
	_, err = db.ClaimReady(ctx, runs[0], time.Now())
	require.ErrorContains(t, err, "no valid approval")
	current, err := db.ResolveRun(ctx, run.ID, "", 0)
	require.NoError(t, err)
	require.Equal(t, "ready", current.Status)
}
