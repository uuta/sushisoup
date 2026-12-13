package cleanup

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/store"
	"github.com/uuta/sushisoup/internal/worktree"
)

type MergeObserver interface {
	ObserveMerge(*store.WatcherRun) (*store.MergeObservation, error)
}

// SweepFinishedWorktrees follows the Herdr sweep and never gates merge completion.
func SweepFinishedWorktrees(ctx context.Context, db Store, repos map[string]config.Repository, observer MergeObserver, stderr io.Writer, child []string) {
	warn := func(err error) { fmt.Fprintf(stderr, "WARN: finished worktree cleanup: %s\n", err) }
	runs, err := db.ListWorktreeCleanupRuns()
	if err != nil {
		warn(err)
		return
	}
	for _, run := range runs {
		err := db.CleanupFinishedWorktree(run, func(current *store.WatcherRun) (store.WorktreeCleanup, func() store.WorktreeCleanup) {
			path := ResolveWorktree(current, repos)
			result := store.WorktreeCleanup{Path: path, Outcome: "retained"}
			retain := func(reason string) (store.WorktreeCleanup, func() store.WorktreeCleanup) {
				result.Reason = reason
				return result, nil
			}
			repo, ok := repos[current.Repository]
			if !ok || !repo.Enabled {
				return retain("repository is not enabled or configured")
			}
			_, err := os.Stat(path)
			if os.IsNotExist(err) {
				result.Outcome = "absent"
				result.Reason = "recorded worktree path does not exist"
				return result, nil
			}
			if err != nil {
				return retain("cannot inspect recorded worktree path: " + err.Error())
			}

			state := workspaceCloseState(current)
			if state != "closed" && state != "absent" {
				return retain("Herdr workspace closure is not confirmed")
			}
			if current.PRNumber == nil {
				return retain("run has no recorded PR")
			}
			facts, err := observer.ObserveMerge(current)
			if err != nil {
				return retain("cannot verify GitHub merge: " + err.Error())
			}
			if facts.Outcome != "merged" {
				return retain("GitHub merge not verified: " + facts.Outcome)
			}
			// The intent retains the PR head required for any successful deletion.
			result.HeadSHA = facts.HeadSHA
			return result, func() store.WorktreeCleanup {
				removed, err := worktree.RemoveContext(ctx, repo, path, current.Branch, facts.HeadSHA, child)
				result.StoppedProcesses = &removed.StoppedProcesses
				result.RemainingProcesses = &removed.RemainingProcesses
				if removed.HeadSHA != "" {
					result.HeadSHA = removed.HeadSHA
				}
				if err != nil {
					result.Reason = err.Error()
					return result
				}
				result.Outcome = "removed"
				return result
			}
		})
		if err != nil {
			warn(err)
		}
	}
}

// ResolveWorktree uses the recorded basename and the current repository snapshot.
func ResolveWorktree(run *store.WatcherRun, repos map[string]config.Repository) string {
	repo, ok := repos[run.Repository]
	if !ok {
		return ""
	}
	return strings.TrimRight(repo.WorkspaceRoot, "/") + "/.worktrees/" + run.WorktreeBasename
}

func workspaceCloseState(run *store.WatcherRun) string {
	if marker := run.Metadata.WorkspaceClose; marker != nil {
		return marker.State
	}
	return ""
}
