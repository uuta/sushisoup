package runtimeenv

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func EnvLookup(environment []string, key string) (string, bool) {
	for i := len(environment) - 1; i >= 0; i-- {
		if value, ok := strings.CutPrefix(environment[i], key+"="); ok {
			return value, true
		}
	}
	return "", false
}

type cliContextKey struct{}

// IsolateCLI gives supervised commands their own process group. The supervisor
// can let them drain after a terminal interrupt and then cancel the entire group.
func IsolateCLI(ctx context.Context) context.Context {
	return context.WithValue(ctx, cliContextKey{}, true)
}

// Command resolves executables using the child's PATH when explicitly supplied.
func Command(ctx context.Context, environment []string, name string, args ...string) *exec.Cmd {
	makeCommand := func(path string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Env = environment
		if ctx.Value(cliContextKey{}) != nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Cancel = func() error {
				err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				if errors.Is(err, syscall.ESRCH) {
					return os.ErrProcessDone
				}
				return err
			}
			cmd.WaitDelay = time.Second
		}
		return cmd
	}
	path, override := EnvLookup(environment, "PATH")
	if !override || strings.ContainsRune(name, os.PathSeparator) || path == os.Getenv("PATH") {
		return makeCommand(name, args...)
	}
	for _, dir := range filepath.SplitList(path) {
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() && unix.Access(candidate, unix.X_OK) == nil {
			if !filepath.IsAbs(candidate) {
				return &exec.Cmd{Err: &exec.Error{Name: name, Err: exec.ErrDot}}
			}
			cmd := makeCommand(candidate, args...)
			cmd.Args[0] = name
			return cmd
		}
	}
	return &exec.Cmd{Err: &exec.Error{Name: name, Err: exec.ErrNotFound}}
}
