package store

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/worktree"
)

// Exercises the actual deletion and durable once-only event against disposable
// PostgreSQL and Git. No real workspace, GitHub writer or remote is involved.
func TestWorktreeCleanupWithGit(t *testing.T) {
	for _, scenario := range []string{"removed", "terminal", "process_failure", "tracked", "untracked", "head", "outside", "main", "locked", "event_insert_failure", "event_commit_failure", "connection_loss"} {
		t.Run(scenario, func(t *testing.T) {
			s, databaseURL := testStore(t)
			watcherSeed(t, s, 1)
			watcherExec(t, s, `UPDATE agent_runs SET status='done',metadata=metadata || '{"herdr_workspace_close":{"state":"closed"}}'`)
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
			git(main, "config", "user.email", "test@example.com")
			git(main, "config", "user.name", "Test")
			require.NoError(t, os.WriteFile(filepath.Join(main, "tracked"), []byte("initial"), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(main, ".gitignore"), []byte("tmp/\n"), 0644))
			git(main, "add", ".")
			git(main, "commit", "-m", "initial")
			repo := config.Repository{WorkspaceRoot: root, DefaultBranch: "main", MainCheckoutPath: main}
			wt := repo.Worktree(1)
			require.NoError(t, os.MkdirAll(filepath.Dir(wt), 0755))
			if scenario == "outside" {
				wt = filepath.Join(root, "outside")
			}
			git(main, "worktree", "add", "-b", "feat/1", wt)
			head := git(wt, "rev-parse", "HEAD")
			require.NoError(t, os.MkdirAll(filepath.Join(wt, "tmp"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(wt, "tmp", "log"), []byte("ignored"), 0644))
			target := wt
			switch scenario {
			case "tracked":
				require.NoError(t, os.WriteFile(filepath.Join(wt, "tracked"), []byte("dirty"), 0644))
			case "untracked":
				require.NoError(t, os.WriteFile(filepath.Join(wt, "note"), []byte("keep"), 0644))
			case "head":
				head = strings.Repeat("0", 40)
			case "main":
				target = main
			case "locked":
				git(main, "worktree", "lock", wt)
			}
			fault := strings.HasPrefix(scenario, "event_") || scenario == "connection_loss"
			if strings.HasPrefix(scenario, "event_") {
				watcherExec(t, s, `CREATE FUNCTION fail_cleanup_event() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected cleanup event failure'; END $$`)
				trigger := "CREATE TRIGGER fail_cleanup_event BEFORE INSERT ON run_events FOR EACH ROW WHEN (NEW.kind='worktree_cleanup') EXECUTE FUNCTION fail_cleanup_event()"
				if scenario == "event_commit_failure" {
					trigger = "CREATE CONSTRAINT TRIGGER fail_cleanup_event AFTER INSERT ON run_events DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.kind='worktree_cleanup') EXECUTE FUNCTION fail_cleanup_event()"
				}
				watcherExec(t, s, trigger)
			}
			type childProcess struct {
				cmd    *exec.Cmd
				exited <-chan struct{}
			}
			var children []childProcess
			var interactivePID int
			removeLocal := func() (worktree.Removal, error) {
				return worktree.Remove(repo, target, "feat/1", head, nil)
			}
			if scenario == "removed" || scenario == "terminal" {
				detached := exec.Command("sh", "-c", "printf ready; read line")
				detached.Dir = wt
				detached.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
				// Keep the detached process alive until signaled or cleaned up.
				_, err := detached.StdinPipe()
				require.NoError(t, err)
				children = append(children, childProcess{detached, startCleanupTestProcess(t, detached)})
			}
			if scenario == "terminal" {
				interactive := exec.Command("python3", "-c", `import os, fcntl, termios
master, slave = os.openpty()
os.setsid()
fcntl.ioctl(slave, termios.TIOCSCTTY, 0)
os.set_inheritable(master, True)
os.write(1, b"ready")
for fd in (0, 1, 2):
    os.dup2(slave, fd)
os.execv("/bin/sh", ["sh", "-c", "read line"])
`)
				interactive.Dir = wt
				children = append(children, childProcess{interactive, startCleanupTestProcess(t, interactive)})
				interactivePID = interactive.Process.Pid
			}
			if len(children) > 0 {
				pids := make([]string, 0, len(children))
				for _, child := range children {
					pids = append(pids, strconv.Itoa(child.cmd.Process.Pid))
				}
				terminals, err := exec.Command("ps", "-p", strings.Join(pids, ","), "-o", "pid=,tty=").Output()
				require.NoError(t, err)
				cwd, err := filepath.EvalSymlinks(wt)
				require.NoError(t, err)
				removeLocal = func() (worktree.Removal, error) {
					return worktree.RemoveWithProcessReader(repo, target, "feat/1", head, func(name string, _ ...string) ([]byte, error) {
						switch name {
						case "lsof":
							var output []byte
							for _, child := range children {
								select {
								case <-child.exited:
								default:
									output = fmt.Appendf(output, "p%d\x00\nn%s\x00\n", child.cmd.Process.Pid, cwd)
								}
							}
							return output, nil
						case "ps":
							// Exited fixtures have no cwd entry and are ignored by the scan.
							return terminals, nil
						default:
							return nil, fmt.Errorf("unexpected process scan command %q", name)
						}
					})
				}
			}
			calls := 0
			cleanup := func(run *WatcherRun) (WorktreeCleanup, func() WorktreeCleanup) {
				return WorktreeCleanup{Path: target, HeadSHA: head}, func() WorktreeCleanup {
					calls++
					require.Equal(t, "done", run.Status)
					local, err := worktree.Removal{HeadSHA: head}, error(nil)
					if scenario == "process_failure" {
						local.RemainingProcesses = 1
						err = fmt.Errorf("injected stop failure (1 remaining)")
					} else {
						local, err = removeLocal()
					}
					if fault {
						require.NoError(t, err, "local worktree removal failed")
					}
					outcome := WorktreeCleanup{Path: target, HeadSHA: local.HeadSHA, StoppedProcesses: &local.StoppedProcesses, RemainingProcesses: &local.RemainingProcesses, Outcome: "removed"}
					if err != nil {
						outcome.Outcome = "retained"
						outcome.Reason = err.Error()
					}
					if scenario == "connection_loss" {
						s.conn.Close(context.Background())
					}
					return outcome
				}
			}
			observed := watcherRun(t, s)
			err := s.CleanupFinishedWorktree(fixtureAs[WatcherRun](observed), cleanup)
			if fault {
				if scenario == "connection_loss" {
					require.Error(t, err)
					s.conn, err = pgx.Connect(context.Background(), databaseURL)
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "injected cleanup event failure")
					watcherExec(t, s, "DROP TRIGGER fail_cleanup_event ON run_events")
				}
				require.NoDirExists(t, wt)
				attempt, readErr := reviewOne(s.conn, "SELECT payload FROM run_events WHERE kind='worktree_cleanup_reserved' AND agent_run_id=$1", observed.Get("run_id"))
				require.NoError(t, readErr)
				require.NotNil(t, attempt)
				intent := reviewObject(attempt.Get("payload"))
				require.Equal(t, target, intent.Get("path"))
				require.Equal(t, head, intent.Get("head_sha"))
				require.Equal(t, "uncertain", intent.Get("outcome"))
			} else {
				require.NoError(t, err)
			}
			for range 2 {
				require.NoError(t, s.CleanupFinishedWorktree(fixtureAs[WatcherRun](observed), cleanup))
			}
			require.Equal(t, 1, calls)
			rows, err := s.ListWorktreeCleanupRuns()
			require.NoError(t, err)
			require.Empty(t, rows)
			events, err := reviewAll(s.conn, `SELECT payload FROM run_events WHERE kind='worktree_cleanup'`)
			require.NoError(t, err)
			require.Len(t, events, 1)
			var reservations int
			require.NoError(t, s.conn.QueryRow(context.Background(), "SELECT count(*) FROM run_events WHERE kind='worktree_cleanup_reserved'").Scan(&reservations))
			require.Equal(t, 1, reservations)

			result := reviewObject(events[0].Get("payload"))
			if fault {
				require.Equal(t, "uncertain", result.Get("outcome"))
				require.Equal(t, target, result.Get("path"))
				require.Equal(t, head, result.Get("head_sha"))
				require.Contains(t, result.Get("reason"), "will not be retried")
			} else if scenario == "removed" {
				require.Equal(t, "removed", result.Get("outcome"), "cleanup reason: %v", result.Get("reason"))
				require.True(t, pyjson.Equal(1, result.Get("stopped_processes")))
				require.True(t, pyjson.Equal(0, result.Get("remaining_processes")))
				require.Equal(t, head, result.Get("head_sha"))
				require.NoDirExists(t, wt)
				require.Error(t, exec.Command("git", "-C", main, "show-ref", "--verify", "refs/heads/feat/1").Run())
			} else {
				require.Equal(t, "retained", result.Get("outcome"))
				require.NotEmpty(t, result.Get("reason"))
				require.DirExists(t, wt)
				if scenario == "process_failure" {
					require.True(t, pyjson.Equal(1, result.Get("remaining_processes")))
					require.Contains(t, result.Get("reason"), "injected stop failure")
				}
				require.NoError(t, exec.Command("git", "-C", main, "show-ref", "--verify", "refs/heads/feat/1").Run())
			}
			if scenario == "terminal" {
				require.Contains(t, result.Get("reason"), fmt.Sprintf("PID %d has a controlling terminal", interactivePID))
				require.True(t, pyjson.Equal(0, result.Get("stopped_processes")))
				require.True(t, pyjson.Equal(2, result.Get("remaining_processes")))
				for _, child := range children {
					require.NoError(t, child.cmd.Process.Signal(syscall.Signal(0)))
					select {
					case <-child.exited:
						t.Fatal("TTY protection stopped a test-owned process")
					default:
					}
				}
			}
			require.DirExists(t, main)
			require.Equal(t, "done", watcherRun(t, s).Get("status"))
		})
	}
}

