package reviewservice

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func selectedRun() *store.ReviewRunSnapshot {
	return &store.ReviewRunSnapshot{RunID: fixtureRunID, Repository: "o/r", Issue: 1, Status: "reviewing", RunnerID: "test", MachineID: "test", WorktreeBasename: "1", Metadata: store.ReviewRunMetadata{Backend: "noninteractive", OrchestrationMode: "finite_steps"}}
}
func TestReviewSelection(t *testing.T) {
	for _, name := range []string{"review-selection-other-runner", "review-selection-other-machine", "legacy-pm-noninteractive", "review-selection-missing-backend", "review-selection-tmux-backend", "review-selection-no-current", "review-selection-disabled", "review-selection-unconfigured", "running", "completed", "review-duplicate-config"} {
		t.Run(name, func(t *testing.T) {
			db := NewMockStore(t)
			d, root := isolatedDependencies(t, db)
			run := selectedRun()
			repos := []config.Repository{{FullName: "o/r", Enabled: true, WorkspaceRoot: root}}
			job := &store.ReviewExecution{State: "running"}
			current := false
			switch name {
			case "review-selection-other-runner":
				run.RunnerID = "other"
			case "review-selection-other-machine":
				run.MachineID = "other"
			case "review-selection-missing-backend":
				run.Metadata.Backend = ""
			case "legacy-pm-noninteractive":
				run.Metadata.OrchestrationMode = "legacy_pm"
			case "review-selection-tmux-backend":
				run.Metadata.Backend = "tmux"
			case "review-selection-disabled":
				repos[0].Enabled = false
			case "review-selection-unconfigured":
				repos = nil
			case "review-selection-no-current":
				current = true
				job = nil
			case "completed":
				current = true
				job.State = "completed"
				job.Outcome = pointer("completed")
			case "running":
				current = true
			case "review-duplicate-config":
				current = true
				repos = append([]config.Repository{{FullName: "o/r", Enabled: true, WorkspaceRoot: filepath.Join(root, "unused")}}, repos...)
				// Reach execute's artifact-path boundary to prove the last enabled config wins.
				job = &store.ReviewExecution{State: "queued", ExecutionID: "job", DeadlineAt: store.ReviewTimestamp(time.Now().Add(time.Hour).Format(time.RFC3339Nano))}
				claimed := &store.ReviewExecution{ExecutionID: "job", ArtifactRelativePath: "tmp/review-executions/job", DeadlineAt: job.DeadlineAt, AttemptCount: 1}
				dir := filepath.Join(root, ".worktrees", "1", "tmp/review-executions/job")
				require.NoError(t, os.MkdirAll(dir, 0700))
				db.EXPECT().ReviewClaim(fixtureRunID, "owner").Return(claimed, nil).Once()
				db.EXPECT().ReviewTransition("job", "", "running", "failed", mock.MatchedBy(func(f store.ReviewTransition) bool { return *f.Code == "FileNotFoundError" })).Return(nil, nil).Once()
				db.EXPECT().ReviewBlockFailed(fixtureRunID).Return("", nil).Once()
				db.EXPECT().ReviewContinue(fixtureRunID).Return(nil).Once()
				d.GH.(*MockGitHub).EXPECT().Run([]string{"issue", "view", "1", "--repo", "o/r", "--json", "state"}).Return(gh.Result{Out: `{"state":"OPEN"}`}).Once()
			}
			db.EXPECT().ReviewActive().Return([]*store.ReviewRunSnapshot{run}, nil).Once()
			if current {
				db.EXPECT().ReviewCurrent(fixtureRunID).Return(job, nil).Once()
			}
			var errout bytes.Buffer
			w := worker{db: db, d: d, identity: store.Identity{Runner: "test", Machine: "test"}, errout: &errout}
			require.NoError(t, w.once(repos, "owner"))
			if name == "review-duplicate-config" {
				require.FileExists(t, filepath.Join(root, ".worktrees/1/tmp/review-executions/job/metrics.json"))
			}
		})
	}
}
func TestReviewWorkerOutcomes(t *testing.T) {
	for _, name := range []string{"review-queue-deadline", "claim-lost", "review-recovery-stale", "review-recovery-verification-pending", "review-recovery-pending-failed-verification_required", "review-recovery-pending-failed-human_attention", "review-recovery-pending-uncertain-uncertain_writer", "review-recovery-pending-completed-verification_required", "review-recovery-pending-obsolete-stale", "comment-failure"} {
		t.Run(name, func(t *testing.T) {
			db := NewMockStore(t)
			d, root := isolatedDependencies(t, db)
			run := selectedRun()
			job := &store.ReviewExecution{State: "queued", ExecutionID: "job", DeadlineAt: store.ReviewTimestamp(time.Now().Add(time.Hour).Format(time.RFC3339Nano))}
			reason := ""
			switch name {
			case "review-queue-deadline":
				job.DeadlineAt = store.ReviewTimestamp(time.Now().Add(-time.Hour).Format(time.RFC3339Nano))
				db.EXPECT().ReviewQueueExpired("job").Return(nil).Once()
				reason = "queue expired"
			case "claim-lost":
				db.EXPECT().ReviewClaim(fixtureRunID, "owner").Return(nil, nil).Once()
			default:
				state, outcome := "completed", "verification_required"
				switch name {
				case "review-recovery-stale", "review-recovery-pending-obsolete-stale":
					state, outcome = "obsolete", "stale"
				case "review-recovery-pending-failed-verification_required":
					state = "failed"
					reason = "verification required"
				case "review-recovery-pending-failed-human_attention", "comment-failure":
					state, outcome = "failed", "human_attention"
					reason = "human attention"
				case "review-recovery-pending-uncertain-uncertain_writer":
					state, outcome = "uncertain", "uncertain_writer"
					reason = "uncertain writer"
				}
				job.State = state
				job.Outcome = pointer(outcome)
			}
			db.EXPECT().ReviewActive().Return([]*store.ReviewRunSnapshot{run}, nil).Once()
			db.EXPECT().ReviewCurrent(fixtureRunID).Return(job, nil).Once()
			github := d.GH.(*MockGitHub)
			github.EXPECT().Run([]string{"issue", "view", "1", "--repo", "o/r", "--json", "state"}).Return(gh.Result{Out: `{"state":"OPEN"}`}).Once()
			db.EXPECT().ReviewBlockFailed(fixtureRunID).Return(reason, nil).Once()
			if reason == "" {
				db.EXPECT().ReviewContinue(fixtureRunID).Return(nil).Once()
			} else {
				result := gh.Result{}
				if name == "comment-failure" {
					result = gh.Result{Code: 1, Err: " offline \n"}
				}
				// Literal body replaces app.blocked.blocked_comment_body.
				github.EXPECT().Run([]string{"issue", "comment", "1", "--repo", "o/r", "--body", "Agent run blocked:\n- reason (quoted data):\n\n~~~\n" + reason + "\n~~~\n\n" +
					"Recovery: investigate the cause and confirm the state of any uncertain external effects before retrying. Once safe, run the command below; it requires a resumable run and records who resumed it, when and why. Add --reset-fix-rounds only to reset the PR review repair allowance (pr_review_fix_rounds) to zero. Changing GitHub labels cannot retry an existing run. A row with pr_number resumes at pr_open through the existing PR watcher; a row without a PR resumes pre-PR planning and engineering.\n\n" +
					"```sh\nsushisoup resume --run " + fixtureRunID + " --reason 'Block investigated; safe to retry'\n```\n"}).Return(result).Once()
			}
			var errout bytes.Buffer
			w := worker{db: db, d: d, identity: store.Identity{Runner: "test", Machine: "test"}, errout: &errout}
			require.NoError(t, w.once([]config.Repository{{FullName: "o/r", Enabled: true, WorkspaceRoot: root}}, "owner"))
			if name == "comment-failure" {
				require.Equal(t, "WARN: blocked comment failed for o/r#1: offline\n", errout.String())
			} else {
				require.Empty(t, errout.String())
			}
		})
	}
}
func TestReviewVerificationBeforeClaim(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result gh.Result
		code   string
	}{
		{"review-verification-missing-state", gh.Result{Out: `{}`}, ""},
		{"review-verification-merged", gh.Result{Out: `{"state":"MERGED"}`}, ""},
		{"review-verification-closed", gh.Result{Out: `{"state":"CLOSED"}`}, ""},
		{"review-verification-404", gh.Result{Code: 1, Err: "not found (404)"}, ""},
		{"review-verification-empty", gh.Result{}, ""},
		{"review-verification-failure", gh.Result{Code: 1, Err: "unavailable"}, "GitHub issue verification is temporarily unavailable"},
		{"review-verification-malformed", gh.Result{Out: "{"}, "GitHub issue verification returned malformed JSON"},
		{"review-verification-missing-gh", gh.Result{Code: 127, Err: "could not run gh: executable file not found in PATH"}, "GitHub issue verification is temporarily unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := NewMockStore(t)
			d, root := isolatedDependencies(t, db)
			db.EXPECT().ReviewActive().Return([]*store.ReviewRunSnapshot{selectedRun()}, nil).Once()
			db.EXPECT().ReviewCurrent(fixtureRunID).Return(&store.ReviewExecution{State: "queued", DeadlineAt: store.ReviewTimestamp(time.Now().Add(-time.Hour).Format(time.RFC3339Nano))}, nil).Once()
			d.GH.(*MockGitHub).EXPECT().Run([]string{"issue", "view", "1", "--repo", "o/r", "--json", "state"}).Return(tc.result).Once()
			w := worker{db: db, d: d, identity: store.Identity{Runner: "test", Machine: "test"}}
			err := w.once([]config.Repository{{FullName: "o/r", Enabled: true, WorkspaceRoot: root}}, "owner")
			if tc.code == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.code)
			}
		})
	}
}
func TestReviewStatus(t *testing.T) {
	for _, name := range []string{"review-status-noninteractive", "review-status-tmux-default", "review-status-no-execution", "review-status-missing-run", "review-status-invalid-repository"} {
		t.Run(name, func(t *testing.T) {
			db := NewMockStore(t)
			d, root := isolatedDependencies(t, db)
			run := selectedRun()
			code := 0
			want := ""
			switch name {
			case "review-status-tmux-default":
				require.NoError(t, run.Metadata.UnmarshalJSON([]byte(`{}`)))
				want = `{"backend": "tmux", "execution": null}`
			case "review-status-no-execution":
				db.EXPECT().ReviewCurrent(fixtureRunID).Return(nil, nil).Once()
				want = `{"backend": "noninteractive", "execution": null}`
			case "review-status-noninteractive":
				db.EXPECT().ReviewCurrent(fixtureRunID).Return(&store.ReviewExecution{State: "queued", AttemptCount: 1}, nil).Once()
				want = `{"backend": "noninteractive", "execution": {"execution_id": "", "agent_run_id": "", "generation": 0, "head_sha": "", "request_sha256": "", "state": "queued", "owner_token": null, "artifact_relative_path": "", "result_sha256": null, "error_code": null, "enqueued_at": "", "started_at": null, "deadline_at": "", "completed_at": null, "consumed_at": null, "events": {}, "outcome": null, "next_action": null, "attempt_count": 1, "retry_not_before": null, "candidate_submission_id": null, "local_review_budget_cycle": 0, "local_review_fix_rounds_used": 0}}`
			default:
				code = 2
			}
			// Literal JSON replaces app.review_service.main status serialization.
			if code == 0 {
				db.EXPECT().ResolveRun(mock.Anything, "", "o/r", 1).Return(store.LauncherRun{ID: fixtureRunID}, nil).Once()
				db.EXPECT().ReviewRunSnapshot(fixtureRunID).Return(run, nil).Once()
			} else {
				db.EXPECT().ResolveRun(mock.Anything, "", "o/r", 1).Return(store.LauncherRun{}, reviewprotocol.NewError(reviewprotocol.ClassValueError, name)).Once()
			}
			db.EXPECT().Close().Once()
			var out, errout bytes.Buffer
			require.Equal(t, code, Run([]string{"status", "--repo", "o/r", "--issue", "1"}, root, d, &out, &errout))
			if code == 0 {
				require.Equal(t, want+"\n", out.String())
				require.Empty(t, errout.String())
			} else {
				require.Empty(t, out.String())
				require.Contains(t, errout.String(), fmt.Sprintf("ERROR: ValueError: %s", name))
			}
		})
	}
}

