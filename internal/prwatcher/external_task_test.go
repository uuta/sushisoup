package prwatcher

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/prwatcher/cleanup"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/prdata"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/store"
)

func externalWatchRun() *store.WatcherRun {
	run := fixtureAs[store.WatcherRun](mergeRun())
	run.SourceRepository = "upstream/project"
	run.Approval = &store.ApprovedTask{Title: "Approved title", Body: "Replacement instructions", OriginalBody: new("Original issue text")}
	run.Approval.Code = run.Approval.ApprovalCode(run.SourceRepository, run.Repository, run.Issue, run.ParentBranch)
	return run
}

func externalWatchData(created time.Time) *pyjson.Object {
	data := realityData()
	data.Set("baseRefName", "main")
	data.Set("createdAt", created.Format(time.RFC3339))
	return data
}

func TestExternalWatcherLateChecksReachReady(t *testing.T) {
	c, github, _ := client(t)
	db, notifier := NewMockStore(t), NewMockNotifier(t)
	run := externalWatchRun()
	created := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	now := created.Add(time.Minute)
	deps := PassDependencies{DB: db, Fetch: c, CIClient: *c, Notifier: notifier, Now: func() time.Time { return now }, Stderr: &bytes.Buffer{}}
	for _, green := range []bool{false, true} {
		data := externalWatchData(created)
		checks, want := "[]", "pr_watching"
		actions := []string{}
		if green {
			now = created.Add(14 * time.Minute)
			data.Set("statusCheckRollup", []any{pyjson.O("name", "test", "detailsUrl", jobURL)})
			checks, want = rawCheck("pass"), "ready_to_merge"
			actions = []string{c.ActionsRunID(jobURL, run.Repository)}
			require.NotEmpty(t, actions[0])
		}
		realityReads(t, github, data, "[[]]", threadPage(t, []any{}, false, nil), 0, checks, "abc")
		db.EXPECT().ListPRWatchRuns().Return([]*store.WatcherRun{run}, nil).Once()
		db.EXPECT().RecordIssueLabelProjectionObservation(run.RunID, run.Status, 45, run.Branch, mock.Anything, mock.Anything).Return(run, true, nil).Once()
		db.EXPECT().ForeignCommitCheck(run.RunID, 45, "abc", run.ParentBranch).Return(&store.ForeignCommitObservation{}, "", nil).Once()
		db.EXPECT().MarkRequiredCheckFailuresObsolete(run.RunID, 45, "abc").Return(nil, nil).Once()
		db.EXPECT().PruneCIRetryValidationUnavailable(run.RunID, store.CIRetryPrune{
			PRNumber: 45, CurrentHeadSHA: "abc", CurrentActionsRunIDs: actions, ExpectedStatus: run.Status,
		}).Return(store.CIRetryMutation{Run: run, Applied: true}, nil).Once()
		db.EXPECT().ListReviewComments(run.RunID).Return(nil, nil).Twice()
		next := *run
		next.Status = want
		db.EXPECT().UpdatePRFields(run.RunID, mock.MatchedBy(func(fields store.PRFields) bool {
			return valueOrZero(fields.Status) == want && valueOrZero(fields.PRNumber) == 45 &&
				fields.Metadata.Watcher.Verified && valueOrZero(fields.Metadata.Watcher.CIGreen) == green
		})).Return(&next, nil).Once()
		if green {
			notifier.EXPECT().Ready(&next, mock.Anything, 0).Return(true, nil).Once()
		}
		rows, err := CheckOnce(deps)
		require.NoError(t, err)
		require.Equal(t, []*store.WatcherRun{&next}, rows)
		run = &next
	}
}

func TestExternalWatcherFailedChecksDoNotReconcile(t *testing.T) {
	created := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	for _, code := range []int{1, 2} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			c, github, _ := client(t)
			data := externalWatchData(created)
			data.Set("statusCheckRollup", []any{pyjson.O("name", "test", "detailsUrl", jobURL)})
			expect(github, realityArgs, 0, jsonText(t, data), "")
			expect(github, inlineArgs, 0, "[[]]", "")
			expect(github, threadArgs(""), 0, threadPage(t, []any{}, false, nil), "")
			expect(github, checkArgs(true), code, "", "server disconnected")
			if code == 1 {
				expect(github, checkArgs(false), code, "", "server disconnected")
				expect(github, headArgs, 0, jsonText(t, pyjson.O("headRefOid", "abc")), "")
			}
			run := externalWatchRun()
			db := NewMockStore(t)
			// Allow only listing the run. Any retry prune, block, budget write,
			// or readiness update would be an unexpected call.
			db.EXPECT().ListPRWatchRuns().Return([]*store.WatcherRun{run}, nil).Once()
			var logs bytes.Buffer
			rows, err := CheckOnce(PassDependencies{
				DB: db, Fetch: c, Now: func() time.Time { return created.Add(16 * time.Minute) }, Stderr: &logs,
			})
			require.NoError(t, err)
			require.Empty(t, rows)
			require.Contains(t, logs.String(), "deferring PR watch")
		})
	}
}

