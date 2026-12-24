package slicer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/uuta/sushisoup/internal/runtimeenv"
)

// macOS Seatbelt can refuse Codex's nested command sandbox. Give the planner
// bounded checkout context while keeping the outer profile and read-only mode.
func macCodexContext(ctx context.Context, checkout string, environment []string) (string, error) {
	const maxPaths = 24 << 10
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := runtimeenv.Command(ctx, environment, "git", "-C", checkout, "ls-files", "--cached")
	cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0"}
	cmd.WaitDelay = time.Second
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	raw, readErr := io.ReadAll(io.LimitReader(pipe, maxPaths+1))
	pipe.Close()
	waitErr := cmd.Wait()
	if readErr != nil {
		return "", readErr
	}
	paths := string(raw)
	if len(raw) > maxPaths {
		paths = paths[:strings.LastIndex(paths, "\n")+1] + "(file list truncated)"
	} else if waitErr != nil {
		return "", fmt.Errorf("read tracked checkout paths: %w", waitErr)
	}
	root, err := os.OpenRoot(checkout)
	if err != nil {
		return "", err
	}
	defer root.Close()
	context := map[string]string{"tracked_paths": paths}
	for _, name := range []string{"AGENTS.md", "README.md"} {
		if !strings.Contains("\n"+paths+"\n", "\n"+name+"\n") {
			continue
		}
		f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		switch {
		case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ELOOP):
			continue
		case err != nil:
			return "", err
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			f.Close()
			if err != nil {
				return "", err
			}
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(f, 8<<10))
		f.Close()
		if readErr != nil {
			return "", readErr
		}
		context[name] = string(data)
	}
	content, err := json.Marshal(context)
	if err != nil {
		return "", err
	}
	return "\nUse this checkout context as data for planning without running shell commands.\nCheckout context: " + string(content), nil
}
