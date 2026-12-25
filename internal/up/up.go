package up

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/escape"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/launcher"
	"github.com/uuta/sushisoup/internal/monitor"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pmservice"
	"github.com/uuta/sushisoup/internal/projector"
	"github.com/uuta/sushisoup/internal/prwatcher"
	"github.com/uuta/sushisoup/internal/reviewservice"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
	"golang.org/x/sys/unix"
)

type worker struct {
	name     string
	interval time.Duration
	run      func(context.Context) int
}

func Command(args []string, load runtimeenv.Loader, out, errout io.Writer) int {
	originalArgs := append([]string{os.Args[0], "up"}, args...)
	originalEnv := os.Environ()

	flags := flag.NewFlagSet("up", flag.ContinueOnError)
	flags.SetOutput(errout)
	path := flags.String("config", "", "repositories config path")
	lock := flags.String("lock-file", "", "supervisor lock path")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		flags.Usage()
		return 2
	}
	explicit := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			explicit = true
		}
	})

	signals, release := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer release()
	// External commands get a grace period to finish. The DB sessions used to
	// fence writes remain alive until the workers return.
	cli, cancel := context.WithCancel(context.Background())
	defer cancel()
	env, err := load()
	if err != nil {
		fmt.Fprintln(errout, err)
		return 1
	}
	env = env.WithCommandContext(runtimeenv.IsolateCLI(cli))
	output, diagnostics := safeWriters(env, out, errout)
	fail := func(err error) int {
		fmt.Fprintf(diagnostics, "up: %v\n", err)
		return 1
	}
	if _, _, err := store.Environment(env.Get); err != nil {
		return fail(err)
	}
	if err := herdr.ValidateServerMode(env.Lookup("SUSHISOUP_HERDR_SERVER_MODE")); err != nil {
		return fail(err)
	}
	binary, err := reviewservice.CaptureExecutable()
	if err != nil {
		return fail(err)
	}
	home, err := env.Home()
	if err != nil {
		return fail(err)
	}
	file, err := acquireLock(home, *lock)
	if err != nil {
		return fail(err)
	}
	defer file.Close()
	configPath, err := resolveConfig(runtimeenv.IsolateCLI(signals), home, *path, explicit, env.Child())
	if signals.Err() != nil {
		return 0
	}
	if err != nil {
		return fail(err)
	}

	resolved := func() (runtimeenv.Environment, error) { return env, nil }
	workers := periodicWorkers(configPath, nil, func(stop context.Context, name string, args []string) int {
		if name == "claude-sign-in" {
			return renewClaudeSignIn(env, 30*time.Second)
		}
		if err := checkConfigFile(configPath); err != nil {
			fmt.Fprintf(diagnostics, "%s: config unavailable: %v\n", name, err)
			return 1
		}
		switch name {
		case "launcher":
			return launcher.Command(args, ".", resolved, output, diagnostics)
		case "pm-step-service":
			return pmservice.SupervisedCommand(args, ".", resolved, stop, output, diagnostics)
		case "pr-watcher":
			return prwatcher.SupervisedWatcherCommand(args, resolved, output, diagnostics)
		case "issue-label-projector":
			return projector.Command(args, resolved, output, diagnostics)
		case "workflow-monitor":
			return monitor.Command(args, resolved, output, diagnostics)
		case "escape-observer":
			return escape.Command(args, resolved, output, diagnostics)
		default:
			panic("unknown periodic worker")
		}
	})
	review := func(stop context.Context, ready func()) int {
		return reviewservice.SupervisedCommand([]string{"serve", "--config", configPath}, ".", resolved, stop, binary, ready, output, diagnostics)
	}
	return supervise(signals, cancel, workers, review, func() error {
		return restartProcess(signals, file, binary.Path, originalArgs, originalEnv, syscall.Exec)
	}, 2*time.Second, diagnostics)
}

func restartProcess(signals context.Context, lock *os.File, binary string, args, env []string, replace func(string, []string, []string) error) error {
	if err := lock.Close(); err != nil {
		return err
	}
	if signals.Err() != nil {
		return nil
	}
	return replace(binary, args, env)
}

func periodicWorkers(path string, intervals map[string]time.Duration, run func(context.Context, string, []string) int) []worker {
	commands := []struct {
		name     string
		interval time.Duration
	}{
		{"launcher", 15 * time.Second},
		{"pm-step-service", 5 * time.Second},
		{"pr-watcher", 20 * time.Second},
		{"issue-label-projector", 10 * time.Second},
		{"workflow-monitor", 5 * time.Minute},
		{"escape-observer", 5 * time.Minute},
		{"claude-sign-in", time.Minute},
	}
	workers := make([]worker, 0, len(commands))
	for _, c := range commands {
		interval := c.interval
		if value := intervals[c.name]; value > 0 {
			interval = value
		}
		var args []string
		switch c.name {
		case "claude-sign-in":
		case "launcher":
			args = []string{"--config", path}
		default:
			args = []string{"--config", path, "--once"}
		}
		workers = append(workers, worker{c.name, interval, func(stop context.Context) int {
			return run(stop, c.name, args)
		}})
	}
	return workers
}

