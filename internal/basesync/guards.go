package basesync

import (
	"fmt"
	"github.com/uuta/sushisoup/internal/pytext"
	"regexp"
	"strings"
)

// Python re.match's $ accepts a single final LF.
var remoteName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

func validateRemote(remote string) error {
	if !remoteName.MatchString(strings.TrimSuffix(remote, "\n")) {
		return baseError(fmt.Sprintf("refusing to use %s as a git remote: a remote must be a plain name and must not begin with '-', which git would read as an option.", pytext.Repr(remote)))
	}
	return nil
}
func (w *Runner) validateBranch(wt, branch, what string) error {
	if branch == "" {
		return baseError("refusing to use an empty branch name as " + what)
	}
	if strings.HasPrefix(branch, "-") {
		return baseError(fmt.Sprintf("refusing to use %s as %s: a branch name beginning with '-' is read by git as an option (e.g. --upload-pack=..., which would execute a program), not as a ref.", pytext.Repr(branch), what))
	}
	if strings.HasPrefix(branch, "+") {
		return baseError(fmt.Sprintf("refusing to use %s as %s: a branch name beginning with '+' becomes git's force marker in a push refspec. Base recovery only performs plain non-force pushes.", pytext.Repr(branch), what))
	}
	r, e := w.git(wt, "check-ref-format", "refs/heads/"+branch)
	if e != nil {
		return e
	}
	if r.code != 0 {
		return baseError(fmt.Sprintf("refusing to use %s as %s: it is not a valid git branch name.", pytext.Repr(branch), what))
	}
	return nil
}
func (w *Runner) currentBranch(wt string) (string, error) {
	b, e := w.ok(wt, "reading HEAD", "rev-parse", "--abbrev-ref", "HEAD")
	if e != nil {
		return "", e
	}
	if b == "HEAD" {
		return "", baseError(fmt.Sprintf("%s is on a detached HEAD; base recovery needs the issue's feature branch checked out", wt))
	}
	return b, nil
}
func assertNotBase(branch, base, action string) error {
	if branch == base {
		return baseError(fmt.Sprintf("refusing to %s: the worktree is on the base branch %s. Base recovery only ever operates on the issue's own feature branch inside its own worktree.", action, pytext.Repr(base)))
	}
	return nil
}
func (w *Runner) resolveDefault(wt, supplied, remote string, fresh bool) (string, error) {
	if e := validateRemote(remote); e != nil {
		return "", e
	}
	if supplied != "" {
		if e := w.validateBranch(wt, supplied, "the default branch"); e != nil {
			return "", e
		}
	}
	if fresh {
		r, e := w.git(wt, "ls-remote", "--symref", "--", remote, "HEAD")
		if e != nil {
			return "", e
		}
		if r.code != 0 {
			return "", nil
		}
		targets := []string{}
		for _, line := range splitlines(r.out) {
			if !strings.HasPrefix(line, "ref: ") {
				continue
			}
			ref, name, ok := strings.Cut(line[5:], "\t")
			if !ok {
				return "", nil
			}
			if name == "HEAD" && strings.HasPrefix(ref, "refs/heads/") {
				targets = append(targets, strings.TrimPrefix(ref, "refs/heads/"))
			}
		}
		if len(targets) != 1 {
			return "", nil
		}
		return targets[0], w.validateBranch(wt, targets[0], "the remote default branch")
	}
	r, e := w.git(wt, "symbolic-ref", "--quiet", "--short", "refs/remotes/"+remote+"/HEAD")
	if e != nil {
		return "", e
	}
	head := pytext.Strip(r.out)
	if r.code != 0 || !strings.HasPrefix(head, remote+"/") {
		return "", nil
	}
	b := strings.TrimPrefix(head, remote+"/")
	return b, w.validateBranch(wt, b, "the clone-local default branch")
}
func (w *Runner) assertBranch(wt, expected, action, managed, remote string, fresh bool) (string, error) {
	if expected == "" {
		return "", baseError(fmt.Sprintf("refusing to %s: no expected feature branch was given. Base recovery must name the branch the run owns (feat/<issue>); an empty value is refused rather than treated as no constraint.", action))
	}
	if e := w.validateBranch(wt, expected, "the feature branch"); e != nil {
		return "", e
	}
	if managed != "" && expected == managed {
		return "", baseError(fmt.Sprintf("refusing to %s: %s is the configured managed checkout branch. Base recovery only ever operates on an issue's own feature branch; it never modifies or pushes a base or managed checkout branch.", action, pytext.Repr(expected)))
	}
	def, e := w.resolveDefault(wt, managed, remote, fresh)
	if e != nil {
		return "", e
	}
	if def == "" && fresh {
		return "", baseError(fmt.Sprintf("refusing to %s: the repository default branch could not be determined safely from remote %s in %s. Recovery will not mutate a branch it cannot prove is not the current remote default; repair remote HEAD resolution and retry.", action, pytext.Repr(remote), wt))
	}
	if def != "" && expected == def {
		return "", baseError(fmt.Sprintf("refusing to %s: %s is the repository default branch. Base recovery only ever operates on an issue's own feature branch; it never modifies or pushes a base or default branch, whatever branch the caller names.", action, pytext.Repr(expected)))
	}
	actual, e := w.currentBranch(wt)
	if e != nil {
		return "", e
	}
	if actual != expected {
		return "", baseError(fmt.Sprintf("refusing to %s: %s is on %s, not the expected feature branch %s. Base recovery only ever operates on the issue's own branch in its own worktree; it never modifies or pushes a base or default branch.", action, wt, pytext.Repr(actual), pytext.Repr(expected)))
	}
	return actual, nil
}
func (w *Runner) Abort(wt, branch, managed, remote string) error {
	if _, e := w.assertBranch(wt, branch, "abort a merge", managed, remote, true); e != nil {
		return e
	}
	r, e := w.git(wt, "merge", "--abort")
	if e != nil {
		return e
	}
	if r.code != 0 {
		return baseError(fmt.Sprintf("git merge --abort failed in %s: %s", wt, pytext.Strip(r.stderr)))
	}
	return nil
}
func (w *Runner) Push(wt, base, branch, managed, remote string) (string, error) {
	b, e := w.assertBranch(wt, branch, "push", managed, remote, true)
	if e != nil {
		return "", e
	}
	if e = assertNotBase(b, base, "push"); e != nil {
		return "", e
	}
	if e = validateRemote(remote); e != nil {
		return "", e
	}
	r, e := w.git(wt, "push", remote, "--", b+":refs/heads/"+b)
	if e != nil {
		return "", e
	}
	if r.code != 0 {
		return "", baseError(fmt.Sprintf("git push %s %s failed in %s: %s", remote, b, wt, pytext.Strip(r.stderr)))
	}
	return b, nil
}
