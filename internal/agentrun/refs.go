package agentrun

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

// lockRefs keeps the owned update-ref process alive until the caller's DB
// transaction has committed. Signals are sent only to this process's PID.
func lockRefs(d Dependencies, tree, branch, head string) (release func(), err error) {
	ref := "refs/heads/" + branch
	if strings.ContainsFunc(ref, pytext.Space) {
		return nil, store.EngineerRejected("assigned branch is not a valid Git ref")
	}
	git := func(args ...string) (string, error) { return gittext.Text(d.Git, d.Environment, tree, args...) }
	verificationFailure := func() (func(), error) {
		return nil, store.EngineerRejected("could not verify the assigned branch and committed worktree HEAD")
	}
	if _, e := git("check-ref-format", ref); e != nil {
		return verificationFailure()
	}
	symbolic, e := git("symbolic-ref", "--quiet", "HEAD")
	if e != nil {
		return verificationFailure()
	}
	actual, e := checked(d, tree)
	if e != nil {
		return verificationFailure()
	}
	if strip(symbolic) != ref {
		return nil, store.EngineerRejected("worktree HEAD is not the assigned branch")
	}
	if actual != head {
		return nil, store.EngineerRejected("submitted HEAD does not match the actual committed worktree HEAD")
	}
	cmd := runtimeenv.Command(context.Background(), d.Environment, d.Git, "update-ref", "--stdin")
	cmd.Dir = tree
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdin, e := cmd.StdinPipe()
	if e != nil {
		return nil, e
	}
	stdout, e := cmd.StdoutPipe()
	if e != nil {
		return nil, e
	}
	stderr, e := cmd.StderrPipe()
	if e != nil {
		return nil, e
	}
	if e = cmd.Start(); e != nil {
		return nil, e
	}
	lines := make(chan string, 1)
	go func() {
		reader := bufio.NewReader(stdout)
		for {
			line, e := reader.ReadString('\n')
			if line != "" {
				lines <- line
			}
			if e != nil {
				close(lines)
				return
			}
		}
	}()
	go io.Copy(io.Discard, stderr)
	expect := func(want string) error {
		select {
		case got := <-lines:
			if got == want {
				return nil
			}
		case <-time.After(10 * time.Second):
		}
		return fmt.Errorf("git reference lock transaction was not acknowledged")
	}
	prepared := false
	done := make(chan error, 1)
	release = func() {
		if prepared {
			fmt.Fprint(stdin, "abort\n")
			_ = expect("abort: ok\n")
		}
		stdin.Close()
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
				}
			}
		}
		stdout.Close()
		stderr.Close()
	}
	defer func() {
		if err != nil {
			release()
		}
	}()
	if _, e = fmt.Fprint(stdin, "start\n"); e == nil {
		e = expect("start: ok\n")
	}
	if e == nil {
		_, e = fmt.Fprintf(stdin, "verify %s %s\nprepare\n", ref, head)
		if e == nil {
			e = expect("prepare: ok\n")
		}
	}
	if e != nil {
		return release, store.EngineerRejected("could not lock the assigned branch and worktree HEAD")
	}
	prepared = true
	path, e := git("rev-parse", "--git-path", "HEAD.lock")
	if e != nil {
		return release, store.EngineerRejected("could not lock the assigned branch and worktree HEAD")
	}
	path = strip(path)
	if !filepath.IsAbs(path) {
		path = filepath.Join(tree, path)
	}
	changed := func() (func(), error) {
		return release, store.EngineerRejected("worktree HEAD changed while acquiring the Git reference locks")
	}
	if _, e = os.Stat(path); e != nil {
		return changed()
	}
	symbolic, e = git("symbolic-ref", "--quiet", "HEAD")
	if e != nil {
		return release, store.EngineerRejected("could not lock the assigned branch and worktree HEAD")
	}
	if strip(symbolic) != ref {
		return changed()
	}
	actual, e = checked(d, tree)
	if e != nil {
		return release, store.EngineerRejected("could not lock the assigned branch and worktree HEAD")
	}
	if actual != head {
		return changed()
	}
	return release, nil
}
