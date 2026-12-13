package cleanup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func TestFinishedWorktreeSweepRefusals(t *testing.T) {
	for _, scenario := range []string{"unmerged", "github_error", "herdr_open", "herdr_mismatch", "no_pr", "disabled", "missing_config", "removal_error", "absent", "absent_herdr_open", "absent_no_pr"} {
		t.Run(scenario, func(t *testing.T) {
			db := NewMockStore(t)
			observer := NewMockMergeObserver(t)
			run := pyjson.O("repository_full_name", "o/r", "github_issue_number", 1, "worktree_basename", "1", "branch_name", "feat/1", "pr_number", 7, "status", "done", "metadata", pyjson.O("herdr_workspace_close", pyjson.O("state", "closed")))
			repos := map[string]config.Repository{"o/r": {Enabled: true, WorkspaceRoot: t.TempDir(), DefaultBranch: "main"}}
			absent := strings.HasPrefix(scenario, "absent")
			if !absent {
				require.NoError(t, os.MkdirAll(filepath.Join(repos["o/r"].WorkspaceRoot, ".worktrees", "1"), 0755))
			}
			reason := ""
			switch scenario {
			case "absent", "absent_herdr_open", "absent_no_pr":
				reason = "recorded worktree path does not exist"
				if scenario == "absent_herdr_open" {
					run.Set("metadata", pyjson.O())
				}
				if scenario == "absent_no_pr" {
					run.Set("pr_number", nil)
				}
			case "herdr_open":
				run.Set("metadata", pyjson.O())
				reason = "Herdr workspace closure"
			case "herdr_mismatch":
				run.Set("metadata", pyjson.O("herdr_workspace_close", pyjson.O("state", "mismatch")))
				reason = "Herdr workspace closure"
			case "no_pr":
				run.Set("pr_number", nil)
				reason = "no recorded PR"
			case "disabled":
				r := repos["o/r"]
				r.Enabled = false
				repos["o/r"] = r
				reason = "not enabled or configured"
			case "missing_config":
				delete(repos, "o/r")
				reason = "not enabled or configured"
			case "github_error":
				observer.EXPECT().ObserveMerge(fixtureMatch[*store.WatcherRun](run)).Return(nil, errors.New("offline")).Once()
				reason = "offline"
			case "unmerged":
				observer.EXPECT().ObserveMerge(fixtureMatch[*store.WatcherRun](run)).Return(fixtureAs[store.MergeObservation](pyjson.O("outcome", "not_merged")), nil).Once()
				reason = "not_merged"
			case "removal_error":
				observer.EXPECT().ObserveMerge(fixtureMatch[*store.WatcherRun](run)).Return(fixtureAs[store.MergeObservation](pyjson.O("outcome", "merged", "head_sha", "0123456789012345678901234567890123456789")), nil).Once()
				reason = "resolve main checkout"
			}
			db.EXPECT().ListWorktreeCleanupRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
			db.EXPECT().CleanupFinishedWorktree(fixtureMatch[*store.WatcherRun](run), mock.Anything).RunAndReturn(func(_ *store.WatcherRun, f func(*store.WatcherRun) (store.WorktreeCleanup, func() store.WorktreeCleanup)) error {
				result, action := f(fixtureAs[store.WatcherRun](run))
				if action != nil {
					result = action()
				}
				if absent {
					require.Nil(t, action, "absent paths must not reserve a destructive action")
					require.Equal(t, "absent", fixtureJSON(result).Get("outcome"))
				} else {
					require.Equal(t, "retained", fixtureJSON(result).Get("outcome"))
				}
				require.Contains(t, pyjson.Str(fixtureJSON(result).Get("reason")), reason)
				return nil
			}).Once()
			var logs bytes.Buffer
			SweepFinishedWorktrees(context.Background(), db, repos, observer, &logs, nil)
			require.Empty(t, logs.String())
		})
	}
}

func TestFinishedWorktreeSweepDBFailureIsBestEffort(t *testing.T) {
	db := NewMockStore(t)
	run := pyjson.O("run_id", "example")
	db.EXPECT().ListWorktreeCleanupRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run, run}), nil).Once()
	db.EXPECT().CleanupFinishedWorktree(fixtureMatch[*store.WatcherRun](run), mock.Anything).Return(errors.New("DB unavailable")).Twice()
	var logs bytes.Buffer
	SweepFinishedWorktrees(context.Background(), db, nil, nil, &logs, nil)
	require.Contains(t, logs.String(), "DB unavailable")
}

