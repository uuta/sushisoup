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

	"golang.org/x/sys/unix"
)

var claudeRenewal = make(chan struct{}, 1)

func (o Options) renewClaudeSignIn(worktree, selected, launcher, program, home, config string, configFD *os.File, search, env []string) {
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

	if home == "" && config == "" {
		return
	}
	credentialsDir := filepath.Join(home, ".claude")
	if configFD != nil {
		current, err := os.Stat(config)
		pinned, statErr := configFD.Stat()
		if err != nil || statErr != nil || !os.SameFile(current, pinned) {
			return
		}
		credentialsDir = config
	}
	var credentials struct {
		OAuth struct {
			ExpiresAt *int64 `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	raw, err := ReadArtifact(filepath.Join(credentialsDir, ".credentials.json"))
	if err != nil || json.Unmarshal(raw, &credentials) != nil || credentials.OAuth.ExpiresAt == nil ||
		*credentials.OAuth.ExpiresAt >= time.Now().Add(5*time.Minute).UnixMilli() {
		return
	}
	trusted, err := resolveOutsideWorktree(selected, worktree, false)
	if err != nil || trusted != program {
		return
	}
	// A host launcher can find its interpreter and helpers through PATH.
	hostSearch := make([]string, 0, len(search))
	for _, entry := range search {
		if _, err := resolveSandboxDirectory(entry, worktree); err == nil {
			hostSearch = append(hostSearch, entry)
		}
	}
	parent, err := filepath.EvalSymlinks("/tmp")
	if err != nil || inside(worktree, parent) {
		return
	}
	dir, err := os.MkdirTemp(parent, "sushisoup-claude-renew-")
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
	// Use host equivalents for the sandbox's config and scratch mounts.
	hostEnv := append(slices.Clone(env), "TMPDIR="+dir, "PATH="+strings.Join(hostSearch, ":"))
	if home != "" {
		hostEnv = append(hostEnv, "HOME="+home)
	}
	if config != "" {
		hostEnv = append(hostEnv, "CLAUDE_CONFIG_DIR="+config)
	}
	cmd := exec.Command(launcher, "-p", "/cost", "--no-session-persistence", "--strict-mcp-config",
		"--setting-sources", "", "--settings", `{"disableAllHooks":true}`)
	cmd.Dir, cmd.Env = dir, hostEnv
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if renewalCtx.Err() != nil || o.Cancelled() || cmd.Start() != nil {
		return
	}
	// Observe leader exit without reaping it. Its PID stays reserved while
	// the remaining group is stopped, including when the leader exits first.
	leaderExited := make(chan struct{})
	go func() {
		defer close(leaderExited)
		var status unix.Siginfo
		for unix.Waitid(unix.P_PID, cmd.Process.Pid, &status, unix.WEXITED|unix.WNOWAIT, nil) == unix.EINTR {
		}
	}()
	select {
	case <-leaderExited:
	case <-renewalCtx.Done():
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	<-leaderExited
	_ = cmd.Wait()
}
