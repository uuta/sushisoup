package worktree

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
)

func TestCancellationPathBindsCheckoutOnDisk(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo := config.Repository{WorkspaceRoot: root, DefaultBranch: "main"}
	main := repo.MainCheckout()
	tree := repo.Worktree(1)
	path, err := CancellationPath(repo, "1", "feat/1", tree, nil)
	require.NoError(t, err)
	require.Empty(t, path, "the repository and worktree may both be unprepared")

	require.NoError(t, os.Mkdir(main, 0700))
	git := func(dir string, args ...string) string {
		t.Helper()
		r := RunGit(nil, dir, args...)
		require.Zero(t, r.Code, r.Err)
		return strings.TrimSuffix(r.Out, "\n")
	}
	git(main, "init", "-b", "main")
	git(main, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")

	path, err = CancellationPath(repo, "1", "feat/1", tree, nil)
	require.NoError(t, err)
	require.Empty(t, path, "no worktree has been created")

	git(main, "worktree", "add", "-b", "feat/1", tree)
	path, err = CancellationPath(repo, "1", "feat/1", "", nil)
	require.ErrorContains(t, err, "no worktree path was recorded")
	require.Empty(t, path, "a valid checkout is not by itself a run binding")
	admin := git(tree, "rev-parse", "--absolute-git-dir")
	common := git(tree, "rev-parse", "--path-format=absolute", "--git-common-dir")
	path, err = CancellationPath(repo, "1", "feat/1", tree, nil)
	require.NoError(t, err)
	require.Equal(t, tree, path)

	saved := tree + "-saved"
	require.NoError(t, os.Rename(tree, saved))
	path, err = CancellationPath(repo, "1", "feat/1", tree, nil)
	require.NoError(t, err)
	require.Empty(t, path, "a stale Git registration is not a checkout on disk")

	require.NoError(t, os.Mkdir(tree, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "unrelated"), []byte("keep"), 0600))
	env := append(os.Environ(), "GIT_DIR="+admin, "GIT_COMMON_DIR="+common, "GIT_WORK_TREE="+tree)
	path, err = CancellationPath(repo, "1", "feat/1", tree, env)
	require.ErrorContains(t, err, "not the run's registered linked checkout")
	require.Empty(t, path)
}

func TestCancellationPathRefusesRedirectedAssignment(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	assigned := config.Repository{WorkspaceRoot: filepath.Join(root, "assigned"), DefaultBranch: "main"}
	other := config.Repository{WorkspaceRoot: filepath.Join(root, "other"), DefaultBranch: "main"}
	git := func(dir string, args ...string) {
		t.Helper()
		r := RunGit(nil, dir, args...)
		require.Zero(t, r.Code, r.Err)
	}
	for _, repo := range []config.Repository{assigned, other} {
		main := repo.MainCheckout()
		require.NoError(t, os.MkdirAll(main, 0700))
		git(main, "init", "-b", "main")
		git(main, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")
		git(main, "worktree", "add", "-b", "feat/1", repo.Worktree(1))
	}

	alias := assigned
	alias.WorkspaceRoot = filepath.Join(root, "alias")
	require.NoError(t, os.Symlink(assigned.WorkspaceRoot, alias.WorkspaceRoot))
	path, err := CancellationPath(alias, "1", "feat/1", assigned.Worktree(1), nil)
	require.NoError(t, err)
	require.Equal(t, assigned.Worktree(1), path)

	require.NoError(t, os.Rename(assigned.WorkspaceRoot, filepath.Join(root, "saved")))
	require.NoError(t, os.Symlink(other.WorkspaceRoot, assigned.WorkspaceRoot))
	path, err = CancellationPath(assigned, "1", "feat/1", assigned.Worktree(1), nil)
	require.ErrorContains(t, err, "differs from the recorded checkout")
	require.Empty(t, path)
}
