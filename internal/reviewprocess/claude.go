package reviewprocess

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

var claudeRenewal = make(chan struct{}, 1)

func (o Options) renewClaudeSignIn(program string, env []string) {
	if o.Cancelled() {
		return
	}
	ctx, cancel := context.WithDeadline(context.Background(), o.Deadline)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if o.Cancelled() {
					cancel()
					return
				}
			}
		}
	}()
	defer func() { cancel(); <-done }()
	select {
	case claudeRenewal <- struct{}{}:
		defer func() { <-claudeRenewal }()
	case <-ctx.Done():
		return
	}

	home, _ := o.LookupEnv("HOME")
	config, _ := o.LookupEnv("CLAUDE_CONFIG_DIR")
	if home == "" && config == "" {
		return
	}
	// Keep the host paths corresponding to the sandbox's mounted paths.
	env = slices.Clone(env)
	for i, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if (key == "HOME" || key == "CLAUDE_CONFIG_DIR") && value != "" && !filepath.IsAbs(value) {
			env[i] = key + "=" + filepath.Join(o.Worktree, value)
		}
	}
	if config == "" {
		config = filepath.Join(home, ".claude")
	}
	if !filepath.IsAbs(config) {
		config = filepath.Join(o.Worktree, config)
	}
	var credentials struct {
		OAuth struct {
			ExpiresAt *int64 `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	raw, err := ReadArtifact(filepath.Join(config, ".credentials.json"))
	if err != nil || json.Unmarshal(raw, &credentials) != nil || credentials.OAuth.ExpiresAt == nil ||
		*credentials.OAuth.ExpiresAt >= time.Now().Add(5*time.Minute).UnixMilli() {
		return
	}
	worktree, err := filepath.EvalSymlinks(o.Worktree)
	if err != nil || inside(worktree, "/tmp") {
		return
	}
	dir, err := os.MkdirTemp("/tmp", "sushisoup-claude-renew-")
	if err != nil {
		return
	}
	defer os.RemoveAll(dir)
	timeout := o.claudeRenewalTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	renewalCtx, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	cmd := exec.CommandContext(renewalCtx, program, "-p", "/cost", "--no-session-persistence", "--strict-mcp-config")
	cmd.Dir, cmd.Env = dir, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	_ = cmd.Run()
}
