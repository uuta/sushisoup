package pmservice

import (
	"bytes"
	"encoding/json"
	"github.com/uuta/sushisoup/internal/store"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/slack"
)

func readHealth(t *testing.T, path string) healthState {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var state healthState
	require.NoError(t, json.Unmarshal(raw, &state))
	return state
}

func healthDeps(t *testing.T, stage string) Dependencies {
	t.Helper()
	db := NewMockStore(t)
	db.EXPECT().Close().Maybe()
	failure := &reviewprotocol.Error{Class: "FixtureError", Message: "secret message"}
	d := Dependencies{
		Paths:   func(s string) (string, string, error) { return s, s, nil },
		Config:  func(string) ([]config.Repository, error) { return nil, nil },
		Open:    func() (Store, error) { return db, nil },
		UUID:    func() (string, error) { return "owner", nil },
		Signals: func() (<-chan os.Signal, func()) { return make(chan os.Signal), func() {} },
		Lookup:  func(string) (string, bool) { return "", false },
		Now:     func() time.Time { return time.Date(2026, 11, 4, 12, 0, 0, 0, time.FixedZone("offset", 3600)) },
	}
	switch stage {
	case "checkout":
		d.Paths = func(string) (string, string, error) { return "", "", failure }
	case "config":
		d.Config = func(string) ([]config.Repository, error) { return nil, failure }
	case "panic":
		d.Config = func(string) ([]config.Repository, error) { panic("secret panic") }
	case "db_open":
		d.Open = func() (Store, error) { return nil, failure }
	case "identity":
		d.UUID = func() (string, error) { return "", failure }
	case "lock_dir", "flock":
	default:
		if stage == "advisory_lock" {
			db.EXPECT().PMAdvisoryLock().Return(false, failure).Once()
		} else if stage == "held" {
			db.EXPECT().PMAdvisoryLock().Return(false, nil).Once()
		} else {
			db.EXPECT().PMAdvisoryLock().Return(true, nil).Once()
			if stage == "recover" {
				db.EXPECT().PMRecover().Return(failure).Once()
			} else {
				db.EXPECT().PMRecover().Return(nil).Once()
				if stage == "pass" {
					db.EXPECT().PMExpire().Return(failure).Once()
				} else {
					db.EXPECT().PMExpire().Return(nil).Once()
					db.EXPECT().PMRuns().Return(fixtureRows[store.PMRun](t, []*pyjson.Object{}), nil).Once()
					db.EXPECT().PMClaim("owner").Return(nil, nil).Once()
				}
			}
		}
	}
	return d
}

func healthRun(t *testing.T, lock, stage string, postErr *slack.DeliveryError, wantMessage string) int {
	t.Helper()
	d := healthDeps(t, stage)
	slack := NewMockSlack(t)
	d.Slack = slack
	d.Lookup = func(key string) (string, bool) {
		require.Equal(t, "SUSHISOUP_SLACK_WEBHOOK_URL", key)
		return "fixture-webhook", true
	}
	if wantMessage != "" {
		slack.EXPECT().Post("fixture-webhook", wantMessage).Return(postErr).Once()
	}
	var stderr bytes.Buffer
	code := Run([]string{"--config", "fixture", "--lock-file", lock, "--once"}, filepath.Dir(lock), d, io.Discard, &stderr)
	if postErr != nil {
		require.Contains(t, stderr.String(), "WARN:")
		require.NotContains(t, stderr.String(), postErr.Error())
	}
	return code
}

