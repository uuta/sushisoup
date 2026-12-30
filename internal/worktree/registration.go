package worktree

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/pathutil"
)

type worktreeEntry struct {
	path, branch string
	locked       bool
}

func listWorktrees(git gitCommand, main string) ([]worktreeEntry, error) {
	// NUL separators preserve paths verbatim, including spaces and newlines.
	listed := git(main, "worktree", "list", "--porcelain", "-z")
	if listed.Code != 0 {
		return nil, fmt.Errorf("git worktree list failed in %s: %s", main, strings.TrimSpace(listed.Err))
	}
	var entries []worktreeEntry
	for _, record := range strings.Split(listed.Out, "\x00\x00") {
		fields := strings.Split(record, "\x00")
		path, ok := strings.CutPrefix(fields[0], "worktree ")
		if !ok {
			continue
		}
		entry := worktreeEntry{path: path}
		for _, field := range fields[1:] {
			key, value, _ := strings.Cut(field, " ")
			switch key {
			case "branch":
				entry.branch = value
			case "locked":
				entry.locked = true
			}
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// CancellationPath returns a verified linked checkout, or an empty path when
// the run's checkout is absent. It performs only local, read-only Git checks.
func CancellationPath(repo config.Repository, basename, branch, recorded string, environment []string) (string, error) {
	if basename == "" || basename == "." || basename == ".." || filepath.Base(basename) != basename || branch == "" {
		return "", fmt.Errorf("invalid run worktree coordinates")
	}
	root, err := pathutil.RealPath(filepath.Join(repo.WorkspaceRoot, ".worktrees"))
	if err != nil {
		return "", err
	}
	target := filepath.Join(root, basename)
	if recorded == "" {
		return "", fmt.Errorf("no worktree path was recorded for the run")
	}
	// The launcher recorded the canonical path at assignment time. Resolving
	// it again would let a replaced parent symlink redirect the binding.
	if recorded != target {
		return "", fmt.Errorf("the configured worktree path differs from the recorded checkout; use the run's repositories config")
	}
	info, err := os.Lstat(target)
	absent := errors.Is(err, os.ErrNotExist)
	if err != nil && !absent {
		return "", err
	}
	main := repo.MainCheckout()
	if absent {
		if _, err := os.Stat(main); errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
	}
	environment = gittext.CheckoutEnvironment(environment)
	git := func(dir string, args ...string) gh.Result {
		return RunGit(environment, dir, args...)
	}
	listed, err := listWorktrees(git, main)
	if err != nil {
		return "", err
	}
	if len(listed) == 0 {
		return "", fmt.Errorf("configured checkout has no Git worktree records")
	}
	ref := "refs/heads/" + branch
	registered := false
	for i, entry := range listed {
		path, err := pathutil.RealPath(entry.path)
		if err != nil {
			return "", err
		}
		if entry.branch == ref && path != target {
			return "", fmt.Errorf("the run branch is checked out at a different path; use the run's repositories config")
		}
		registered = registered || i > 0 && path == target && entry.branch == ref
	}

	if absent {
		return "", nil
	}
	gitFile := filepath.Join(target, ".git")
	marker, err := os.Lstat(gitFile)
	if !info.IsDir() || !registered || err != nil || !marker.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not the run's registered linked checkout", target)
	}
	if err := verifyLinkedCheckout(git, main, target, gitFile, ref); err != nil {
		return "", err
	}
	return target, nil
}

func verifyLinkedCheckout(git gitCommand, main, target, gitFile, ref string) error {
	mainCommon := git(main, "rev-parse", "--path-format=absolute", "--git-common-dir")
	common := git(target, "rev-parse", "--path-format=absolute", "--git-common-dir")
	top := git(target, "rev-parse", "--show-toplevel")
	head := git(target, "symbolic-ref", "HEAD")
	admin := git(target, "rev-parse", "--absolute-git-dir")
	if mainCommon.Code != 0 || common.Code != 0 || top.Code != 0 || head.Code != 0 || admin.Code != 0 ||
		mainCommon.Out != common.Out || top.Out != target+"\n" || head.Out != ref+"\n" || admin.Out == common.Out {
		return fmt.Errorf("%q does not match the run's Git checkout and branch", target)
	}
	adminDir := strings.TrimSuffix(admin.Out, "\n")
	raw, err := os.ReadFile(filepath.Join(adminDir, "gitdir"))
	if err != nil {
		return fmt.Errorf("read linked worktree registration: %w", err)
	}
	backlink := strings.TrimSuffix(string(raw), "\n")
	if !filepath.IsAbs(backlink) {
		backlink = filepath.Join(adminDir, backlink)
	}
	if path, err := filepath.EvalSymlinks(backlink); err != nil || path != gitFile {
		return fmt.Errorf("Git worktree registration does not point back to %q", gitFile)
	}
	return nil
}
