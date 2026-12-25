package reviewprocess

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"
)

var claudeRenewal = make(chan struct{}, 1)

func renewClaude(o Options, config *os.File, declared, selected, program, worktree string, env []string) {
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	stopping := func() bool { return o.Cancelled() || !time.Now().Before(o.Deadline) }
	for !stopping() {
		select {
		case claudeRenewal <- struct{}{}:
			defer func() { <-claudeRenewal }()
			renewClaudeLocked(o, config, declared, selected, program, worktree, env, tick)
			return
		case <-tick.C:
		}
	}
}

func renewClaudeLocked(o Options, config *os.File, declared, selected, program, worktree string, env []string, tick *time.Ticker) {
	profile, err := resolveSandboxDirectory(declared, worktree)
	pinned, pinErr := descriptorPath(config)
	if err != nil || pinErr != nil || profile != pinned {
		return
	}
	// Claude can write to the selected profile. Only read regular credentials
	// that belong to it, without following file aliases.
	path := "/proc/self/fd/" + strconv.FormatUint(uint64(config.Fd()), 10) + "/.credentials.json"
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return
	}
	defer file.Close()
	if !singleRuntimeEnvLink(file) {
		return
	}
	var credentials struct {
		OAuth struct {
			ExpiresAt *int64 `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	raw, err := readRegularArtifact(file, maxArtifactBytes)
	if err != nil || json.Unmarshal(raw, &credentials) != nil || credentials.OAuth.ExpiresAt == nil ||
		time.Until(time.UnixMilli(*credentials.OAuth.ExpiresAt)) >= 5*time.Minute {
		return
	}
	safe, err := resolveOutsideWorktree(selected, worktree, false)
	if err != nil || inside(worktree, "/tmp") || program != selected && program != safe {
		return
	}
	checkout, err := openSandboxMountSource(worktree, true)
	if err != nil {
		return
	}
	defer checkout.Close()
	hostMounts, err := readHostMounts()
	if err != nil {
		return
	}
	location, err := descriptorMountLocation(checkout, hostMounts)
	if err != nil {
		return
	}
	protected := map[mountFilePath]struct{}{location: {}}
	for _, mount := range hostMounts {
		if mount.point != worktree && inside(worktree, mount.point) {
			protected[mount.view().backing] = struct{}{}
		}
	}
	dir, err := os.MkdirTemp("/tmp", "sushisoup-claude-renew-")
	if err != nil {
		return
	}
	defer os.RemoveAll(dir)
	cwd, profile := filepath.Join(dir, "work"), filepath.Join(dir, "profile")
	bwrap := systemBubblewrap()
	unshare := systemUnshare()
	if bwrap == "" || unshare == "" || os.Mkdir(cwd, 0700) != nil || os.Mkdir(profile, 0700) != nil {
		return
	}
	readyR, readyW, err := os.Pipe()
	if err != nil {
		return
	}
	defer readyR.Close()
	defer readyW.Close()
	approvalR, approvalW, err := os.Pipe()
	if err != nil {
		return
	}
	defer approvalR.Close()
	defer approvalW.Close()
	reportR, reportW, err := os.Pipe()
	if err != nil {
		return
	}
	defer reportR.Close()
	defer reportW.Close()
	// PID 1 waits for launcher children it adopts. Killing PID 1 makes
	// Linux terminate and reap the namespace before Wait returns.
	// Hide the candidate while leaving the host writable and PATH intact.
	// Wait for approval in case the runner exits before Pdeathsig is set.
	argv := privateMountArgv(unshare, []string{bwrap, "--unshare-user", "--disable-userns", "--bind", "/", "/", "--dev-bind", "/dev", "/dev", "--tmpfs", worktree,
		"--bind-fd", "3", profile, "--chdir", cwd, "--", "/bin/sh", "-c",
		`printf '\002'; /bin/cat /proc/self/mountinfo || exit; printf '\000'; read -r ready && [ "$ready" = go ] || exit; exec "$@" </dev/null >/dev/null`,
		"claude-approval",
		program, "-p", "/cost", "--no-session-persistence", "--strict-mcp-config",
		"--setting-sources", "", "--settings", claudeNoHooks})
	cmd := exec.Command("/bin/sh", append([]string{"-c",
		`read -r ready <&4 || exit; exec 4<&-; "$@"; while kill -0 -1 2>/dev/null; do /bin/sleep .02; done`,
		"claude-renewal"}, argv...)...)
	cmd.Dir = cwd
	cmd.Env = append(slices.Clone(env), "TMPDIR="+cwd, "CLAUDE_CONFIG_DIR="+profile)
	cmd.ExtraFiles = []*os.File{config, readyR}
	cmd.Stdin, cmd.Stdout = approvalR, reportW
	uid, gid := os.Getuid(), os.Getgid()
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID,
		Pdeathsig:   syscall.SIGKILL,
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
	readyR.Close()
	approvalR.Close()
	reportW.Close()
	if !stopping() {
		_, _ = readyW.WriteString("go\n")
	}
	readyW.Close()
	mounts, err := bubblewrapLaunchMounts(reportR, deadline)
	if err != nil || !renewalMountsHideCheckout(mounts, protected) || stopping() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return
	}
	_, _ = approvalW.WriteString("go\n")
	approvalW.Close()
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

// Check the private mount view before starting Claude. Overlaying the
// checkout's canonical name can leave other views of its backing files.
func renewalMountsHideCheckout(mounts map[string]hostMount, protected map[mountFilePath]struct{}) bool {
	cover := privateMountCover(mounts)
	if cover == nil {
		return false
	}
	for _, mount := range mounts {
		for tree := range protected {
			view, location, exposed, err := mount.tmpView(tree)
			if err != nil {
				return false
			}
			if !exposed {
				continue
			}
			top, ok := cover(view)
			actual, backing, exposed, err := top.tmpView(tree)
			if !ok || err != nil || exposed && actual == view && backing == location {
				return false
			}
		}
	}
	return true
}
