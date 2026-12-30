package basesync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

type gitReply struct {
	out, stderr string
	code        int
}

// git ports base_sync._git: own session, 120 seconds, SIGKILL on
// timeout, with a bounded pipe wait even if a descendant escapes the session.
func (w *Runner) git(wt string, args ...string) (gitReply, error) {
	git := w.Git
	if git == "" {
		git = "git"
	}
	cmd := runtimeenv.Command(context.Background(), w.Environment, git, append([]string{"-C", wt}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return gitReply{}, &reviewprotocol.Error{Class: "GitExecutionError", Message: fmt.Sprintf("could not run git in %s: %s", wt, err)}
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timeout := w.timeout()
	if w.TimeoutFor != nil {
		if d := w.TimeoutFor(args); d != 0 {
			timeout = d
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var err error
	timedOut := false
	select {
	case err = <-done:
	case <-timer.C:
		// Only cmd's newly created group is ever signaled.
		if e := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); e != nil && !errors.Is(e, syscall.ESRCH) {
			_ = cmd.Process.Kill()
		}
		err = <-done
		timedOut = true
	}
	if !utf8.Valid(stdout.Bytes()) || !utf8.Valid(stderr.Bytes()) {
		return gitReply{}, &reviewprotocol.Error{Class: "UnicodeDecodeError", Message: "git output is not UTF-8"}
	}
	if timedOut {
		return gitReply{}, &reviewprotocol.Error{Class: "GitExecutionError", Message: fmt.Sprintf("git %s timed out after 120s in %s", strings.Join(args, " "), wt)}
	}
	code := 0
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		if e := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); e != nil && !errors.Is(e, syscall.ESRCH) {
			_ = cmd.Process.Kill()
		}
		return gitReply{}, &reviewprotocol.Error{Class: "GitExecutionError", Message: fmt.Sprintf("git %s could not complete in %s: %s", strings.Join(args, " "), wt, err)}
	}
	out := stdout.String()
	if !slices.Contains(args, "-z") {
		out = universal(out)
	}
	return gitReply{out, universal(stderr.String()), code}, nil
}
func baseError(message string) error {
	return &reviewprotocol.Error{Class: "BaseSyncError", Message: message}
}
func splitlines(s string) []string {
	lines := []string{}
	start := 0
	skipLF := false
	for i, r := range s {
		if skipLF && r == '\n' {
			start = i + 1
			skipLF = false
			continue
		}
		skipLF = false
		if r == '\n' || r == '\r' || r == '\v' || r == '\f' || r >= 0x1c && r <= 0x1e || r == 0x85 || r == 0x2028 || r == 0x2029 {
			lines = append(lines, s[start:i])
			start = i + len(string(r))
			skipLF = r == '\r'
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

// Runner owns each git process session. Zero Timeout retains the Python limit.
type Runner struct {
	resolveRun  func(string) (RunIdentity, error)
	Git         string
	Environment []string
	Timeout     time.Duration
	Clock       func() time.Time
	// TimeoutFor runs after process start; zero retains the normal deadline.
	TimeoutFor    func([]string) time.Duration
	AfterSnapshot func()
}

func (w *Runner) timeout() time.Duration {
	if w.Timeout != 0 {
		return w.Timeout
	}
	return 120 * time.Second
}
func universal(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}
func (w *Runner) ok(wt, what string, args ...string) (string, error) {
	r, e := w.git(wt, args...)
	if e != nil {
		return "", e
	}
	if r.code != 0 {
		msg := r.stderr
		if msg == "" {
			msg = r.out
		}
		return "", baseError(fmt.Sprintf("%s failed in %s: git %s: %s", what, wt, strings.Join(args, " "), pytext.Strip(msg)))
	}
	return pytext.Strip(r.out), nil
}