func TestExternalWatcherCheckTimeoutIsolatesSameNumberIssue(t *testing.T) {
	created := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	c, github, _ := client(t)
	db := NewMockStore(t)
	external := externalWatchRun()
	local := *external
	local.RunID, local.SourceRepository, local.Approval, local.PRNumber = fixtureRunID(13), "", nil, nil
	var issueCalls [][]string
	notifier := &LiveNotifier{Notifications: runnotify.Notifier{GH: func(args []string) gh.Result {
		issueCalls = append(issueCalls, args)
		return gh.Result{}
	}}}
	var issueReads []string
	deps := PassDependencies{DB: db, Fetch: c, Notifier: notifier, Now: func() time.Time { return created.Add(15 * time.Minute) },
		Stderr: &bytes.Buffer{}, FetchIssueContract: func(repo string, issue int) (string, string, error) {
			issueReads = append(issueReads, fmt.Sprintf("%s#%d", repo, issue))
			return "", "", nil
		}}
	realityReads(t, github, externalWatchData(created), "[[]]", threadPage(t, []any{}, false, nil), 0, "[]", "abc")
	db.EXPECT().ListPRWatchRuns().Return([]*store.WatcherRun{external, &local}, nil).Once()
	db.EXPECT().RecordIssueLabelProjectionObservation(external.RunID, external.Status, 45, external.Branch, mock.Anything, mock.Anything).Return(external, true, nil).Once()
	reason := "no checks reported 15 minutes after PR creation; enable workflows on the work repository and verify they run on this PR"
	blocked := *external
	blocked.Status, blocked.BlockReason = "blocked", &reason
	db.EXPECT().MarkBlocked(external.RunID, reason, mock.Anything, []string{external.Status}).Return(&blocked, nil).Once()
	localReason := "PR watcher cannot verify a run without pr_number"
	localBlocked := local
	localBlocked.Status, localBlocked.BlockReason = "blocked", &localReason
	db.EXPECT().MarkBlocked(local.RunID, localReason, mock.Anything, []string{local.Status}).Return(&localBlocked, nil).Once()
	rows, err := CheckOnce(deps)
	require.NoError(t, err)
	require.Equal(t, []*store.WatcherRun{&blocked, &localBlocked}, rows)
	require.Empty(t, issueReads)
	require.Equal(t, [][]string{{"issue", "comment", "12", "--repo", "o/r", "--body", runnotify.BlockedCommentBody(localReason, local.RunID)}}, issueCalls)
}

func TestExternalMergeUsesOnlyRecordedWorkPR(t *testing.T) {
	run := externalWatchRun()
	for _, base := range []string{"main", "retargeted"} {
		t.Run(base, func(t *testing.T) {
			g := NewMockMergeGitHub(t)
			pr := mergePull()
			objectOrEmpty(pr.Get("base")).Set("ref", base)
			objectOrEmpty(objectOrEmpty(pr.Get("base")).Get("repo")).Set("full_name", "O/R")
			objectOrEmpty(objectOrEmpty(pr.Get("head")).Get("repo")).Set("full_name", "O/R")
			pr.Set("url", "https://api.github.com/repos/O/R/pulls/45")
			expectMergeRead(t, g, "repos/o/r/pulls/45", false, pr)
			c := &MergeClient{GitHub: g}
			if base != "main" {
				facts, err := c.ObserveMerge(run)
				require.NoError(t, err)
				require.Equal(t, "pr_coordinates_mismatch", facts.Outcome)
				return
			}
			db := NewMockStore(t)
			done := *run
			done.Status = "done"
			db.EXPECT().ListMergeReconciliationRuns().Return([]*store.WatcherRun{run}, nil).Once()
			db.EXPECT().CompleteObservedMerge(run, 45, mock.MatchedBy(func(facts *store.MergeObservation) bool {
				return facts.Outcome == "merged" && facts.HeadSHA == strings.Repeat("a", 40) && facts.BaseBranch == "main"
			})).Return(&done, nil).Once()
			rows, err := ReconcileMerges(db, map[string]config.Repository{"o/r": {Enabled: true}}, c, nil, &bytes.Buffer{})
			require.NoError(t, err)
			require.Equal(t, []*store.WatcherRun{&done}, rows)
		})
	}
}