func TestHealthFailureAndRecovery(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "nested", "lock")
	path := lock + ".health.json"
	for n := 1; n <= 5; n++ {
		message := ""
		if n == 3 {
			message = "sushisoup pm-step-service [warning]\nfailed runs: 3\nsince: 2026-11-04T11:00:00Z\nlast error: config/FixtureError"
		}
		require.Equal(t, 1, healthRun(t, lock, "config", nil, message))
		state := readHealth(t, path)
		require.Equal(t, n, state.ConsecutiveFailures)
		require.Equal(t, n >= 3, state.Alerted)
		require.Equal(t, "config/FixtureError", state.LastError)
	}
	require.Zero(t, healthRun(t, lock, "success", nil, "sushisoup pm-step-service [recovered]\nfailed runs: 5"))
	require.Equal(t, healthState{}, readHealth(t, path))
}

func TestHealthPostRetries(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "lock")
	for n := 1; n <= 2; n++ {
		healthRun(t, lock, "config", nil, "")
	}
	failed := "sushisoup pm-step-service [warning]\nfailed runs: 3\nsince: 2026-11-04T11:00:00Z\nlast error: config/FixtureError"
	healthRun(t, lock, "config", &slack.DeliveryError{Name: "private webhook error"}, failed)
	require.False(t, readHealth(t, lock+".health.json").Alerted)
	healthRun(t, lock, "config", nil, "sushisoup pm-step-service [warning]\nfailed runs: 4\nsince: 2026-11-04T11:00:00Z\nlast error: config/FixtureError")
	require.Zero(t, healthRun(t, lock, "success", &slack.DeliveryError{Name: "private recovery error"}, "sushisoup pm-step-service [recovered]\nfailed runs: 4"))
	state := readHealth(t, lock+".health.json")
	require.True(t, state.RecoveryPending)
	require.Equal(t, 4, state.ConsecutiveFailures)
	require.Zero(t, healthRun(t, lock, "success", nil, "sushisoup pm-step-service [recovered]\nfailed runs: 4"))
	require.Equal(t, healthState{}, readHealth(t, lock+".health.json"))
}

func TestHealthStages(t *testing.T) {
	for _, stage := range []string{"config", "db_open", "identity", "lock_dir", "advisory_lock", "recover", "pass", "panic"} {
		t.Run(stage, func(t *testing.T) {
			root := t.TempDir()
			lock := filepath.Join(root, "lock")
			if stage == "lock_dir" {
				require.NoError(t, os.Mkdir(lock, 0700))
			}
			d := healthDeps(t, stage)
			d.Slack = NewMockSlack(t)
			var stderr bytes.Buffer
			code := Run([]string{"--config", "fixture", "--lock-file", lock, "--once"}, root, d, io.Discard, &stderr)
			require.NotZero(t, code)

			state := readHealth(t, lock+".health.json")
			want := stage + "/FixtureError"
			if stage == "lock_dir" {
				want = "lock_dir/IsADirectoryError"
			}
			if stage == "db_open" {
				want = "db_open/*reviewprotocol.Error"
			}
			if stage == "panic" {
				want = "panic/RuntimeError"
				require.Equal(t, 2, code)
			}
			require.Equal(t, want, state.LastError)
			require.Equal(t, 1, state.ConsecutiveFailures)
			require.False(t, state.Alerted)
		})
	}
}

func TestHealthIgnoredExits(t *testing.T) {
	for _, stage := range []string{"checkout", "help", "usage", "held", "flock"} {
		t.Run(stage, func(t *testing.T) {
			lock := filepath.Join(t.TempDir(), "lock")
			path := lock + ".health.json"
			original := []byte(`{"consecutive_failures":2,"first_failure_at":"earlier"}`)
			require.NoError(t, os.WriteFile(path, original, 0600))
			depStage := stage
			if stage == "help" || stage == "usage" {
				depStage = "config"
			}
			d := healthDeps(t, depStage)
			d.Slack = NewMockSlack(t)
			if stage == "flock" {
				f, err := os.Create(lock)
				require.NoError(t, err)
				defer f.Close()
				require.NoError(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
			}
			args := []string{"--config", "fixture", "--lock-file", lock, "--once"}
			if stage == "help" {
				args = append(args, "--help")
			}
			if stage == "usage" {
				args = append(args, "--unknown")
			}
			Run(args, filepath.Dir(lock), d, io.Discard, io.Discard)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, original, after)
		})
	}
}

