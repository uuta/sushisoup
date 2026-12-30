package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/basesync"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

var localReviewHead = strings.Repeat("a", 40)

func reviewRound(t *testing.T, s *Store, step, base, status, blocker string, mode string) string {
	t.Helper()
	return reviewRoundForRun(t, s, testRunID(t, s, "o/r", 1), step, base, status, blocker, mode)
}

func reviewRoundForRun(t *testing.T, s *Store, runID, step, base, status, blocker, mode string) string {
	t.Helper()
	id, err := UUID()
	require.NoError(t, err)
	launcherExec(t, s, `INSERT INTO engineer_submissions(submission_id,agent_run_id,pm_step_execution_id,run_generation,base_sha,submitted_head_sha,result_kind,verification_evidence,payload_sha256)
 SELECT $1::uuid,run_id,$2::uuid,(metadata->>'orchestration_generation')::uuid,$3,repeat('a',40),'candidate','{"commands":["test"]}',repeat('b',64) FROM agent_runs`, id, step, base)
	launcherExec(t, s, `INSERT INTO review_executions(execution_id,agent_run_id,generation,head_sha,request_sha256,state,artifact_relative_path,deadline_at,candidate_submission_id,result_sha256,outcome,next_action)
 SELECT $1::uuid,run_id,(metadata->>'local_review_generation')::int+1,repeat('a',40),repeat('b',64),'publishing','tmp/review-executions/'||$1::text,now()+interval '1 hour',$1::uuid,repeat('c',64),'completed','consume' FROM agent_runs`, id)
	launcherExec(t, s, `UPDATE agent_runs SET status='reviewing',metadata=metadata||jsonb_build_object('review_execution_id',$1::text,'local_review_generation',(metadata->>'local_review_generation')::int+1)`, id)
	publishCommandResultForRun(t, s, runID, id, status, blocker)
	launcherExec(t, s, "UPDATE review_results SET review_mode=$2 WHERE execution_id=$1", id, mode)
	return id
}

func applyRound(t *testing.T, s *Store, id, expected string, measure MeasureReviewGrowth) *pyjson.Object {
	t.Helper()
	return applyRoundForRun(t, s, testRunID(t, s, "o/r", 1), id, expected, measure)
}

func applyRoundForRun(t *testing.T, s *Store, runID, id, expected string, measure MeasureReviewGrowth) *pyjson.Object {
	t.Helper()
	doc, _, err := reviewResultContext(s.conn, id, false)
	require.NoError(t, err)
	input := pyjson.O("source_review_status", doc.Get("status"), "must_fix", doc.Get("must_fix"),
		"head_sha", localReviewHead, "review_summary", doc.Get("summary"), "blocker_kind", doc.Get("blocker_kind"))
	applied, err := s.ApplyCurrentResult(runID, id, localReviewHead, func(tx *ReviewTx, run *PMRun, applied *AppliedReviewResult) error {
		input.Set("next_step", applied.NextStep)
		input.Set("review_status", pmprotocol.AppliedReviewStatus(applied.NextStep, applied.Status))
		return tx.PMEnqueueReviewTriage(run, id, fixtureProtocol(t, input))
	}, measure)
	require.NoError(t, err)
	require.Equal(t, expected, applied.NextStep)
	return input
}

func completeReviewStep(t *testing.T, s *Store, kind, action string) *PMStep {
	t.Helper()
	job, err := s.PMClaim(selectionOwner)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, kind, job.Kind)
	result := pyjson.O("action", action, "summary", "Fixture", "instructions", nil, "title", nil, "body", nil, "human_attention_reason", nil)
	if action == "open_pr" {
		result.Set("title", "Fixture PR")
		result.Set("body", "Fixture PR body")
	}
	_, err = s.pmComplete(job.ID, selectionOwner, job.Generation, result)
	require.NoError(t, err)
	job, err = s.PMBeginEffect(job.ID)
	require.NoError(t, err)
	require.NotNil(t, job)
	return job
}

func finishReviewTriage(t *testing.T, s *Store, kind string) *pyjson.Object {
	t.Helper()
	return finishReviewTriageForRun(t, s, testRunID(t, s, "o/r", 1), kind)
}