func TestExternalWatcherRecoveryPrompt(t *testing.T) {
	run := externalWatchRun()
	r := prdata.PRReality{PRNumber: "45", BaseBranch: "main", HeadBranch: run.Branch}
	b := testPrompts()
	conflict, err := b.BuildConflict(run, r, "/work/.worktrees/12-external", "main")
	require.NoError(t, err)
	validation, err := b.BuildValidation(run, r, nil)
	require.NoError(t, err)
	require.Contains(t, validation, "ask the user on work PR #45 in o/r")
	for _, prompt := range []string{conflict, validation} {
		require.Contains(t, prompt, "run "+run.RunID)
		require.Contains(t, prompt, "Approved title\n\nReplacement instructions")
		require.Contains(t, prompt, "Keep the assigned repository and base")
		require.NotContains(t, prompt, "Original issue text")
		require.NotContains(t, prompt, "comment on the issue")
		require.NotContains(t, prompt, "o/r#12")
	}
}

func TestExternalMergeAndWorktreeCleanupCallOnlyWorkPR(t *testing.T) {
	dir := watcherCheckout(t)
	git := func(args ...string) string {
		t.Helper()
		output, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		require.NoError(t, err, string(output))
		return strings.TrimSpace(string(output))
	}
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "fixture")
	run := externalWatchRun()
	run.Branch, run.WorktreeBasename = "feat/12-external", "12-external"
	worktree := filepath.Join(dir, ".worktrees", run.WorktreeBasename)
	git("worktree", "add", "-b", run.Branch, worktree)
	head := git("rev-parse", run.Branch)
	pr := mergePull()
	objectOrEmpty(pr.Get("head")).Set("ref", run.Branch)
	objectOrEmpty(pr.Get("head")).Set("sha", head)

	db, github := newWatcherTestSession(t), NewMockMergeGitHub(t)
	observer := &MergeClient{GitHub: github}
	expectMergeRead(t, github, "repos/o/r/pulls/45", false, pr)
	expectMergeRead(t, github, "repos/o/r/pulls/45", false, pr)
	done := *run
	done.Status = "done"
	done.Metadata.WorkspaceClose = &store.WorkspaceClose{State: "absent"}
	db.MockStore.EXPECT().ListMergeReconciliationRuns().Return([]*store.WatcherRun{run}, nil).Once()
	db.MockStore.EXPECT().CompleteObservedMerge(run, 45, mock.MatchedBy(func(facts *store.MergeObservation) bool {
		return facts.Outcome == "merged" && facts.HeadSHA == head
	})).Return(&done, nil).Once()
	db.MockStore.EXPECT().ListPRWatchRuns().Return(nil, nil).Once()
	db.MockCleanupStore.EXPECT().ListFinishedWorkspaceRuns().Return(nil, nil).Once()
	db.MockCleanupStore.EXPECT().ListWorktreeCleanupRuns().Return([]*store.WatcherRun{&done}, nil).Once()
	db.MockCleanupStore.EXPECT().CleanupFinishedWorktree(&done, mock.Anything).RunAndReturn(func(_ *store.WatcherRun, prepare func(*store.WatcherRun) (store.WorktreeCleanup, func() store.WorktreeCleanup)) error {
		intent, action := prepare(&done)
		require.NotNil(t, action, "%+v", intent)
		require.Equal(t, "removed", action().Outcome)
		return nil
	}).Once()
	db.MockStore.EXPECT().Close().Once()
	path := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf(`{"repositories":[{"full_name":"o/r","workspace_root":%q,"default_branch":"main","main_checkout_path":%q}]}`, dir, dir)), 0600))
	require.Equal(t, worktree, cleanup.ResolveWorktree(&done, map[string]config.Repository{"o/r": {WorkspaceRoot: dir}}))
	var output, logs bytes.Buffer
	code := RunWatcher([]string{"--config", path}, dir, WatcherDependencies{Open: db.open, Merge: observer}, &output, &logs)
	require.Zero(t, code, logs.String())
	require.NoDirExists(t, worktree)
}
