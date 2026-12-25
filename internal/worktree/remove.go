package worktree

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/uuta/sushisoup/internal/config"
)

type Removal struct {
	HeadSHA            string
	StoppedProcesses   int
	RemainingProcesses int
}

// Remove deletes only a registered issue worktree and its matching local branch.
// The caller must first verify the merged PR head and confirmed Herdr closure.
func Remove(repo config.Repository, recordedPath, branch, mergedHead string, environment []string) (Removal, error) {
	return RemoveContext(context.Background(), repo, recordedPath, branch, mergedHead, environment)
}

func RemoveContext(ctx context.Context, repo config.Repository, recordedPath, branch, mergedHead string, environment []string) (Removal, error) {
	return removeWithProcessScan(ctx, repo, recordedPath, branch, mergedHead, func() (map[int]processInfo, error) {
		return processDirectoriesWithEnvironment(ctx, environment)
	}, environment)
}

// RemoveWithProcessReader lets tests supply lsof and ps output in memory while
// exercising the same parsing, process protection, and Git removal as Remove.
func RemoveWithProcessReader(repo config.Repository, recordedPath, branch, mergedHead string, read func(string, ...string) ([]byte, error)) (Removal, error) {
	return removeWithProcessScan(context.Background(), repo, recordedPath, branch, mergedHead, func() (map[int]processInfo, error) {
		return readProcessDirectories(read)
	}, nil)
}

func removeWithProcessScan(ctx context.Context, repo config.Repository, recordedPath, branch, mergedHead string, scan func() (map[int]processInfo, error), environment []string) (Removal, error) {
	return remove(ctx, repo, recordedPath, branch, mergedHead, func(target string) (int, int, error) {
		return terminateProcesses(target, 10*time.Second, time.Second, scan, syscall.Kill)
	}, environment)
}

func remove(ctx context.Context, repo config.Repository, recordedPath, branch, mergedHead string, stop func(string) (int, int, error), environment []string) (result Removal, err error) {
	if recordedPath == "" || repo.WorkspaceRoot == "" || branch == "" || branch == repo.DefaultBranch || len(mergedHead) != 40 || strings.Trim(mergedHead, "0123456789abcdef") != "" {
		return result, fmt.Errorf("invalid cleanup coordinates")
	}
	target, err := filepath.EvalSymlinks(recordedPath)
	if err != nil {
		return result, fmt.Errorf("resolve recorded worktree: %w", err)
	}
	root, err := filepath.EvalSymlinks(filepath.Join(repo.WorkspaceRoot, ".worktrees"))
	if err != nil {
		return result, fmt.Errorf("resolve worktree root: %w", err)
	}
	main, err := filepath.EvalSymlinks(repo.MainCheckout())
	if err != nil {
		return result, fmt.Errorf("resolve main checkout: %w", err)
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || target == main {
		return result, fmt.Errorf("recorded path is outside the worktree root or is the main checkout")
	}
	run := func(dir string, args ...string) (string, error) {
		r := RunGitContext(ctx, environment, dir, args...)
		if r.Code != 0 {
			return "", fmt.Errorf("git %s failed: %s", strings.Join(args, " "), strings.TrimSpace(r.Err))
		}
		return strings.TrimSpace(r.Out), nil
	}
	validate := func() error {
		// -z avoids quoted/escaped paths. The first entry is Git's primary checkout.
		listed, err := run(main, "worktree", "list", "--porcelain", "-z")
		if err != nil {
			return err
		}
		registered := false
		for i, entry := range strings.Split(listed, "\x00\x00") {
			fields := strings.Split(entry, "\x00")
			if len(fields) == 0 || !strings.HasPrefix(fields[0], "worktree ") {
				continue
			}
			path, e := filepath.EvalSymlinks(strings.TrimPrefix(fields[0], "worktree "))
			if e != nil || path != target {
				continue
			}
			if i == 0 {
				return fmt.Errorf("refusing primary checkout")
			}
			for _, field := range fields {
				if field == "locked" || strings.HasPrefix(field, "locked ") {
					return fmt.Errorf("worktree is locked")
				}
				if field == "branch refs/heads/"+branch {
					registered = true
				}
			}
		}
		if !registered {
			return fmt.Errorf("recorded path is not registered on the run branch")
		}
		head, err := run(target, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		result.HeadSHA = head
		if head != mergedHead {
			return fmt.Errorf("local HEAD differs from merged PR head")
		}
		// Status trusts these index flags and can hide uncommitted file contents.
		// Refuse both flags, including sparse checkouts, without modifying the index.
		indexed, err := run(target, "ls-files", "-v", "-z")
		if err != nil {
			return err
		}
		for _, entry := range strings.Split(indexed, "\x00") {
			if entry == "" {
				continue
			}
			tag := entry[0]
			if tag == 'S' || (tag >= 'a' && tag <= 'z') {
				return fmt.Errorf("tracked index flags may hide changes (assume-unchanged or skip-worktree): %s", entry)
			}
		}
		// Include all untracked files and dirty submodules; ignored files may be removed.
		status, err := run(target, "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=none")
		if err != nil {
			return err
		}
		if status != "" {
			return fmt.Errorf("uncommitted changes or untracked files: %s", status)
		}
		return nil
	}
	if err := validate(); err != nil {
		return result, err
	}
	// Stop processes only after every deletion condition has passed.
	result.StoppedProcesses, result.RemainingProcesses, err = stop(target)
	if err != nil {
		return result, fmt.Errorf("stop worktree processes (%d remaining): %w", result.RemainingProcesses, err)
	}
	// Shutdown handlers may have written files or changed Git state.
	if err := validate(); err != nil {
		return result, fmt.Errorf("worktree changed during process shutdown: %w", err)
	}
	// All safety conditions have passed. Force is only for ignored build/log files.
	if _, err = run(main, "worktree", "remove", "--force", target); err != nil {
		return result, err
	}
	// Compare-and-delete protects a branch moved after worktree removal, including
	// squash merges where branch -d would reject the already verified PR head.
	if _, err = run(main, "update-ref", "-d", "refs/heads/"+branch, result.HeadSHA); err != nil {
		return result, fmt.Errorf("worktree removed; local branch retained: %w", err)
	}
	return result, nil
}
