package reviewservice

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/store"
)

func restartFixture(t *testing.T) (Dependencies, *MockStore, string, string) {
	t.Helper()
	db := NewMockStore(t)
	d, root := isolatedDependencies(t, db)
	binary := filepath.Join(root, "sushisoup")
	require.NoError(t, os.WriteFile(binary, []byte("old"), 0700))
	// Resolve a symlink once, then watch the installed target.
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(binary, link))
	d.Executable = func() (string, error) { return link, nil }
	d.PollInterval = time.Millisecond
	db.EXPECT().ReviewAdvisoryLock().Return(true, nil).Once()
	db.EXPECT().ReviewRecover(mock.Anything).Return(nil).Once()
	db.EXPECT().Close().Once()
	return d, db, root, binary
}
func replaceBinary(t *testing.T, binary string) {
	t.Helper()
	require.NoError(t, os.WriteFile(binary+".new", []byte("new"), 0700))
	require.NoError(t, os.Rename(binary+".new", binary))
}
func runRestart(t *testing.T, d Dependencies, root string, once bool) (int, string) {
	t.Helper()
	args := []string{"serve", "--config", "test", "--lock-file", filepath.Join(root, "lock")}
	if once {
		args = append(args, "--once")
	}
	var out, errout bytes.Buffer
	code := Run(args, root, d, &out, &errout)
	return code, errout.String()
}

func TestRestartSameFileAndStatRetry(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "same file", true: "temporarily missing"}[missing], func(t *testing.T) {
			d, db, root, binary := restartFixture(t)
			passes := 0
			done := errors.New("test complete")
			d.Config = func(string) ([]config.Repository, error) {
				passes++
				if missing && passes == 1 {
					require.NoError(t, os.Rename(binary, binary+".away"))
				}
				if missing && passes == 3 {
					require.NoError(t, os.Rename(binary+".away", binary))
				}
				if passes == 5 {
					return nil, done
				}
				return nil, nil
			}
			db.EXPECT().ReviewActive().Return(nil, nil).Times(4)
			code, log := runRestart(t, d, root, false)
			require.Equal(t, 2, code, log)
			require.Equal(t, 5, passes)
			require.NotContains(t, log, "new sushisoup binary")
			warnings := 0
			if missing {
				warnings = 1
			}
			require.Equal(t, warnings, strings.Count(log, "WARN:"), log)
		})
	}
}
func TestRestartReplacementBeforeNextConfig(t *testing.T) {
	for _, duringOpen := range []bool{false, true} {
		t.Run(map[bool]string{false: "between passes", true: "during DB open"}[duringOpen], func(t *testing.T) {
			d, db, root, binary := restartFixture(t)
			configCalls := 0
			d.Config = func(string) ([]config.Repository, error) {
				configCalls++
				return nil, nil
			}
			if duringOpen {
				open := d.Open
				d.Open = func() (Store, store.Identity, error) { replaceBinary(t, binary); return open() }
			} else {
				db.EXPECT().ReviewActive().Run(func() { replaceBinary(t, binary) }).Return(nil, nil).Once()
			}
			code, log := runRestart(t, d, root, false)
			require.Equal(t, 75, code, log)
			expectedConfigCalls := 1
			if duringOpen {
				expectedConfigCalls = 0
			}
			require.Equal(t, expectedConfigCalls, configCalls, "replacement must exit before Config")
			require.Equal(t, 1, strings.Count(log, "review-service: new sushisoup binary installed; exiting for restart"))
			require.NotContains(t, log, "WARN:")
		})
	}
}
func TestRestartStartupIdentityFailureDisablesCheck(t *testing.T) {
	for _, failure := range []string{"path", "missing", "stat"} {
		t.Run(failure, func(t *testing.T) {
			d, db, root, binary := restartFixture(t)
			switch failure {
			case "path":
				d.Executable = func() (string, error) { return "", errors.New("unavailable") }
			case "missing":
				require.NoError(t, os.Remove(binary))
			case "stat":
				calls := 0
				d.StatExecutable = func(string) (os.FileInfo, error) {
					calls++
					require.Equal(t, 1, calls, "startup stat failure must disable later checks")
					return nil, os.ErrPermission
				}
			}
			open := d.Open
			d.Open = func() (Store, store.Identity, error) {
				require.NoError(t, os.WriteFile(binary, []byte("back"), 0700))
				return open()
			}
			passes := 0
			d.Config = func(string) ([]config.Repository, error) {
				passes++
				if passes == 3 {
					return nil, errors.New("done")
				}
				replaceBinary(t, binary)
				return nil, nil
			}
			db.EXPECT().ReviewActive().Return(nil, nil).Times(2)
			code, log := runRestart(t, d, root, false)
			require.Equal(t, 2, code, log)
			require.Equal(t, 1, strings.Count(log, "WARN:"), log)
			require.Contains(t, log, "automatic restart disabled")
			require.NotContains(t, log, "new sushisoup binary")
		})
	}
}
func TestRestartOnceDoesNotInspectExecutable(t *testing.T) {
	d, db, root, _ := restartFixture(t)
	d.Executable = func() (string, error) { t.Fatal("--once inspected executable"); return "", nil }
	d.StatExecutable = func(string) (os.FileInfo, error) { t.Fatal("--once stat executable"); return nil, nil }
	d.Config = func(string) ([]config.Repository, error) { return nil, nil }
	db.EXPECT().ReviewActive().Return(nil, nil).Once()
	code, log := runRestart(t, d, root, true)
	require.Equal(t, 0, code, log)
	require.Empty(t, log)
}
func TestRestartSignalWins(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(map[bool]string{false: "SIGTERM", true: "SIGINT with replacement"}[replaced], func(t *testing.T) {
			d, db, root, binary := restartFixture(t)
			signals := make(chan os.Signal)
			d.Signals = func() (<-chan os.Signal, func()) { return signals, func() {} }
			d.Config = func(string) ([]config.Repository, error) { return nil, nil }
			db.EXPECT().ReviewActive().Run(func() {
				if replaced {
					replaceBinary(t, binary)
				}
				sig := syscall.SIGTERM
				if replaced {
					sig = syscall.SIGINT
				}
				signals <- sig
			}).Return(nil, nil).Once()
			// Give the signal receiver its normal polling window before the next pass.
			d.PollInterval = 100 * time.Millisecond
			code, log := runRestart(t, d, root, false)
			require.Equal(t, 0, code, log)
			require.NotContains(t, log, "new sushisoup binary")
		})
	}
}