func TestHealthEmptyCorruptAndDirectory(t *testing.T) {
	t.Run("healthy absent", func(t *testing.T) {
		lock := filepath.Join(t.TempDir(), "lock")
		require.Zero(t, healthRun(t, lock, "success", nil, ""))
		_, err := os.Stat(lock + ".health.json")
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("healthy empty unchanged", func(t *testing.T) {
		lock := filepath.Join(t.TempDir(), "lock")
		raw := []byte("{ \"consecutive_failures\": 0 }")
		require.NoError(t, os.WriteFile(lock+".health.json", raw, 0600))
		require.Zero(t, healthRun(t, lock, "success", nil, ""))
		after, err := os.ReadFile(lock + ".health.json")
		require.NoError(t, err)
		require.Equal(t, raw, after)
	})
	t.Run("corrupt", func(t *testing.T) {
		lock := filepath.Join(t.TempDir(), "lock")
		require.NoError(t, os.WriteFile(lock+".health.json", []byte(`{"consecutive_failures":99,`), 0600))
		healthRun(t, lock, "config", nil, "")
		require.Equal(t, 1, readHealth(t, lock+".health.json").ConsecutiveFailures)
	})
	t.Run("directory", func(t *testing.T) {
		lock := filepath.Join(t.TempDir(), "lock")
		require.NoError(t, os.Mkdir(lock+".health.json", 0700))
		var stderr bytes.Buffer
		require.Equal(t, 1, Run([]string{"--config", "fixture", "--lock-file", lock}, filepath.Dir(lock), healthDeps(t, "config"), io.Discard, &stderr))
		require.Contains(t, stderr.String(), "WARN:")
		entries, err := os.ReadDir(filepath.Dir(lock))
		require.NoError(t, err)
		require.Len(t, entries, 1)
	})
}

func TestHealthAtomicWrite(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "health.json")
	require.NoError(t, writeHealth(path, healthState{ConsecutiveFailures: 1}))
	// A hard link retains the old inode only if the next write replaces by rename.
	old := filepath.Join(root, "old")
	require.NoError(t, os.Link(path, old))
	require.NoError(t, writeHealth(path, healthState{ConsecutiveFailures: 2}))
	require.Equal(t, 1, readHealth(t, old).ConsecutiveFailures)
	require.Equal(t, 2, readHealth(t, path).ConsecutiveFailures)
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Len(t, entries, 2)
}

func TestHealthWithoutWebhookAndDefaultClock(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "lock")
	for n := 1; n <= 4; n++ {
		d := healthDeps(t, "config")
		d.Now = nil
		d.Slack = NewMockSlack(t)
		require.Equal(t, 1, Run([]string{"--config", "fixture", "--lock-file", lock}, filepath.Dir(lock), d, io.Discard, io.Discard))
	}
	state := readHealth(t, lock+".health.json")
	require.Equal(t, 4, state.ConsecutiveFailures)
	require.False(t, state.Alerted)
	first, err := time.Parse(time.RFC3339, state.FirstFailureAt)
	require.NoError(t, err)
	require.WithinDuration(t, time.Now(), first, 5*time.Second)
	require.Zero(t, healthRun(t, lock, "success", nil, ""))
	require.Equal(t, healthState{}, readHealth(t, lock+".health.json"))
}

func TestHealthLockDirectoryFailure(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "file")
	require.NoError(t, os.WriteFile(parent, []byte("file"), 0600))
	var stderr bytes.Buffer
	require.Equal(t, 2, Run([]string{"--config", "fixture", "--lock-file", filepath.Join(parent, "lock")}, root, healthDeps(t, "lock_dir"), io.Discard, &stderr))
	require.Contains(t, stderr.String(), "WARN:")
}
