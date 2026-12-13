package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/uuta/sushisoup/internal/runtimeenv"
)

type processInfo struct {
	Directory string
	HasTTY    bool
}

// lsof and ps are available on the macOS runner and Linux. NUL fields preserve
// cwd paths; ps reports controlling terminals independently of open file descriptors.
func processDirectories() (map[int]processInfo, error) {
	return processDirectoriesWithEnvironment(context.Background(), nil)
}

func processDirectoriesWithEnvironment(parent context.Context, environment []string) (map[int]processInfo, error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	read := func(name string, args ...string) ([]byte, error) {
		cmd := runtimeenv.Command(ctx, environment, name, args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		// Successful lsof output can warn about unrelated Docker overlay/nsfs mounts.
		if err != nil {
			return nil, fmt.Errorf("enumerate processes with %s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
	out, err := read("lsof", "-nP", "-a", "-d", "cwd", "-Fpn0")
	if err != nil {
		return nil, err
	}
	dirs, err := parseProcessDirectories(out)
	if err != nil {
		return nil, err
	}
	out, err = read("ps", "-axo", "pid=,tty=")
	if err != nil {
		return nil, err
	}
	terminals, err := parseProcessTerminals(out)
	if err != nil {
		return nil, err
	}
	processes := make(map[int]processInfo)
	for pid, dir := range dirs {
		// lsof itself and other short-lived processes may exit before ps runs.
		if tty, exists := terminals[pid]; exists {
			processes[pid] = processInfo{Directory: dir, HasTTY: tty}
		}
	}
	return processes, nil
}

func parseProcessTerminals(out []byte) (map[int]bool, error) {
	terminals := make(map[int]bool)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("invalid terminal data in ps output")
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 0 {
			return nil, fmt.Errorf("invalid process ID in ps output")
		}
		terminals[pid] = fields[1] != "?" && fields[1] != "??"
	}
	return terminals, nil
}

func parseProcessDirectories(out []byte) (map[int]string, error) {
	dirs := make(map[int]string)
	pid := 0
	for _, field := range bytes.Split(out, []byte{0}) {
		field = bytes.TrimPrefix(field, []byte{'\n'})
		if len(field) == 0 {
			continue
		}
		switch field[0] {
		case 'p':
			var err error
			pid, err = strconv.Atoi(string(field[1:]))
			if err != nil || pid <= 0 {
				return nil, fmt.Errorf("invalid process ID in lsof output")
			}
		case 'n':
			if pid == 0 || !filepath.IsAbs(string(field[1:])) {
				return nil, fmt.Errorf("invalid cwd in lsof output")
			}
			dirs[pid] = string(field[1:])
		}
	}
	return dirs, nil
}

func stopWorktreeProcesses(ctx context.Context, target string, environment []string) (int, int, error) {
	directories := func() (map[int]processInfo, error) { return processDirectoriesWithEnvironment(ctx, environment) }
	return terminateProcesses(target, 10*time.Second, time.Second, directories, syscall.Kill)
}

func terminateProcesses(target string, grace, killWait time.Duration, directories func() (map[int]processInfo, error), signal func(int, syscall.Signal) error) (int, int, error) {
	signaled := make(map[int]bool)
	stopped := make(map[int]bool)
	remaining := make(map[int]bool)
	scan := func() error {
		dirs, err := directories()
		if err != nil {
			return err
		}
		remaining = make(map[int]bool)
		terminalPID := 0
		for pid, process := range dirs {
			rel, err := filepath.Rel(target, process.Directory)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			remaining[pid] = true
			if process.HasTTY {
				terminalPID = pid
			}
		}
		for pid := range signaled {
			if _, exists := dirs[pid]; !exists {
				stopped[pid] = true
			}
		}
		// Preflight the entire selection before the caller can send any signal.
		if terminalPID != 0 {
			return fmt.Errorf("worktree is in use: PID %d has a controlling terminal", terminalPID)
		}
		return nil
	}
	// Each discovered PID owns its grace interval, including children first seen
	// while other processes are shutting down.
	type shutdown struct {
		signal   syscall.Signal
		deadline time.Time
	}
	states := make(map[int]shutdown)
	var signalErr error
	for {
		if err := scan(); err != nil {
			return len(stopped), len(remaining), err
		}
		if len(remaining) == 0 {
			return len(stopped), 0, nil
		}
		exhausted := false
		for pid := range remaining {
			state, known := states[pid]
			sig, wait := syscall.SIGTERM, grace
			switch {
			case !known:
				// Newly discovered processes always receive SIGTERM first.
			case time.Now().Before(state.deadline):
				continue
			case state.signal == syscall.SIGTERM:
				sig, wait = syscall.SIGKILL, killWait
			default:
				exhausted = true
				continue
			}
			err := signal(pid, sig)
			if err != nil && !errors.Is(err, syscall.ESRCH) {
				signalErr = errors.Join(signalErr, fmt.Errorf("signal PID %d: %w", pid, err))
			} else {
				signaled[pid] = true
			}
			states[pid] = shutdown{signal: sig, deadline: time.Now().Add(wait)}
		}
		if exhausted {
			return len(stopped), len(remaining), fmt.Errorf("processes remain after SIGKILL: %w", errors.Join(errors.New("termination incomplete"), signalErr))
		}
		poll := 50 * time.Millisecond
		for pid := range remaining {
			poll = min(poll, max(0, time.Until(states[pid].deadline)))
		}
		time.Sleep(poll)
	}
}