func TestWorktreeCleanupScope(t *testing.T) {
	for _, change := range []string{"status='blocked',block_reason='inspect'", "status='cancelled'", "runner_id='other'", "machine_id='other'"} {
		t.Run(change, func(t *testing.T) {
			s, _ := testStore(t)
			watcherSeed(t, s, 1)
			watcherExec(t, s, `UPDATE agent_runs SET status='done'`)
			observed := watcherRun(t, s)
			watcherExec(t, s, "UPDATE agent_runs SET "+change)
			rows, err := s.ListWorktreeCleanupRuns()
			require.NoError(t, err)
			require.Empty(t, rows)
			require.NoError(t, s.CleanupFinishedWorktree(fixtureAs[WatcherRun](observed), func(*WatcherRun) (WorktreeCleanup, func() WorktreeCleanup) {
				t.Fatal("ineligible run reached filesystem cleanup")
				return WorktreeCleanup{}, nil
			}))
			var count int
			require.NoError(t, s.conn.QueryRow(context.Background(), "SELECT count(*) FROM run_events WHERE kind='worktree_cleanup'").Scan(&count))
			require.Zero(t, count)
		})
	}
}

func TestWorktreeCleanupConcurrentSweeps(t *testing.T) {
	s, databaseURL := testStore(t)
	other, err := OpenWithLookup(context.Background(), func(key string) string {
		switch key {
		case "SUSHISOUP_DATABASE_URL":
			return databaseURL
		case "SUSHISOUP_RUNNER_ID":
			return "test-runner"
		case "SUSHISOUP_MACHINE_ID":
			return "test-machine"
		}
		return ""
	})
	require.NoError(t, err)
	defer other.Close()
	watcherSeed(t, s, 1)
	watcherExec(t, s, `UPDATE agent_runs SET status='done'`)
	observed := watcherRun(t, s)
	var calls atomic.Int32
	cleanup := func(*WatcherRun) (WorktreeCleanup, func() WorktreeCleanup) {
		return WorktreeCleanup{Path: "test-path", HeadSHA: "test-head"}, func() WorktreeCleanup {
			calls.Add(1)
			return WorktreeCleanup{Outcome: "retained", Reason: "test refusal"}
		}
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, db := range []*Store{s, other} {
		go func() { <-start; results <- db.CleanupFinishedWorktree(fixtureAs[WatcherRun](observed), cleanup) }()
	}
	close(start)
	for range 2 {
		select {
		case err := <-results:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("concurrent sweep did not finish")
		}
	}
	require.EqualValues(t, 1, calls.Load())
	var count int
	require.NoError(t, s.conn.QueryRow(context.Background(), "SELECT count(*) FROM run_events WHERE kind='worktree_cleanup'").Scan(&count))
	require.Equal(t, 1, count)
}

func TestWorktreeCleanupReservationFailurePreventsDeletion(t *testing.T) {
	for _, phase := range []string{"insert", "commit"} {
		t.Run(phase, func(t *testing.T) {
			s, _ := testStore(t)
			watcherSeed(t, s, 1)
			watcherExec(t, s, `UPDATE agent_runs SET status='done'`)
			watcherExec(t, s, `CREATE FUNCTION fail_cleanup_reservation() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected reservation failure'; END $$`)
			trigger := "CREATE TRIGGER fail_cleanup_reservation BEFORE INSERT ON run_events FOR EACH ROW WHEN (NEW.kind='worktree_cleanup_reserved') EXECUTE FUNCTION fail_cleanup_reservation()"
			if phase == "commit" {
				trigger = "CREATE CONSTRAINT TRIGGER fail_cleanup_reservation AFTER INSERT ON run_events DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.kind='worktree_cleanup_reserved') EXECUTE FUNCTION fail_cleanup_reservation()"
			}
			watcherExec(t, s, trigger)
			calls := 0
			err := s.CleanupFinishedWorktree(fixtureAs[WatcherRun](watcherRun(t, s)), func(*WatcherRun) (WorktreeCleanup, func() WorktreeCleanup) {
				return WorktreeCleanup{Path: "test-path", HeadSHA: "test-head"}, func() WorktreeCleanup { calls++; return WorktreeCleanup{Outcome: "removed"} }
			})
			require.ErrorContains(t, err, "injected reservation failure")
			require.Zero(t, calls)
			var count int
			require.NoError(t, s.conn.QueryRow(context.Background(), "SELECT count(*) FROM run_events WHERE kind='worktree_cleanup_reserved'").Scan(&count))
			require.Zero(t, count)
		})
	}
}

func TestWorktreeCleanupLiveReservationIsNotRecovered(t *testing.T) {
	s, databaseURL := testStore(t)
	conn, err := pgx.Connect(context.Background(), databaseURL)
	require.NoError(t, err)
	other := &Store{conn: conn, Identity: s.Identity}
	defer other.Close()
	watcherSeed(t, s, 1)
	watcherExec(t, s, `UPDATE agent_runs SET status='done'`)
	observed := watcherRun(t, s)
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.CleanupFinishedWorktree(fixtureAs[WatcherRun](observed), func(*WatcherRun) (WorktreeCleanup, func() WorktreeCleanup) {
			return WorktreeCleanup{Path: "test-path", HeadSHA: "test-head"}, func() WorktreeCleanup { close(started); <-release; return WorktreeCleanup{Outcome: "removed"} }
		})
	}()
	defer func() { close(release); require.NoError(t, <-done) }()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("cleanup action did not start")
	}
	require.NoError(t, other.CleanupFinishedWorktree(fixtureAs[WatcherRun](observed), func(*WatcherRun) (WorktreeCleanup, func() WorktreeCleanup) {
		t.Error("competing sweep must skip live reservation")
		return WorktreeCleanup{}, nil
	}))
	var count int
	require.NoError(t, other.conn.QueryRow(context.Background(), "SELECT count(*) FROM run_events WHERE kind='worktree_cleanup_reserved'").Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, other.conn.QueryRow(context.Background(), "SELECT count(*) FROM run_events WHERE kind='worktree_cleanup'").Scan(&count))
	require.Zero(t, count)
}

func TestWorktreeCleanupAbsentHasNoReservation(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	watcherExec(t, s, `UPDATE agent_runs SET status='done'`)
	run := watcherRun(t, s)
	calls := 0
	for range 2 {
		require.NoError(t, s.CleanupFinishedWorktree(fixtureAs[WatcherRun](run), func(*WatcherRun) (WorktreeCleanup, func() WorktreeCleanup) {
			calls++
			return WorktreeCleanup{Path: "missing-worktree", Outcome: "absent", Reason: "recorded worktree path does not exist"}, nil
		}))
	}
	require.Equal(t, 1, calls)
	events, err := reviewAll(s.conn, "SELECT kind,payload FROM run_events")
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, RunEventWorktreeCleanup, events[0].Get("kind"))
	require.Equal(t, "absent", reviewObject(events[0].Get("payload")).Get("outcome"))
	rows, err := s.ListWorktreeCleanupRuns()
	require.NoError(t, err)
	require.Empty(t, rows)
}

func startCleanupTestProcess(t *testing.T, cmd *exec.Cmd) <-chan struct{} {
	t.Helper()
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
	return exited
}
