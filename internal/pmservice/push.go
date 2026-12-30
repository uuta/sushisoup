package pmservice

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

type gitReply struct {
	out, stderr string
	code        int
}

// pushGit ports base_sync._git: own session, 120 seconds, SIGKILL on
// timeout, then an unbounded pipe wait matching Python communicate().
func (w *worker) pushGit(wt string, args ...string) (gitReply, error) {
	cmd := runtimeenv.Command(context.Background(), w.d.Environment, w.d.Git, append([]string{"-C", wt}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return gitReply{}, reviewprotocol.NewError(reviewprotocol.ClassGitExecutionError, fmt.Sprintf("could not run git in %s: %s", wt, err))
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ctx, cancel := context.WithTimeout(w.d.cliContext(), duration(w.d.PushTimeout, 120*time.Second))
	defer cancel()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		// Only cmd's newly created group is ever signaled.
		if e := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); e != nil && !errors.Is(e, syscall.ESRCH) {
			_ = cmd.Process.Kill()
		}
		<-done
		return gitReply{}, reviewprotocol.NewError(reviewprotocol.ClassGitExecutionError, fmt.Sprintf("git %s timed out after 120s in %s", strings.Join(args, " "), wt))
	}
	if !utf8.Valid(stdout.Bytes()) || !utf8.Valid(stderr.Bytes()) {
		return gitReply{}, reviewprotocol.NewError(reviewprotocol.ClassUnicodeDecodeError, "git output is not UTF-8")
	}
	code := 0
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return gitReply{}, reviewprotocol.NewError(reviewprotocol.ClassGitExecutionError, err.Error())
	}
	return gitReply{universal(stdout.String()), universal(stderr.String()), code}, nil
}
func baseError(message string) error {
	return reviewprotocol.NewError(reviewprotocol.ClassBaseSyncError, message)
}
func (w *worker) gitOK(wt, what string, args ...string) (string, error) {
	r, e := w.pushGit(wt, args...)
	if e != nil {
		return "", e
	}
	if r.code != 0 {
		return "", baseError(fmt.Sprintf("could not %s in %s: %s", what, wt, pytext.Strip(r.stderr)))
	}
	return pytext.Strip(r.out), nil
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
func (w *worker) validateBranch(wt, branch, what string) error {
	if branch == "" {
		return baseError("refusing to use an empty branch name as " + what)
	}
	if strings.HasPrefix(branch, "-") {
		return baseError(fmt.Sprintf("refusing to use %s as %s: a branch name beginning with '-' is read by git as an option (e.g. --upload-pack=..., which would execute a program), not as a ref.", pyjson.Repr(branch), what))
	}
	if strings.HasPrefix(branch, "+") {
		return baseError(fmt.Sprintf("refusing to use %s as %s: a branch name beginning with '+' becomes git's force marker in a push refspec. Base recovery only performs plain non-force pushes.", pyjson.Repr(branch), what))
	}
	r, err := w.pushGit(wt, "check-ref-format", "refs/heads/"+branch)
	if err != nil {
		return err
	}
	if r.code != 0 {
		return baseError(fmt.Sprintf("refusing to use %s as %s: it is not a valid git branch name.", pyjson.Repr(branch), what))
	}
	return nil
}

var pushSHA = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

func (w *worker) push(wt, defaultBranch string, run *store.PMRun, head string) error {
	urls, err := w.gitOK(wt, "resolve feature-branch push destination", "remote", "get-url", "--push", "--all", "origin")
	if err != nil {
		return err
	}
	destinations := splitlines(urls)
	if len(destinations) != 1 || gh.RemoteRepository(destinations[0]) != run.Repository {
		return baseError("push destination does not match the assigned GitHub repository")
	}
	branch := run.Branch
	if branch == "" {
		return baseError("refusing to push: no expected feature branch was given. Base recovery must name the branch the run owns (feat/<issue>); an empty value is refused rather than treated as no constraint.")
	}
	if err = w.validateBranch(wt, branch, "the feature branch"); err != nil {
		return err
	}
	if defaultBranch != "" && branch == defaultBranch {
		return baseError(fmt.Sprintf("refusing to push: %s is the configured managed checkout branch. Base recovery only ever operates on an issue's own feature branch; it never modifies or pushes a base or managed checkout branch.", pyjson.Repr(branch)))
	}
	if defaultBranch != "" {
		if err = w.validateBranch(wt, defaultBranch, "the default branch"); err != nil {
			return err
		}
	}
	remoteDefault, err := w.remoteDefaultBranch(wt)
	if err != nil {
		return err
	}
	if err = w.validateBranch(wt, remoteDefault, "the remote default branch"); err != nil {
		return err
	}
	if branch == remoteDefault {
		return baseError(fmt.Sprintf("refusing to push: %s is the repository default branch. Base recovery only ever operates on an issue's own feature branch; it never modifies or pushes a base or default branch, whatever branch the caller names.", pyjson.Repr(branch)))
	}
	actual, err := w.gitOK(wt, "read current branch", "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return err
	}
	if actual != branch {
		return baseError(fmt.Sprintf("refusing to push: %s is on %s, not the expected feature branch %s. Base recovery only ever operates on the issue's own branch in its own worktree; it never modifies or pushes a base or default branch.", wt, pyjson.Repr(actual), pyjson.Repr(branch)))
	}
	if branch == run.ParentBranch {
		return baseError(fmt.Sprintf("refusing to push: the worktree is on the base branch %s. Base recovery only ever operates on the issue's own feature branch inside its own worktree.", pyjson.Repr(branch)))
	}
	if !pushSHA.MatchString(head) {
		return baseError("reviewed HEAD must be a lowercase commit SHA")
	}
	actual, err = w.gitOK(wt, "read reviewed HEAD", "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if actual != head {
		return baseError("local branch HEAD changed after the authorized review")
	}
	if err = w.checkClosingCommits(wt, remoteDefault, run, head); err != nil {
		return err
	}
	r, err := w.pushGit(wt, "push", destinations[0], "--", head+":refs/heads/"+branch)
	if err != nil {
		return err
	}
	if r.code != 0 {
		return baseError(fmt.Sprintf("git push origin %s failed in %s: %s", branch, wt, pytext.Strip(r.stderr)))
	}
	return nil
}

func (w *worker) remoteDefaultBranch(wt string) (string, error) {
	r, err := w.pushGit(wt, "ls-remote", "--symref", "--", "origin", "HEAD")
	if err != nil {
		return "", err
	}
	targets := []string{}
	valid := r.code == 0
	if valid {
		for _, line := range splitlines(r.out) {
			if !strings.HasPrefix(line, "ref: ") {
				continue
			}
			ref, name, ok := strings.Cut(line[5:], "\t")
			if !ok {
				valid = false
				break
			}
			if name == "HEAD" && strings.HasPrefix(ref, "refs/heads/") {
				targets = append(targets, strings.TrimPrefix(ref, "refs/heads/"))
			}
		}
	}
	if !valid || len(targets) != 1 {
		return "", baseError(fmt.Sprintf("refusing to push: the repository default branch could not be determined safely from remote 'origin' in %s. Recovery will not mutate a branch it cannot prove is not the current remote default; repair remote HEAD resolution and retry.", wt))
	}
	return targets[0], nil
}

func (w *worker) checkClosingCommits(wt, defaultBranch string, run *store.PMRun, head string) error {
	// Include every commit that could land on the default branch, even when
	// this PR first lands on an alternate base or the feature tip is published.
	log, err := w.gitOK(wt, "read commit messages against the remote default branch", "log", "-z", "--format=%H%x00%B", head, "^refs/remotes/origin/"+defaultBranch, "--")
	if err != nil {
		return prePR(prBranchPublicationFailed, "cannot check commit messages against the remote default branch; fetch origin and retry")
	}
	entries := strings.Split(log, "\x00")
	for i := 0; i+1 < len(entries); i += 2 {
		if pmprotocol.ClosesIssue(entries[i+1], run.Repository, run.Issue) {
			return prePR(prClosingReference, fmt.Sprintf("commit %s contains an issue-closing reference; submit a fresh reviewed HEAD with a non-closing reference", entries[i]))
		}
	}
	return nil
}