func finishReviewTriageForRun(t *testing.T, s *Store, runID, kind string) *pyjson.Object {
	t.Helper()
	action := "fix"
	if kind == "pr_preparation" {
		action = "prepare_pr"
	}
	triage := completeReviewStep(t, s, "triage", action)
	input, err := protocolObject(triage.Input)
	require.NoError(t, err)
	if action == "fix" {
		input.Set("base_sha", input.Get("head_sha"))
	}
	require.NoError(t, s.PMFinishTriage(runID, triage.ID, kind, fixtureProtocol(t, input)))
	return input
}

func beginRewriteReview(t *testing.T, s *Store) string {
	t.Helper()
	a := seedEngineerSubmission(t, s, false)
	launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata || '{"local_review_generation":0}',
	  herdr_session='original',herdr_workspace_id='ws',herdr_pane_id='pane',herdr_agent_name='eng',herdr_terminal_id='term',
	  engineer_engine='codex',engineer_model='pinned-engineer',engineer_effort='high'`)
	launcherExec(t, s, `WITH work AS (INSERT INTO work_records(producer,repository,issue_number,agent_run_id)
	  SELECT 'sushisoup','o/r',1,run_id FROM agent_runs RETURNING id)
	  INSERT INTO issue_snapshots(work_record_id,run_generation,title,body,labels,state,payload_sha256)
	  SELECT id,$1::uuid,'Claimed title','Claimed contract','[]','OPEN',repeat('c',64) FROM work`, a.Generation)
	return reviewRound(t, s, a.Step, a.Base, "fix_required", "", "initial")
}

func measureFixture(t *testing.T, inAdded *bool, calls *int) MeasureReviewGrowth {
	t.Helper()
	return func(first, head string, locations []string) (gittext.RepairGrowth, error) {
		*calls = *calls + 1
		require.Equal(t, localReviewHead, first)
		require.Equal(t, localReviewHead, head)
		growth := gittext.RepairGrowth{Files: []gittext.FileGrowth{{Path: "file"}}}
		for i, location := range locations {
			growth.Findings = append(growth.Findings, gittext.FindingGrowth{FindingIndex: i, Location: location, InRepairAddedCode: inAdded})
		}
		return growth, nil
	}
}

func TestOrdinaryLocalReviewCap(t *testing.T) {
	s, _ := testStore(t)
	id := beginRewriteReview(t, s)
	calls := 0
	for i, inAdded := range []*bool{new(true), new(false), nil, new(false)} {
		next := "fix"
		if i == 3 {
			next = "blocked"
		}
		applyRound(t, s, id, next, measureFixture(t, inAdded, &calls))
		if next == "fix" {
			input := finishReviewTriage(t, s, "fix_handoff")
			require.Nil(t, input.Get("rewrite"))
			job := completeReviewStep(t, s, "fix_handoff", "handoff_engineer")
			done, err := s.PMFinishEngineer(job.ID, job.Generation, "")
			require.NoError(t, err)
			require.True(t, done)
			id = reviewRound(t, s, job.ID, localReviewHead, "fix_required", "", "follow_up")
		}
	}
	require.Equal(t, 3, calls)
	run, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	require.Equal(t, "local review fix-round budget (3) is exhausted", run.Get("block_reason"))
	events, err := reviewAll(s.conn, "SELECT kind,payload FROM run_events ORDER BY event_id")
	require.NoError(t, err)
	require.Len(t, events, 3)
	require.Equal(t, RunEventReviewGrowth, events[0].Get("kind"))
	require.Nil(t, reviewObject(reviewArray(reviewObject(events[1].Get("payload")).Get("findings"))[0]).Get("in_repair_added_code"))
}

func TestRewriteReviewLifecycle(t *testing.T) {
	for _, scenario := range []string{"clean", "fix_required", "blocked", "mark_pr_open", "preview_resume", "preview_resume_writer_reserved", "verification_after_rewrite", "mixed_final"} {
		t.Run(scenario, func(t *testing.T) {
			final := scenario
			switch scenario {
			case "mark_pr_open", "mixed_final", "preview_resume", "preview_resume_writer_reserved":
				final = "fix_required"
			case "verification_after_rewrite":
				final = "clean"
			}
			s, _ := testStore(t)
			id := beginRewriteReview(t, s)
			calls := 0
			hit := measureFixture(t, new(true), &calls)
			applyRound(t, s, id, "fix", hit)
			finishReviewTriage(t, s, "fix_handoff")
			patch := completeReviewStep(t, s, "fix_handoff", "handoff_engineer")
			_, err := s.PMFinishEngineer(patch.ID, patch.Generation, "")
			require.NoError(t, err)
			id = reviewRound(t, s, patch.ID, localReviewHead, "fix_required", "", "follow_up")
			applyRound(t, s, id, "fix", hit)
			triage := finishReviewTriage(t, s, "fix_handoff")
			require.Equal(t, true, triage.Get("rewrite"))
			rewrite := completeReviewStep(t, s, "fix_handoff", "handoff_engineer")
			run, err := s.ReadPMRun(testRunID(t, s, "o/r", 1))
			require.NoError(t, err)
			plan, err := s.PMRewritePlan(run, rewrite)
			require.NoError(t, err)
			require.Equal(t, "Claimed title", plan.Title)
			require.Equal(t, "Claimed contract", plan.Contract)
			require.Equal(t, "https://github.com/o/r/issues/1", plan.URL)
			require.Equal(t, []RewriteDefect{{"Fixture defect", "Failure"}, {"Fixture defect", "Failure"}}, plan.Defects)
			restore := basesync.RestoreOutcome{BaseSHA: localReviewHead, RestoreSHA: strings.Repeat("d", 40)}
			_, err = s.PMRecordRewrite(run, rewrite, "mismatch", restore)
			require.Error(t, err)
			old := run
			_, err = s.PMRecordRewrite(run, rewrite, "closed", restore)
			require.Error(t, err, "only a runner-reserved restore can be recorded")
			require.NoError(t, s.PMReserveRestore(run, rewrite, restore))
			plan, err = s.PMRewritePlan(run, rewrite)
			require.NoError(t, err)
			require.Equal(t, restore, plan.ReservedRestore)
			run, err = s.PMRecordRewrite(run, rewrite, "closed", restore)
			require.NoError(t, err)
			require.False(t, run.Binding.Bound())
			require.Nil(t, run.Metadata.Assignment)
			require.Equal(t, restore.RestoreSHA, run.Rewrite.RestoreSHA)
			_, err = s.PMRecordRewrite(old, rewrite, "closed", restore)
			require.Error(t, err)
			identity := &herdr.SessionIdentity{Session: "new-session", WorkspaceID: "new-workspace", PaneID: "new-pane", AgentName: "new-engineer", TerminalID: "new-terminal"}
			policy, err := s.PMRecordTerminal(run, rewrite.ID, identity, nil)
			require.NoError(t, err)
			require.Equal(t, []string{"codex", "pinned-engineer", "high"}, policy)
			_, err = s.PMFinishEngineer(rewrite.ID, rewrite.Generation, "")
			require.NoError(t, err)
			run, err = s.ReadPMRun(testRunID(t, s, "o/r", 1))
			require.NoError(t, err)
			require.Equal(t, restore.RestoreSHA, *run.Metadata.Assignment.BaseSHA)
			confirmation, gap := "fix_required", ""
			if scenario == "verification_after_rewrite" {
				confirmation, gap = "blocked", "verification"
			}
			id = reviewRound(t, s, rewrite.ID, restore.RestoreSHA, confirmation, gap, "initial")
			applyRound(t, s, id, "fix", hit)
			triage = finishReviewTriage(t, s, "fix_handoff")
			require.Nil(t, triage.Get("rewrite"))
			fix := completeReviewStep(t, s, "fix_handoff", "handoff_engineer")
			_, err = s.PMFinishEngineer(fix.ID, fix.Generation, "")
			require.NoError(t, err)
			blocker, next := "", "open_pr"
			if final == "blocked" {
				blocker, next = "verification", "blocked"
			}
			id = reviewRound(t, s, fix.ID, localReviewHead, final, blocker, "follow_up")
			if scenario == "mixed_final" {
				launcherExec(t, s, "INSERT INTO review_result_verifications(execution_id,ordinal,verification) VALUES($1,1,$2)", id, reviewprotocol.VerificationFollowup)
				next = "blocked"
			}
			applyRound(t, s, id, next, hit)
			require.Equal(t, 2, calls, "only follow-up reviews measure repair growth")
			run, err = s.ReadPMRun(testRunID(t, s, "o/r", 1))
			require.NoError(t, err)
			if next == "blocked" {
				require.Equal(t, "blocked", run.Status)
				_, err := s.commandMarkPROpen(testRunID(t, s, "o/r", 1), 8, id)
				require.Error(t, err)
				return
			}
			finishReviewTriage(t, s, "pr_preparation")
			pr := completeReviewStep(t, s, "pr_preparation", "open_pr")
			if final == "clean" {
				require.Zero(t, countResidualEvents(t, s))
			}
			if final == "fix_required" {
				require.Error(t, s.PMFinishPR(pr.ID, 8))
				_, err = s.commandMarkPROpen(testRunID(t, s, "o/r", 1), 8, id)
				require.Error(t, err)
				_, err = s.commandMarkPROpen(testRunID(t, s, "o/r", 1), 8, nil)
				require.Error(t, err)
				finding, err := s.PMResidualIssue(run, pr, 0, "", "")
				require.NoError(t, err)
				require.Equal(t, "Fixture defect", finding.Title)
				require.Zero(t, finding.Number)
				_, err = s.PMResidualIssue(run, pr, 0, "", "")
				require.Error(t, err, "an unresolved reservation must not permit duplicate issue creation")
				_, err = s.PMRecoverResidualPR(run, pr)
				require.ErrorContains(t, err, "residual_issue_reservation_unresolved")
				address := "https://github.com/o/r/issues/44"
				_, err = s.PMResidualIssue(run, pr, 0, RunEventResidualFiled, address)
				require.NoError(t, err)
				recorded, err := s.PMResidualIssue(run, pr, 0, "", "")
				require.NoError(t, err)
				require.Equal(t, 44, recorded.Number)
				require.Equal(t, address, recorded.URL)
				if scenario == "preview_resume" || scenario == "preview_resume_writer_reserved" {
					if scenario == "preview_resume_writer_reserved" {
						require.NoError(t, s.PMRecordResidualPR(run, pr, 0, ""))
					}
					blocked, err := s.PMBlock(pr.ID, "Markdown renderer unavailable", ResidualPreviewUnverified, false, nil)
					require.NoError(t, err)
					require.True(t, blocked)
					effects, err := s.PMEffects(testRunID(t, s, "o/r", 1))
					require.NoError(t, err)
					require.Empty(t, effects, "preview failures require operator resume")
					resumed, err := s.CommandResume(testRunID(t, s, "o/r", 1), false, "operator", "Renderer restored")
					if scenario == "preview_resume_writer_reserved" {
						require.ErrorContains(t, err, "writer require inspection")
						current, err := s.ReadPMRun(testRunID(t, s, "o/r", 1))
						require.NoError(t, err)
						require.Equal(t, "blocked", current.Status)
						return
					}
					require.NoError(t, err)
					require.Equal(t, "reviewing", resumed.Status)
					require.Equal(t, pr.ID, resumeAudit(t, resumed).Get("resumed_pr_preparation_step_id"))
					run, err = s.ReadPMRun(testRunID(t, s, "o/r", 1))
					require.NoError(t, err)
					require.Equal(t, pr.Generation, run.Metadata.Generation)
					effects, err = s.PMEffects(testRunID(t, s, "o/r", 1))
					require.NoError(t, err)
					require.Len(t, effects, 1)
					require.Equal(t, pr.ID, effects[0].ID)
					require.Equal(t, "applying", effects[0].EffectState)
					reused, err := s.PMResidualIssue(run, effects[0], 0, "", "")
					require.NoError(t, err)
					require.Equal(t, recorded, reused)
					require.Equal(t, 2, countResidualEvents(t, s), "resume must not reserve or file a second issue")
					blocked, err = s.PMBlock(pr.ID, "Remote HEAD check failed", "pr_remote_head_unavailable", false, nil)
					require.NoError(t, err)
					require.True(t, blocked)
					resumed, err = s.CommandResume(testRunID(t, s, "o/r", 1), false, "operator", "GitHub reachable again")
					require.NoError(t, err)
					require.Equal(t, "reviewing", resumed.Status)
					run, err = s.ReadPMRun(testRunID(t, s, "o/r", 1))
					require.NoError(t, err)
					require.Equal(t, pr.Generation, run.Metadata.Generation)
					reused, err = s.PMResidualIssue(run, effects[0], 0, "", "")
					require.NoError(t, err)
					require.Equal(t, recorded, reused)
					require.Equal(t, 2, countResidualEvents(t, s), "second pre-writer resume must preserve confirmed filings")
				}

				require.NoError(t, s.PMRecover())
				effects, err := s.PMEffects(testRunID(t, s, "o/r", 1))
				require.NoError(t, err)
				require.Len(t, effects, 1)
				require.Equal(t, pr.ID, effects[0].ID)
				require.Equal(t, pr.Generation, effects[0].Generation)
				recovered, err := s.PMRecoverResidualPR(run, effects[0])
				require.NoError(t, err)
				require.Nil(t, recovered)
				require.Error(t, s.PMFinishPR(pr.ID, 8), "filing alone never authorizes a PR")
				_, err = s.commandMarkPROpen(testRunID(t, s, "o/r", 1), 8, id)
				require.Error(t, err)
				require.NoError(t, s.PMRecordResidualPR(run, pr, 0, ""))
				_, err = s.PMRecoverResidualPR(run, pr)
				require.ErrorContains(t, err, "residual_pr_writer_unresolved")
				require.NoError(t, s.PMRecordEffectProcess(pr.ID, 123, 123, time.Now().Add(time.Minute)))
				require.NoError(t, s.PMCompleteEffectProcess(pr.ID))
				_, err = s.commandMarkPROpen(testRunID(t, s, "o/r", 1), 8, id)
				require.Error(t, err, "completed writer is not verified PR identity")
				require.Error(t, s.PMRecordResidualPR(run, pr, 8, "missing links"))
				section := pmprotocol.ResidualIssueSection([]pmprotocol.ResidualIssueLink{{Number: 44, Title: recorded.Title}})
				require.NoError(t, s.PMRecordResidualPR(run, pr, 8, section))
				recovered, err = s.PMRecoverResidualPR(run, pr)
				require.NoError(t, err)
				require.Equal(t, 8, recovered.Number)
				require.Equal(t, section, recovered.Section)

				raw, err := s.RunEvidence(t.Context(), testRunID(t, s, "o/r", 1))
				require.NoError(t, err)
				require.True(t, json.Valid(raw))
				require.Contains(t, string(raw), address)
			}
			if scenario == "mark_pr_open" {
				_, err = s.commandMarkPROpen(testRunID(t, s, "o/r", 1), 9, id)
				require.Error(t, err, "only the verified PR number is accepted")
				_, err = s.commandMarkPROpen(testRunID(t, s, "o/r", 1), 8, id)
				require.Error(t, err, "recorded proof alone does not authorize mark-pr-open")
				_, err = s.commandMarkPROpen(testRunID(t, s, "o/r", 1), 8, id, func(proof gh.ResidualPR) error {
					require.Equal(t, 8, proof.Number)
					return fmt.Errorf("remote PR changed")
				})
				require.ErrorContains(t, err, "remote PR changed")
				_, err = s.commandMarkPROpen(testRunID(t, s, "o/r", 1), 8, id, func(proof gh.ResidualPR) error {
					require.Equal(t, "o/r", proof.Repository)
					require.Equal(t, localReviewHead, proof.HeadSHA)
					require.NotEmpty(t, proof.Section)
					return nil
				})
				require.NoError(t, err)
			} else {
				require.NoError(t, s.PMFinishPR(pr.ID, 8))
			}
			run, err = s.ReadPMRun(testRunID(t, s, "o/r", 1))
			require.NoError(t, err)
			require.Equal(t, "pr_open", run.Status)
		})
	}
}

func countResidualEvents(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	require.NoError(t, s.conn.QueryRow(reviewContext, "SELECT count(*) FROM run_events WHERE kind IN ($1,$2)", RunEventResidualReserved, RunEventResidualFiled).Scan(&n))
	return n
}
