package up

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/reviewservice"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"golang.org/x/sys/unix"
)

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for test worker")
		var zero T
		return zero
	}
}

func TestLockDomainsAndInodeRetention(t *testing.T) {
	home := t.TempDir()
	f, err := acquireLock(home, "")
	require.NoError(t, err)
	defer f.Close()
	initial, err := f.Stat()
	require.NoError(t, err)
	state := filepath.Dir(f.Name())
	mode, err := os.Stat(state)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0700), mode.Mode().Perm())

	for _, name := range []string{"pm-step-service.lock", "review-service.lock"} {
		standalone := filepath.Join(state, name)
		other, err := os.OpenFile(standalone, os.O_CREATE|os.O_WRONLY, 0600)
		require.NoError(t, err)
		defer other.Close()
		require.NoError(t, unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB))
		_, err = acquireLock(home, standalone)
		require.ErrorContains(t, err, "independent")
	}
	_, err = acquireLock(home, "")
	require.ErrorContains(t, err, "cannot acquire supervisor lock")
	require.NoError(t, f.Close())
	reopened, err := acquireLock(home, "")
	require.NoError(t, err)
	defer reopened.Close()
	current, err := reopened.Stat()
	require.NoError(t, err)
	require.True(t, os.SameFile(initial, current))
}

func TestPeriodicWorkersRetryAndPinConfig(t *testing.T) {
	signals, stop := context.WithCancel(t.Context())
	defer stop()
	path := filepath.Join(t.TempDir(), "repository config.json")
	defaults := periodicWorkers(path, nil, nil)
	signIn := slices.IndexFunc(defaults, func(w worker) bool { return w.name == "claude-sign-in" })
	require.NotEqual(t, -1, signIn)
	require.Equal(t, time.Minute, defaults[signIn].interval)
	intervals := map[string]time.Duration{}
	for _, name := range []string{"launcher", "pm-step-service", "pr-watcher", "issue-label-projector", "workflow-monitor", "escape-observer", "claude-sign-in"} {
		intervals[name] = time.Millisecond
	}
	type call struct {
		name string
		args []string
	}
	calls := make(chan call, 128)
	counts := make(map[string]int)
	var mu sync.Mutex
	workers := periodicWorkers(path, intervals, func(_ context.Context, name string, args []string) int {
		mu.Lock()
		counts[name]++
		count := counts[name]
		mu.Unlock()
		if count <= 2 {
			calls <- call{name, args}
		}
		if count == 1 {
			if name == "launcher" {
				panic("private panic message")
			}
			return 2
		}
		return 0
	})
	ready := make(chan struct{})
	log := new(bytes.Buffer)
	_, diagnostics := safeWriters(runtimeenv.Environment{}, io.Discard, log)
	done := make(chan int, 1)
	go func() {
		done <- supervise(signals, func() {}, workers, func(ctx context.Context, start func()) int {
			close(ready)
			start()
			<-ctx.Done()
			return 0
		}, nil, time.Millisecond, diagnostics)
	}()
	receive(t, ready)
	seen := map[string]int{}
	for range 2 * len(intervals) {
		c := receive(t, calls)
		seen[c.name]++
		var expected []string
		switch c.name {
		case "claude-sign-in":
		case "launcher":
			expected = []string{"--config", path}
		default:
			expected = []string{"--config", path, "--once"}
		}
		require.Equal(t, expected, c.args)
	}
	stop()
	require.Zero(t, receive(t, done))
	for name := range intervals {
		require.Equal(t, 2, seen[name], name)
		require.Contains(t, log.String(), name+" pass exited with code")
	}
	require.Contains(t, log.String(), "launcher panicked")
	require.NotContains(t, log.String(), "private panic message")
}