func TestFinishedWorktreeSweepStopsProcessAndRecordsCount(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, "main")
	require.NoError(t, os.MkdirAll(main, 0755))
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	git(main, "init", "-b", "main")
	git(main, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")
	repo := config.Repository{Enabled: true, WorkspaceRoot: root, DefaultBranch: "main", MainCheckoutPath: main}
	wt := repo.Worktree(1)
	git(main, "worktree", "add", "-b", "feat/1", wt)
	head := git(wt, "rev-parse", "HEAD")
	child := exec.Command("sh", "-c", "printf ready; exec sleep 60")
	child.Dir = wt
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdout, err := child.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, child.Start())
	exited := make(chan struct{})
	go func() { _ = child.Wait(); close(exited) }()
	t.Cleanup(func() { _ = child.Process.Kill(); <-exited })
	_, err = io.ReadFull(stdout, make([]byte, 5))
	require.NoError(t, err)
	run := pyjson.O("repository_full_name", "o/r", "github_issue_number", 1, "worktree_basename", "1", "branch_name", "feat/1", "pr_number", 7, "status", "done", "metadata", pyjson.O("herdr_workspace_close", pyjson.O("state", "closed")))
	db, observer := NewMockStore(t), NewMockMergeObserver(t)
	db.EXPECT().ListWorktreeCleanupRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
	observer.EXPECT().ObserveMerge(fixtureMatch[*store.WatcherRun](run)).Return(fixtureAs[store.MergeObservation](pyjson.O("outcome", "merged", "head_sha", head)), nil).Once()
	db.EXPECT().CleanupFinishedWorktree(fixtureMatch[*store.WatcherRun](run), mock.Anything).RunAndReturn(func(_ *store.WatcherRun, prepare func(*store.WatcherRun) (store.WorktreeCleanup, func() store.WorktreeCleanup)) error {
		_, action := prepare(fixtureAs[store.WatcherRun](run))
		require.NotNil(t, action)
		result := action()
		require.Equal(t, "removed", fixtureJSON(result).Get("outcome"), "cleanup reason: %v", result.Reason)
		require.Equal(t, head, fixtureJSON(result).Get("head_sha"))
		require.Equal(t, 1, *result.StoppedProcesses)
		require.Equal(t, 0, *result.RemainingProcesses)
		require.NoDirExists(t, wt)
		return nil
	}).Once()
	var logs bytes.Buffer
	SweepFinishedWorktrees(context.Background(), db, map[string]config.Repository{"o/r": repo}, observer, &logs, nil)
	require.Empty(t, logs.String())
}
func TestResolveWorktreeSnapshot(t *testing.T) {
	run := pyjson.O("repository_full_name", "o/r", "worktree_basename", "12")
	require.Empty(t, ResolveWorktree(fixtureAs[store.WatcherRun](run), nil))
	require.Empty(t, ResolveWorktree(fixtureAs[store.WatcherRun](run), map[string]config.Repository{"other/repo": {WorkspaceRoot: "/wrong"}}))
	require.Equal(t, "/explicit config/.worktrees/12", ResolveWorktree(fixtureAs[store.WatcherRun](run), map[string]config.Repository{"o/r": {WorkspaceRoot: "/explicit config///"}}))
}

func TestWorktreeSweepPassesContextAndChildEnvironmentToRemoval(t *testing.T) {
	for _, tc := range []struct {
		name       string
		canceled   bool
		wantReason string
	}{
		{name: "child environment", wantReason: "child env reached git"},
		{name: "canceled context", canceled: true, wantReason: "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			repo := config.Repository{Enabled: true, WorkspaceRoot: root, MainCheckoutPath: root, DefaultBranch: "main"}
			wt := repo.Worktree(1)
			require.NoError(t, os.MkdirAll(wt, 0700))
			bin := t.TempDir()
			marker := filepath.Join(bin, "called")
			script := "#!/bin/sh\nprintf ran > \"$CLEANUP_MARKER\"\nprintf 'child env reached git' >&2\nexit 1\n"
			require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700))
			env := []string{"PATH=" + bin, "CLEANUP_MARKER=" + marker}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			run := pyjson.O("repository_full_name", "o/r", "worktree_basename", "1", "branch_name", "feat/1", "pr_number", 7, "metadata", pyjson.O("herdr_workspace_close", pyjson.O("state", "closed")))
			db, observer := NewMockStore(t), NewMockMergeObserver(t)
			db.EXPECT().ListWorktreeCleanupRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
			head := strings.Repeat("a", 40)
			observer.EXPECT().ObserveMerge(fixtureMatch[*store.WatcherRun](run)).Return(fixtureAs[store.MergeObservation](pyjson.O("outcome", "merged", "head_sha", head)), nil).Once()
			db.EXPECT().CleanupFinishedWorktree(fixtureMatch[*store.WatcherRun](run), mock.Anything).RunAndReturn(func(_ *store.WatcherRun, prepare func(*store.WatcherRun) (store.WorktreeCleanup, func() store.WorktreeCleanup)) error {
				intent, action := prepare(fixtureAs[store.WatcherRun](run))
				require.Equal(t, head, fixtureJSON(intent).Get("head_sha"))
				require.NoFileExists(t, marker)
				require.NotNil(t, action)
				if tc.canceled {
					cancel()
				}
				result := action()
				require.Equal(t, "retained", fixtureJSON(result).Get("outcome"))
				require.Contains(t, pyjson.Str(fixtureJSON(result).Get("reason")), tc.wantReason)
				require.DirExists(t, wt)
				return nil
			}).Once()
			SweepFinishedWorktrees(ctx, db, map[string]config.Repository{"o/r": repo}, observer, io.Discard, env)
			if tc.canceled {
				require.NoFileExists(t, marker)
			} else {
				require.FileExists(t, marker)
			}
		})
	}
}
