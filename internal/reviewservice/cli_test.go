package reviewservice

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/store"
)

func TestReviewCLI(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		code int
	}{
		{"review-bad-arguments", []string{"serve", "--unknown"}, 2},
		{"review-missing-subcommand", nil, 2},
		{"review-help", []string{"--help"}, 0},
		{"review-bad-issue", []string{"status", "--repo", "o/r", "--issue", "abc"}, 2},
		{"missing-flags", []string{"status", "--issue", "1"}, 2},
		{"extra-argument", []string{"status", "--repo", "o/r", "--issue", "1", "extra"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := NewMockStore(t)
			d, root := isolatedDependencies(t, db)
			d.Open = func() (Store, store.Identity, error) {
				t.Fatal("opened store during argument parsing")
				return nil, store.Identity{}, nil
			}
			var out, errout bytes.Buffer
			require.Equal(t, tc.code, Run(tc.args, root, d, &out, &errout))
			if tc.name == "review-help" {
				require.Equal(t, "usage: sushisoup review-service {serve|status}\n", out.String())
			} else {
				require.NotEmpty(t, errout.String())
			}
		})
	}
}
func TestReviewServe(t *testing.T) {
	for _, name := range []string{"review-file-lock", "review-advisory-lock", "review-config-missing", "review-config-yaml", "review-config-schema", "outside-defaults"} {
		t.Run(name, func(t *testing.T) {
			db := NewMockStore(t)
			d, root := isolatedDependencies(t, db)
			lock := filepath.Join(root, "state/lock")
			configPath := filepath.Join(root, "repositories.yml")
			args := []string{"serve", "--config", configPath, "--lock-file", lock, "--once"}
			if name == "outside-defaults" {
				home := t.TempDir()
				d.Home = func() (string, error) { return home, nil }
				d.Paths = nil
				args = []string{"serve", "--once"}
				configPath = filepath.Join(home, ".config/sushisoup/repositories.yml")
				lock = filepath.Join(home, ".local/state/sushisoup/review-service.lock")
				require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0700))
				require.NoError(t, os.WriteFile(configPath, []byte("repositories: []"), 0600))
			}
			code := 2
			db.EXPECT().Close().Once()
			if name == "review-file-lock" {
				require.NoError(t, os.MkdirAll(filepath.Dir(lock), 0700))
				file, err := os.OpenFile(lock, os.O_CREATE|os.O_WRONLY, 0600)
				require.NoError(t, err)
				defer file.Close()
				require.NoError(t, syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
			} else {
				db.EXPECT().ReviewAdvisoryLock().Return(name != "review-advisory-lock", nil).Once()
				if name != "review-advisory-lock" {
					db.EXPECT().ReviewRecover(mock.Anything).Return(nil).Once()
					d.Config = func(path string) ([]config.Repository, error) {
						require.Equal(t, configPath, path)
						if name == "outside-defaults" {
							return nil, nil
						}
						return nil, errors.New(name)
					}
					if name == "outside-defaults" {
						code = 0
						db.EXPECT().ReviewActive().Return(nil, nil).Once()
					}
				}
			}
			var out, errout bytes.Buffer
			require.Equal(t, code, Run(args, root, d, &out, &errout))
			if code == 2 {
				require.Contains(t, errout.String(), "ERROR:")
			}
			if name == "review-file-lock" {
				require.Contains(t, errout.String(), "BlockingIOError")
			}
			if name == "review-advisory-lock" {
				require.Contains(t, errout.String(), "review service already owns this runner")
			}
			if name != "review-file-lock" {
				// Every return releases the file lock, including config failures after recovery.
				f, err := os.OpenFile(lock, os.O_WRONLY, 0600)
				require.NoError(t, err)
				defer f.Close()
				require.NoError(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
			}
		})
	}
	t.Run("review-signal-idle", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			db := NewMockStore(t)
			d, root := isolatedDependencies(t, db)
			signals := make(chan os.Signal, 1)
			d.Signals = func() (<-chan os.Signal, func()) { return signals, func() {} }
			d.Config = func(string) ([]config.Repository, error) { return nil, nil }
			db.EXPECT().ReviewAdvisoryLock().Return(true, nil).Once()
			db.EXPECT().ReviewRecover(mock.Anything).Return(nil).Once()
			db.EXPECT().ReviewActive().Run(func() { signals <- syscall.SIGTERM }).Return(nil, nil).Once()
			db.EXPECT().Close().Once()
			var out, errout bytes.Buffer
			require.Equal(t, 0, Run([]string{"serve", "--config", "config", "--lock-file", filepath.Join(root, "lock")}, root, d, &out, &errout))
			require.Empty(t, out.String())
			require.Empty(t, errout.String())
		})
	})
}
func TestReviewOpenFailure(t *testing.T) {
	for _, name := range []string{"identity", "review-bad-url", "review-unreachable-db"} {
		t.Run(name, func(t *testing.T) {
			db := NewMockStore(t)
			d, root := isolatedDependencies(t, db)
			d.Open = func() (Store, store.Identity, error) {
				return nil, store.Identity{}, errors.New("private credential-bearing error")
			}
			var out, errout bytes.Buffer
			lock := filepath.Join(root, "lock")
			require.Equal(t, 1, Run([]string{"serve", "--config", "missing", "--lock-file", lock}, root, d, &out, &errout))
			require.Equal(t, "review-service: *errors.errorString\n", errout.String())
			require.NoFileExists(t, lock)
		})
	}
}
func TestReviewIdleStop(t *testing.T) {
	db := NewMockStore(t)
	d, root := isolatedDependencies(t, db)
	db.EXPECT().ReviewActive().Return([]*store.ReviewRunSnapshot{selectedRun()}, nil).Once()
	w := worker{db: db, d: d, identity: store.Identity{Runner: "test", Machine: "test"}}
	w.stop.Store(true)
	require.NoError(t, w.once([]config.Repository{{FullName: "o/r", Enabled: true, WorkspaceRoot: root}}, "owner"))
}
func TestReviewConfigReload(t *testing.T) {
	for _, name := range []string{"review-long-running-reload", "review-long-running-broken-config"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := NewMockStore(t)
				d, root := isolatedDependencies(t, db)
				signals := make(chan os.Signal, 1)
				d.Signals = func() (<-chan os.Signal, func()) { return signals, func() {} }
				calls := 0
				d.Config = func(path string) ([]config.Repository, error) {
					require.Equal(t, "config", path)
					calls++
					if calls == 1 {
						return nil, nil
					}
					if name == "review-long-running-broken-config" {
						return nil, errors.New("reloaded config is invalid")
					}
					return []config.Repository{{FullName: "o/r", Enabled: true, WorkspaceRoot: root}}, nil
				}
				db.EXPECT().Close().Once()
				db.EXPECT().ReviewAdvisoryLock().Return(true, nil).Once()
				db.EXPECT().ReviewRecover(mock.Anything).Return(nil).Once()
				count := 1
				code := 2
				if name == "review-long-running-reload" {
					count = 2
					code = 0
					db.EXPECT().ReviewCurrent(fixtureRunID(1)).Run(func(string) { signals <- syscall.SIGTERM; synctest.Wait() }).Return(nil, nil).Once()
				}
				db.EXPECT().ReviewActive().Return([]*store.ReviewRunSnapshot{selectedRun()}, nil).Times(count)
				start := time.Now()
				var out, errout bytes.Buffer
				require.Equal(t, code, Run([]string{"serve", "--config", "config", "--lock-file", filepath.Join(root, "lock")}, root, d, &out, &errout))
				require.Equal(t, 2, calls)
				require.GreaterOrEqual(t, time.Since(start), 2*time.Second) // Virtual time; no wall-clock poll wait.
				if code == 2 {
					require.Contains(t, errout.String(), "reloaded config is invalid")
				} else {
					require.Empty(t, errout.String())
				}
			})
		})
	}
}