func TestReviewExitDrainsBeforeRestart(t *testing.T) {
	for _, tc := range []struct {
		name              string
		exit              int
		signalDuringDrain bool
		wantRestart       bool
	}{
		{"replacement", 75, false, true},
		{"signal wins", 75, true, false},
		{"disposition unconfirmed on signal", reviewservice.ExitUnconfirmedReview, true, false},
		{"clean exit", 0, false, false},
		{"setup failure", 1, false, false},
		{"runtime failure", 2, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signals, signalStop := context.WithCancel(t.Context())
			defer signalStop()
			home := t.TempDir()
			lock, err := acquireLock(home, "")
			require.NoError(t, err)
			defer lock.Close()
			started, finish, drained := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			w := worker{"launcher", time.Millisecond, func(ctx context.Context) int {
				if calls.Add(1) == 1 {
					close(started)
					<-ctx.Done()
					<-finish
					close(drained)
				}
				return 0
			}}
			args := []string{"original-sushisoup", "up", "--config", "spaces in path", "--lock-file", lock.Name()}
			original := []string{"PATH=/usr/bin", "SUSHISOUP_ENV_FILE=relative.env"}
			restarted := make(chan struct{}, 1)
			done := make(chan int, 1)
			reviewDone := make(chan struct{})
			go func() {
				done <- supervise(signals, func() {}, []worker{w}, func(_ context.Context, ready func()) int {
					ready()
					<-started
					close(reviewDone)
					return tc.exit
				}, func() error {
					return restartProcess(signals, lock, "/installed/sushisoup", args, original, func(binary string, gotArgs, gotEnv []string) error {
						select {
						case <-drained:
						default:
							t.Error("exec called before pass drained")
						}
						if newer, err := acquireLock(home, ""); err == nil {
							newer.Close()
						} else {
							t.Errorf("lock held during re-exec: %v", err)
						}
						if binary != "/installed/sushisoup" || !slices.Equal(gotArgs, args) || !slices.Equal(gotEnv, original) {
							t.Errorf("replacement received wrong executable, argv or environment")
						}
						restarted <- struct{}{}
						return nil
					})
				}, time.Millisecond, io.Discard)
			}()
			receive(t, reviewDone)
			if tc.signalDuringDrain {
				signalStop()
			}
			close(finish)
			code := receive(t, done)
			if tc.exit == 75 {
				require.Zero(t, code)
			} else {
				require.Equal(t, tc.exit, code)
			}
			require.Equal(t, tc.wantRestart, len(restarted) == 1)
			require.EqualValues(t, 1, calls.Load())
		})
	}
}

func TestSignalDrainsBoundedCLI(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSignalHelper$")
			cmd.Env = append(os.Environ(), "SUSHISOUP_TEST_UP_SIGNAL=1")
			stdout, err := cmd.StdoutPipe()
			require.NoError(t, err)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			require.NoError(t, cmd.Start())
			defer cmd.Wait()
			defer cmd.Process.Kill()
			lines := bufio.NewScanner(stdout)
			require.True(t, lines.Scan())
			require.Equal(t, "ready", lines.Text())
			require.NoError(t, cmd.Process.Signal(sig))
			require.True(t, lines.Scan())
			require.Equal(t, "drained", lines.Text())
			require.False(t, lines.Scan())
			require.NoError(t, cmd.Wait(), stderr.String())
		})
	}
}

func TestSignalHelper(t *testing.T) {
	if os.Getenv("SUSHISOUP_TEST_UP_SIGNAL") != "1" {
		return
	}
	signals, release := signal.NotifyContext(t.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	workers := []worker{{"cli", time.Millisecond, func(context.Context) int {
		cmd := runtimeenv.Command(runtimeenv.IsolateCLI(ctx), nil, "/bin/sh", "-c", "sleep 30 & wait")
		if err := cmd.Start(); err != nil {
			return 1
		}
		fmt.Println("ready")
		_ = cmd.Wait()
		fmt.Println("drained")
		return 0
	}}}
	code := supervise(signals, cancel, workers, func(ctx context.Context, ready func()) int {
		ready()
		<-ctx.Done()
		return 0
	}, func() error { return fmt.Errorf("unexpected exec") }, time.Millisecond, os.Stderr)
	os.Exit(code)
}

func TestSafeLogRedactsEffectiveSecrets(t *testing.T) {
	const database = "postgres://user:secret@localhost/database"
	const webhook = "https://hooks.example/private"
	env, err := runtimeenv.Resolve(os.Getwd, []string{runtimeenv.FileKey + "=", "SUSHISOUP_DATABASE_URL=" + database, "SUSHISOUP_SLACK_WEBHOOK_URL=" + webhook}, runtimeenv.AccountHome)
	require.NoError(t, err)
	var log bytes.Buffer
	out, diagnostics := safeWriters(env, &log, &log)
	fmt.Fprintf(out, "worker error %s\n", database)
	fmt.Fprintf(diagnostics, "worker panic %q\n", webhook)
	require.Equal(t, "worker error [redacted]\nworker panic \"[redacted]\"\n", log.String())
}