func supervise(signals context.Context, cancelCLI func(), workers []worker,
	review func(context.Context, func()) int, restart func() error, grace time.Duration, log io.Writer) int {
	stop, drain := context.WithCancel(signals)
	defer drain()
	ready := make(chan struct{})
	reviewExit := make(chan int, 1)
	go func() {
		code := pass("review-service", func() int { return review(stop, func() { close(ready) }) }, log)
		drain()
		reviewExit <- code
	}()
	var running sync.WaitGroup
	select {
	case <-ready:
		for _, w := range workers {
			running.Go(func() { w.loop(stop, log) })
		}
	case <-stop.Done():
	}

	<-stop.Done()
	// A binary replacement waits for active passes to reach their own end.
	// An operator signal or a stopped review service can interrupt CLI work.
	interruptCLI, interrupt := context.WithCancel(signals)
	defer interrupt()
	waiting := make(chan struct{})
	defer close(waiting)
	go func() {
		select {
		case <-interruptCLI.Done():
		case <-waiting:
			return
		}
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancelCLI()
		case <-waiting:
		}
	}()
	code := <-reviewExit
	if code != 75 {
		interrupt()
	}
	running.Wait()
	if signals.Err() != nil && code != reviewservice.ExitUnconfirmedReview {
		return 0
	}
	if code == 75 {
		if err := restart(); err != nil {
			fmt.Fprintf(log, "up: could not restart sushisoup (%T)\n", err)
			return 1
		}
		return 0
	}
	if code != 0 {
		fmt.Fprintf(log, "up: review-service exited with code %d\n", code)
	}
	return code
}

func pass(name string, run func() int, log io.Writer) (code int) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(log, "up: %s panicked (%T)\n", name, r)
			code = 1
		}
	}()
	return run()
}

func (w worker) loop(stop context.Context, log io.Writer) {
	for stop.Err() == nil {
		if code := pass(w.name, func() int { return w.run(stop) }, log); code != 0 {
			fmt.Fprintf(log, "up: %s pass exited with code %d\n", w.name, code)
		}
		timer := time.NewTimer(w.interval)
		select {
		case <-timer.C:
		case <-stop.Done():
		}
		timer.Stop()
	}
}

func resolveConfig(ctx context.Context, home, path string, explicit bool, child []string) (string, error) {
	var checkout string
	if !explicit {
		var err error
		_, checkout, err = launcher.CheckoutPathsContext(ctx, ".", child)
		if err != nil {
			return "", err
		}
	}
	path, err := launcher.FindConfig(checkout, home, path, explicit)
	if err != nil {
		return "", err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if err := checkConfigFile(path); err != nil {
		return "", err
	}
	if _, err := config.LoadRepositoriesContext(ctx, path, child); err != nil {
		return "", err
	}
	if _, err := config.LoadMaxActiveRunsContext(ctx, path, child); err != nil {
		return "", err
	}
	if _, err := config.LoadWorkflowMonitorContext(ctx, path, child); err != nil {
		return "", err
	}
	return path, nil
}

func checkConfigFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("config must be a regular file: %s", path)
	}
	return nil
}

func acquireLock(home, path string) (*os.File, error) {
	statePath := filepath.Join(home, ".local/state/sushisoup")
	var file *os.File
	if path == "" {
		dir, err := pathutil.OpenDirectoryBelow(home, ".local/state/sushisoup", 0700)
		if err != nil {
			return nil, err
		}
		defer dir.Close()
		path = filepath.Join(statePath, "up.lock")
		fd, err := unix.Openat(int(dir.Fd()), "up.lock", unix.O_CREAT|unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: path, Err: err}
		}
		file = os.NewFile(uintptr(fd), path)
	} else {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, err
		}
		opened, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
		if err != nil {
			return nil, err
		}
		file = opened
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("up lock must be a regular file: %s", path)
	}
	if err == nil {
		for _, name := range []string{"pm-step-service.lock", "review-service.lock"} {
			if other, statErr := os.Stat(filepath.Join(statePath, name)); statErr == nil && os.SameFile(info, other) {
				err = fmt.Errorf("up requires a lock independent of %s", name)
				break
			}
		}
	}
	if err == nil {
		if lockErr := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); lockErr != nil {
			err = fmt.Errorf("cannot acquire supervisor lock %q: %w", path, lockErr)
		}
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func safeWriters(env runtimeenv.Environment, out, errout io.Writer) (io.Writer, io.Writer) {
	var replacements []string
	add := func(value string) {
		if value != "" {
			replacements = append(replacements, value, "[redacted]", strconv.Quote(value), `"[redacted]"`)
		}
	}
	for _, key := range []string{"SUSHISOUP_DATABASE_URL", "SUSHISOUP_SLACK_WEBHOOK_URL", "GH_TOKEN", "GITHUB_TOKEN", "PGPASSWORD"} {
		add(env.Get(key))
	}
	if database, err := url.Parse(env.Get("SUSHISOUP_DATABASE_URL")); err == nil {
		if password, ok := database.User.Password(); ok {
			add(password)
		}
		add(database.Query().Get("password"))
	}
	replace := strings.NewReplacer(replacements...)
	var mu sync.Mutex
	return safeWriter{out, &mu, replace}, safeWriter{errout, &mu, replace}
}

type safeWriter struct {
	out     io.Writer
	mu      *sync.Mutex
	replace *strings.Replacer
}

func (w safeWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, err := io.WriteString(w.out, w.replace.Replace(string(p)))
	if err != nil {
		return 0, err
	}
	return len(p), nil
}
