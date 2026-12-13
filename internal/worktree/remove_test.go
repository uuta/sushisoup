package worktree

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
)

func TestRemove(t *testing.T) {
	for _, scenario := range []string{"clean", "shutdown_tracked", "shutdown_untracked", "kill", "termination_failure", "ignored", "tracked", "untracked", "head", "outside", "main", "primary", "symlink", "wrong_branch", "locked", "unregistered", "assume_unchanged", "skip_worktree", "both_flags", "clean_assume_unchanged", "clean_skip_worktree"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			main := filepath.Join(root, "main")
			if scenario == "primary" {
				main = filepath.Join(root, ".worktrees", "primary")
			}
			require.NoError(t, os.MkdirAll(main, 0755))
			run := func(dir string, args ...string) string {
				t.Helper()
				r := RunGit(nil, dir, args...)
				require.Zero(t, r.Code, r.Err)
				return r.Out
			}
			run(main, "init", "-b", "main")
			run(main, "config", "user.email", "test@example.com")
			run(main, "config", "user.name", "Test")
			require.NoError(t, os.WriteFile(filepath.Join(main, "tracked"), []byte("initial"), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(main, ".gitignore"), []byte("tmp/\n"), 0644))
			run(main, "add", ".")
			run(main, "commit", "-m", "initial")
			repo := config.Repository{WorkspaceRoot: root, DefaultBranch: "main", MainCheckoutPath: main}
			wt := repo.Worktree(1)
			require.NoError(t, os.MkdirAll(filepath.Dir(wt), 0755))
			if scenario == "outside" {
				wt = filepath.Join(root, "outside")
			}
			run(main, "worktree", "add", "-b", "feat/1", wt)
			require.NoError(t, os.WriteFile(filepath.Join(wt, "tracked"), []byte("PR change"), 0644))
			run(wt, "commit", "-am", "PR change")
			head := run(wt, "rev-parse", "HEAD")
			head = head[:len(head)-1]
			run(main, "update-ref", "refs/remotes/origin/feat/1", head)
			target, branch := wt, "feat/1"
			switch scenario {
			case "tracked":
				require.NoError(t, os.WriteFile(filepath.Join(wt, "tracked"), []byte("dirty"), 0644))
			case "assume_unchanged", "skip_worktree", "both_flags", "clean_assume_unchanged", "clean_skip_worktree":
				if scenario == "assume_unchanged" || scenario == "both_flags" || scenario == "clean_assume_unchanged" {
					run(wt, "update-index", "--assume-unchanged", "tracked")
				}
				if scenario == "skip_worktree" || scenario == "both_flags" || scenario == "clean_skip_worktree" {
					run(wt, "update-index", "--skip-worktree", "tracked")
				}
				if !strings.HasPrefix(scenario, "clean_") {
					require.NoError(t, os.WriteFile(filepath.Join(wt, "tracked"), []byte("hidden changes"), 0644))
				}
				require.Empty(t, run(wt, "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=none"))

			case "untracked":
				require.NoError(t, os.WriteFile(filepath.Join(wt, "notes"), []byte("keep"), 0644))
			case "ignored":
				require.NoError(t, os.MkdirAll(filepath.Join(wt, "tmp"), 0755))
				require.NoError(t, os.WriteFile(filepath.Join(wt, "tmp", "log"), []byte("discard"), 0644))
			case "head":
				head = run(main, "rev-parse", "HEAD")
				head = head[:len(head)-1]
			case "main":
				target = main
			case "primary":
				repo.MainCheckoutPath = wt
				repo.DefaultBranch = "other"
				target = main
			case "symlink":
				target = filepath.Join(root, ".worktrees", "escape")
				require.NoError(t, os.Symlink(main, target))
			case "wrong_branch":
				branch = "feat/other"
			case "locked":
				run(main, "worktree", "lock", wt)
			case "unregistered":
				target = filepath.Join(root, ".worktrees", "manual")
				require.NoError(t, os.MkdirAll(target, 0755))
			}
			// Every scenario owns its own process; refusal must leave it running.
			shutdownWrites := strings.HasPrefix(scenario, "shutdown_")
			filename := strings.TrimPrefix(scenario, "shutdown_")
			var child *exec.Cmd
			var exited <-chan struct{}
			if shutdownWrites {
				child, exited = cleanupCommand(t, wt, "trap 'printf shutdown > "+filename+"; exit 0' TERM; printf ready; while :; do :; done")
			} else {
				child, exited = cleanupProcess(t, wt, scenario == "kill")
			}
			outside, outsideExited := cleanupProcess(t, main, false)
			signals := []syscall.Signal{}
			removed, err := remove(t.Context(), repo, target, branch, head, func(path string) (int, int, error) {
				if scenario == "termination_failure" {
					return 0, 1, errors.New("injected stop failure")
				}
				stopped, remaining, stopErr := terminateProcesses(path, 50*time.Millisecond, 2*time.Second, processDirectories, func(pid int, sig syscall.Signal) error {
					require.Equal(t, child.Process.Pid, pid, "only the child inside the worktree may be signaled")
					signals = append(signals, sig)
					err := syscall.Kill(pid, sig)
					if shutdownWrites && err == nil {
						// Let the TERM trap finish before the next process scan. These
						// scenarios test the post-shutdown dirt check, not escalation.
						require.Equal(t, syscall.SIGTERM, sig)
						select {
						case <-exited:
						case <-time.After(5 * time.Second):
							t.Fatal("child did not exit after SIGTERM")
						}
					}
					return err
				})
				require.NoError(t, stopErr, "process shutdown failed before removal")
				return stopped, remaining, stopErr
			}, nil)
			require.NoError(t, outside.Process.Signal(syscall.Signal(0)))
			select {
			case <-outsideExited:
				t.Fatal("outside process stopped")
			default:
			}
			if scenario == "kill" {
				require.Equal(t, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}, signals)
			}
			if scenario == "termination_failure" {
				require.ErrorContains(t, err, "injected stop failure")
				require.Equal(t, 1, removed.RemainingProcesses)
			}
			if strings.Contains(scenario, "unchanged") || strings.Contains(scenario, "skip_worktree") || scenario == "both_flags" {
				require.ErrorContains(t, err, "tracked index flags may hide changes")
				require.Zero(t, RunGit(nil, main, "show-ref", "--verify", "refs/heads/feat/1").Code)
				if !strings.HasPrefix(scenario, "clean_") {
					contents, readErr := os.ReadFile(filepath.Join(wt, "tracked"))
					require.NoError(t, readErr)
					require.Equal(t, "hidden changes", string(contents))
				}
			}
			removedExpected := scenario == "clean" || scenario == "ignored" || scenario == "kill"
			switch {
			case removedExpected || shutdownWrites:
				require.Equal(t, 1, removed.StoppedProcesses)
				require.Zero(t, removed.RemainingProcesses)
				select {
				case <-exited:
				case <-time.After(5 * time.Second):
					t.Fatal("child not reaped")
				}
			default:
				require.Empty(t, signals)
				require.NoError(t, child.Process.Signal(syscall.Signal(0)))
				select {
				case <-exited:
					t.Fatal("refused cleanup stopped child")
				default:
				}
			}
			if shutdownWrites {
				require.ErrorContains(t, err, "worktree changed during process shutdown")
				require.ErrorContains(t, err, "uncommitted changes or untracked files")
				contents, readErr := os.ReadFile(filepath.Join(wt, filename))
				require.NoError(t, readErr)
				require.Equal(t, "shutdown", string(contents))
				require.Zero(t, RunGit(nil, main, "show-ref", "--verify", "refs/heads/feat/1").Code)
			}
			if removedExpected {
				require.NoError(t, err)
				require.NoDirExists(t, wt)
				require.NotZero(t, RunGit(nil, main, "show-ref", "--verify", "refs/heads/feat/1").Code)
				require.Contains(t, run(main, "worktree", "list"), main)
				require.Contains(t, run(main, "rev-parse", "refs/remotes/origin/feat/1"), head)
			} else {
				require.Error(t, err)
				info, statErr := os.Stat(target)
				require.NoError(t, statErr)
				require.True(t, info.IsDir())
			}
		})
	}
}

// The shell acknowledges startup after installing SIGTERM handling, then execs
// sleep. Cleanup kills/reaps only this test-owned child, including on failure.
func cleanupProcess(t *testing.T, dir string, ignoreTerm bool) (*exec.Cmd, <-chan struct{}) {
	t.Helper()
	script := "printf ready; exec sleep 60"
	if ignoreTerm {
		script = "trap '' TERM; " + script
	}
	return cleanupCommand(t, dir, script)
}

func cleanupCommand(t *testing.T, dir, script string) (*exec.Cmd, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	ready := make([]byte, 5)
	_, err = io.ReadFull(stdout, ready)
	require.NoError(t, err)
	require.Equal(t, "ready", string(ready))
	return cmd, exited
}
