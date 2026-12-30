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

func TestExternalWatcherCheckGrace(t *testing.T) {
	created := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                       string
		elapsed                    time.Duration
		failedRead, check, expired bool
	}{
		{name: "waiting", elapsed: 14 * time.Minute},
		{name: "confirmed-empty", elapsed: 15 * time.Minute, expired: true},
		{name: "late-check", elapsed: 14 * time.Minute, check: true},
		{name: "failed-read", elapsed: 16 * time.Minute, failedRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, github, _ := client(t)
			data := realityData()
			data.Set("baseRefName", "main")
			data.Set("createdAt", created.Format(time.RFC3339))
			if tc.failedRead {
				expect(github, realityArgs, 0, jsonText(t, data), "")
				expect(github, inlineArgs, 0, "[[]]", "")
				expect(github, threadArgs(""), 0, threadPage(t, []any{}, false, nil), "")
				expect(github, checkArgs(true), 2, "", "server disconnected")
			} else {
				checks := "[]"
				if tc.check {
					data.Set("statusCheckRollup", []any{pyjson.O("name", "test", "detailsUrl", jobURL)})
					checks = rawCheck("pass")
				}
				realityReads(t, github, data, "[[]]", threadPage(t, []any{}, false, nil), 0, checks, "abc")
			}
			run := externalWatchRun()
			db := NewMockStore(t)
			if tc.expired || tc.failedRead {
				db.EXPECT().ListPRWatchRuns().Return([]*store.WatcherRun{run}, nil).Once()
			}
			var logs bytes.Buffer
			deps := PassDependencies{DB: db, Fetch: c, Now: func() time.Time { return created.Add(tc.elapsed) },
				Stderr: &logs, Notifier: &LiveNotifier{Notifications: runnotify.Notifier{GH: func([]string) gh.Result {
					t.Fatal("external watcher attempted a blocked issue notification")
					return gh.Result{}
				}}},
				FetchIssueContract: func(string, int) (string, string, error) {
					t.Fatal("external watcher attempted to read an issue contract")
					return "", "", nil
				},
			}
			if tc.expired {
				db.EXPECT().RecordIssueLabelProjectionObservation(run.RunID, run.Status, 45, run.Branch, mock.Anything, mock.Anything).Return(run, true, nil).Once()
			}
			if tc.expired {
				reason := "no checks reported 15 minutes after PR creation; enable workflows on the work repository and verify they run on this PR"
				blocked := *run
				blocked.Status, blocked.BlockReason = "blocked", &reason
				db.EXPECT().MarkBlocked(run.RunID, reason, mock.Anything, []string{run.Status}).Return(&blocked, nil).Once()
				rows, err := CheckOnce(deps)
				require.NoError(t, err)
				require.Equal(t, []*store.WatcherRun{&blocked}, rows)
				return
			}
			if tc.failedRead {
				rows, err := CheckOnce(deps)
				require.NoError(t, err)
				require.Empty(t, rows)
				require.Contains(t, logs.String(), "deferring PR watch")
				return
			}
			// Independently drive the existing CI/review stages with the real
			// decoded observation, isolating GitHub from unrelated watcher reads.
			reality, err := c.FetchPRReality("o/r", 45, 4)
			require.NoError(t, err)
			require.True(t, reality.RollupKnown)
			require.Equal(t, tc.check, reality.RollupHasChecks)
			require.Equal(t, tc.check, reality.CIGreen)
			s := newReconcileState(run, reality, db, nil, deps.Notifier, &logs)
			s.now = deps.Now
			_, stop, err := s.externalChecks()
			require.NoError(t, err)
			require.False(t, stop)
			require.Equal(t, tc.check, s.reality.CIGreen)
		})
	}
}

func TestExternalMergeUsesOnlyRecordedWorkPR(t *testing.T) {
	run := externalWatchRun()
	for _, base := range []string{"main", "retargeted"} {
		t.Run(base, func(t *testing.T) {
			g := NewMockMergeGitHub(t)
			pr := mergePull()
			objectOrEmpty(pr.Get("base")).Set("ref", base)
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
