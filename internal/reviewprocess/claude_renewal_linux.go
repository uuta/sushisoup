package reviewprocess

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var claudeRenewal = make(chan struct{}, 1)

func renewClaude(o Options, config *os.File, selected, program, worktree string, search, env []string) {
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	stopping := func() bool { return o.Cancelled() || !time.Now().Before(o.Deadline) }
	for !stopping() {
		select {
		case claudeRenewal <- struct{}{}:
			defer func() { <-claudeRenewal }()
			renewClaudeLocked(o, config, selected, program, worktree, search, env, tick)
			return
		case <-tick.C:
		}
	}
}

func renewClaudeLocked(o Options, config *os.File, selected, program, worktree string, search, env []string, tick *time.Ticker) {
	var credentials struct {
		OAuth struct {
			ExpiresAt *int64 `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	configDir := "/proc/self/fd/"
	raw, err := ReadArtifact(configDir + strconv.FormatUint(uint64(config.Fd()), 10) + "/.credentials.json")
	if err != nil || json.Unmarshal(raw, &credentials) != nil || credentials.OAuth.ExpiresAt == nil ||
		time.Until(time.UnixMilli(*credentials.OAuth.ExpiresAt)) >= 5*time.Minute {
		return
	}
	safe, err := resolveOutsideWorktree(selected, worktree, false)
	if err != nil || inside(worktree, "/tmp") || program != selected && program != safe {
		return
	}
	dir, err := os.MkdirTemp("/tmp", "sushisoup-claude-renew-")
	if err != nil {
		return
	}
	defer os.RemoveAll(dir)
	search = trustedRenewalPath(search, worktree)
	if len(search) == 0 {
		search = []string{"/dev/null"} // An empty PATH searches the working directory.
	}
	// PID 1 waits for launcher children it adopts. Killing PID 1 makes
	// Linux terminate and reap the namespace before Wait returns.
	cmd := exec.Command("/bin/sh", "-c", `"$@"; while kill -0 -1 2>/dev/null; do /bin/sleep .02; done`,
		"claude-renewal", program, "-p", "/cost", "--no-session-persistence", "--strict-mcp-config",
		"--setting-sources", "", "--settings", claudeNoHooks)
	cmd.Dir = dir
	cmd.Env = append(slices.Clone(env), "TMPDIR="+dir, "CLAUDE_CONFIG_DIR="+configDir+"3", "PATH="+strings.Join(search, ":"))
	cmd.ExtraFiles = []*os.File{config}
	uid, gid := os.Getuid(), os.Getgid()
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: uid, HostID: uid, Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: gid, HostID: gid, Size: 1}},
	}
	timeout := o.claudeRenewalTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	deadline := o.Deadline
	if limit := time.Now().Add(timeout); limit.Before(deadline) {
		deadline = limit
	}
	stopping := func() bool { return o.Cancelled() || !time.Now().Before(deadline) }
	if stopping() || cmd.Start() != nil {
		return
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
wait:
	for {
		select {
		case <-done:
			return
		case <-timer.C:
			break wait
		case <-tick.C:
			if o.Cancelled() {
				break wait
			}
		}
	}
	_ = cmd.Process.Kill()
	<-done
}

// A trusted shim may reach any executable name through PATH. Keep only
// directories whose entries cannot traverse the candidate worktree.
func trustedRenewalPath(search []string, worktree string) []string {
	var trusted []string
	for _, dir := range search {
		resolved, err := resolveSandboxDirectory(dir, worktree)
		if err != nil {
			continue
		}
		entries, err := os.ReadDir(resolved)
		if err != nil {
			continue
		}
		safe := !slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
			if entry.Type()&os.ModeSymlink == 0 {
				return false
			}
			_, err := resolveOutsideWorktree(filepath.Join(resolved, entry.Name()), worktree, false)
			return err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ELOOP)
		})
		if safe {
			trusted = append(trusted, resolved)
		}
	}
	return trusted
}