func TestRestartWaitsForBothReviewsInPass(t *testing.T) {
	w, db, model, job, request, _ := executionFixture(t)
	d, root := w.d, w.serviceCwd
	binary := filepath.Join(root, "sushisoup")
	require.NoError(t, os.WriteFile(binary, []byte("old"), 0700))
	d.Executable = func() (string, error) { return binary, nil }
	d.PollInterval = time.Millisecond
	// Both worktrees point at the fixture; execution IDs keep artifacts separate.
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".worktrees"), 0700))
	require.NoError(t, os.Symlink(root, filepath.Join(root, ".worktrees", "case")))
	d.Config = func(string) ([]config.Repository, error) {
		return []config.Repository{{FullName: "o/r", Enabled: true, WorkspaceRoot: root}}, nil
	}
	db.EXPECT().ReviewAdvisoryLock().Return(true, nil).Once()
	db.EXPECT().ReviewRecover(mock.Anything).Return(nil).Once()
	db.EXPECT().Close().Once()
	runs := []*store.ReviewRunSnapshot{}
	for issue := 1; issue <= 2; issue++ {
		run := selectedRun()
		run.RunID, run.Issue, run.WorktreeBasename = fixtureRunID(issue), issue, "case"
		runs = append(runs, run)
		clone := *job
		current := &clone
		id := []string{"first", "second"}[issue-1]
		current.ExecutionID = id
		current.ArtifactRelativePath = "tmp/review-executions/" + id
		dir := filepath.Join(root, "tmp/review-executions", id)
		require.NoError(t, os.MkdirAll(dir, 0700))
		saveRequest(t, dir, current, request)
		queued := &store.ReviewExecution{State: "queued", DeadlineAt: current.DeadlineAt}
		db.EXPECT().ReviewCurrent(fixtureRunID(issue)).Return(queued, nil).Once()
		d.GH.(*MockGitHub).EXPECT().Run([]string{"issue", "view", []string{"1", "2"}[issue-1], "--repo", "o/r", "--json", "state"}).Return(gh.Result{Out: `{"state":"OPEN"}`}).Once()
		db.EXPECT().ReviewClaim(fixtureRunID(issue), mock.Anything).Return(current, nil).Once()
		db.EXPECT().ReviewTransition(id, "owner", "running", "publishing", mock.Anything).RunAndReturn(func(_, _, _, _ string, f store.ReviewTransition) (*store.ReviewExecution, error) {
			current.State = "publishing"
			current.ResultSHA256 = f.SHA
			current.Events.Artifacts = f.Artifacts
			return current, nil
		}).Once()
		tx := NewMockPublishTx(t)
		db.EXPECT().ReviewLockedRun(fixtureRunID(issue), mock.Anything).RunAndReturn(func(_ string, fn func(PublishTx, *store.ReviewRunSnapshot) error) error {
			return fn(tx, &store.ReviewRunSnapshot{Status: "reviewing", Metadata: store.ReviewRunMetadata{ExecutionID: pointer(id), Generation: 1}})
		}).Once()
		tx.EXPECT().ExecutionForUpdate(id).Return(current, nil).Once()
		tx.EXPECT().PersistReviewResult(mock.MatchedBy(func(p store.ReviewPublication) bool {
			return p.ExecutionID == current.ExecutionID && deref(p.ResultSHA256) == deref(current.ResultSHA256)
		})).Return(nil).Once()
		tx.EXPECT().PublishComplete(id).Return(nil).Once()
		db.EXPECT().ReviewBlockFailed(fixtureRunID(issue)).Return("", nil).Once()
		db.EXPECT().ReviewContinue(fixtureRunID(issue)).Return(nil).Once()
	}
	db.EXPECT().ReviewActive().Return(runs, nil).Once()
	db.EXPECT().ReviewCallEvent(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	db.EXPECT().ReviewEvent(mock.Anything, mock.Anything, mock.Anything).Return(nil)
	var replaceOnce sync.Once
	model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
		if strings.Contains(o.LogDir, "/first/") {
			replaceOnce.Do(func() { replaceBinary(t, binary) })
		}
		value := executionDocument(strings.Contains(filepath.Base(o.LogDir), "manager"))
		return value, o.Validate(value)
	}).Times(8)
	code, log := runRestart(t, d, root, false)
	require.Equal(t, 75, code, log)
	require.NotContains(t, log, "failed:")
}