func TestReviewStatusRunSelector(t *testing.T) {
	a := store.LauncherRun{ID: fixtureRunID, Parent: "main", Branch: "feat/1", Run: store.Run{Status: "done"}}
	b := store.LauncherRun{ID: "22222222-2222-4222-8222-222222222222", Parent: "develop", Branch: "feat/1-22222222", Run: store.Run{Status: "reviewing"}}
	for _, tc := range []struct {
		name, id string
		issue    int
		err      error
	}{
		{"ambiguous", "", 1, store.AmbiguousRuns("o/r", 1, []store.LauncherRun{a, b})},
		{"foreign", b.ID, 2, reviewprotocol.NewError(reviewprotocol.ClassValueError, "the supplied run does not belong to the supplied issue")},
		{"selected", b.ID, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := NewMockStore(t)
			deps, root := isolatedDependencies(t, db)
			args := []string{"status", "--repo", "o/r", "--issue", fmt.Sprint(tc.issue)}
			if tc.id != "" {
				args = append(args, "--run", tc.id)
			}
			db.EXPECT().Close().Once()
			var out, stderr bytes.Buffer
			if tc.err != nil {
				db.EXPECT().ResolveRun(mock.Anything, tc.id, "o/r", tc.issue).Return(store.LauncherRun{}, tc.err).Once()
				require.Equal(t, 2, Run(args, root, deps, &out, &stderr))
				require.Contains(t, stderr.String(), tc.err.Error())
				return
			}
			db.EXPECT().ResolveRun(mock.Anything, b.ID, "o/r", 1).Return(b, nil).Once()
			run := selectedRun()
			run.RunID = b.ID
			db.EXPECT().ReviewRunSnapshot(b.ID).Return(run, nil).Once()
			db.EXPECT().ReviewCurrent(b.ID).Return(nil, nil).Once()
			require.Zero(t, Run(args, root, deps, &out, &stderr), stderr.String())
			require.JSONEq(t, `{"backend":"noninteractive","execution":null}`, out.String())
		})
	}
}
