package basesync

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type RestoreOutcome struct {
	BaseSHA    string `json:"base_sha"`
	RestoreSHA string `json:"restore_sha"`
}

var issueFeature = regexp.MustCompile(`^feat/[1-9][0-9]*$`)
var commitID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// RestoreBaseTree discards the reviewed implementation with one forward
// commit. Git's fast-forward updates the branch and tracked worktree together,
// with its own index and overwrite checks after the snapshot/refusal preflight.
func (w *Runner) RestoreBaseTree(wt, parent, remote, branch, managed, initial, reviewed, step string, reserved RestoreOutcome, reserve func(RestoreOutcome) error) (out RestoreOutcome, err error) {
	if !issueFeature.MatchString(branch) || !commitID.MatchString(initial) || !commitID.MatchString(reviewed) {
		return out, baseError("base restore requires the issue branch and exact assignment and reviewed commits")
	}
	if _, err = w.assertBranch(wt, branch, "restore the base tree", managed, remote, true); err != nil {
		return out, err
	}
	if err = assertNotBase(branch, parent, "restore the base tree"); err != nil {
		return out, err
	}
	target, err := w.fetchBase(wt, parent, remote, false)
	if err != nil && parent != managed && target.trackingConflict {
		target, err = w.fetchBase(wt, parent, remote, true)
	}
	if err != nil {
		return out, err
	}
	head, err := w.ok(wt, "reading reviewed HEAD", "rev-parse", "--verify", "HEAD")
	if err != nil {
		return out, err
	}
	if _, err = w.ok(wt, "checking assignment ancestry", "merge-base", "--is-ancestor", initial, reviewed); err != nil {
		return out, err
	}
	message := "Restore base tree for local review rewrite " + step
	base, restore := reserved.BaseSHA, reserved.RestoreSHA
	if head != reviewed && head != restore {
		return out, baseError("feature HEAD changed after the review authorized the base restore")
	}
	if restore != "" {
		if !commitID.MatchString(base) || !commitID.MatchString(restore) {
			return out, baseError("invalid reserved base restore coordinates")
		}
		if restore != reviewed {
			parent, e := w.ok(wt, "verifying reserved restore parent", "show", "-s", "--format=%P", restore)
			if e != nil {
				return out, e
			}
			if parent != reviewed {
				return out, baseError("reserved base restore does not descend directly from the reviewed commit")
			}
		}
		if _, e := w.ok(wt, "verifying reserved restore tree", "diff", "--quiet", base, restore, "--"); e != nil {
			return out, e
		}
	} else {
		base, err = w.ok(wt, "finding the parent merge base", "merge-base", reviewed, target.FetchedSHA)
		if err != nil {
			return out, err
		}
		ancestor, e := w.git(wt, "merge-base", "--is-ancestor", base, initial)
		if e != nil {
			return out, e
		}
		if ancestor.code == 0 {
			base = initial
		} else if ancestor.code != 1 {
			return out, baseError("could not compare the assignment base with the parent merge base")
		}
	}
	if _, err = w.ok(wt, "checking restore-base ancestry", "merge-base", "--is-ancestor", base, reviewed); err != nil {
		return out, err
	}
	open, err := w.mergeInProgress(wt)
	if err != nil {
		return out, err
	}
	if open {
		return out, baseError("a merge is already in progress in the issue worktree")
	}
	staged, err := w.stagedPaths(wt)
	if err != nil {
		return out, err
	}
	changed, err := w.statePaths(wt, "listing base restore paths", "diff", "--name-only", "--no-renames", "-z", head, base, "--")
	if err != nil {
		return out, err
	}
	if head != reviewed && len(changed) != 0 {
		return out, baseError("recorded restore commit does not contain the recorded base tree")
	}
	for _, path := range changed {
		for _, protected := range []string{"tmp/review-executions", "tmp/pm-step-executions"} {
			if path == protected || strings.HasPrefix(path, protected+"/") {
				return out, baseError("base restore would change tracked execution artifacts at " + path)
			}
		}
	}
	dirty, err := w.statePaths(wt, "reading unstaged paths", "diff", "--name-only", "--no-renames", "-z", "--")
	if err != nil {
		return out, err
	}
	untracked, err := w.statePaths(wt, "listing untracked and ignored paths", "ls-files", "--others", "-z", "--")
	if err != nil {
		return out, err
	}
	blocked := staged
	for _, p := range append(dirty, untracked...) {
		p = strings.TrimSuffix(p, "/")
		for _, path := range changed {
			if p == path || strings.HasPrefix(p, path+"/") || strings.HasPrefix(path, p+"/") {
				blocked = append(blocked, p)
				break
			}
		}
	}
	if len(blocked) != 0 {
		paths := sortedUnique(blocked)
		for _, dir := range []string{"tmp", "tmp/base-sync"} {
			info, e := os.Lstat(filepath.Join(wt, dir))
			if (e == nil && !info.IsDir()) || (e != nil && !os.IsNotExist(e)) {
				return out, baseError(fmt.Sprintf("cannot safely snapshot local paths %q under %s", paths, dir))
			}
		}
		snapshot, _, e := w.snapshotDirty(wt, paths)
		if e != nil {
			return out, e
		}
		return out, baseError(fmt.Sprintf("base restore would affect staged or local paths %q (snapshot %q)", paths, snapshot))
	}
	if restore == "" {
		restore = reviewed
		if len(changed) != 0 {
			restore, err = w.ok(wt, "creating the forward base restore commit", "-c", "user.name=sushisoup", "-c", "user.email=sushisoup@users.noreply.github.com", "commit-tree", base+"^{tree}", "-p", reviewed, "-m", message, "-m", "Base: "+base)
			if err != nil {
				return out, err
			}
		}
		if err = reserve(RestoreOutcome{base, restore}); err != nil {
			return out, err
		}
	}
	if head == restore {
		return RestoreOutcome{base, restore}, nil
	}
	current, err := w.currentBranch(wt)
	if err != nil {
		return out, err
	}
	actual, err := w.rev(wt, "HEAD")
	if err != nil {
		return out, err
	}
	if current != branch || actual != reviewed {
		return out, baseError("branch or HEAD changed before advancing to the base restore commit")
	}
	if _, err = w.ok(wt, "advancing to the forward base restore commit", "merge", "--ff-only", "--no-autostash", "--no-overwrite-ignore", restore); err != nil {
		return out, err
	}
	actual, err = w.rev(wt, "HEAD")
	if err != nil {
		return out, err
	}
	if actual != restore {
		return out, baseError("could not prove the feature branch advanced to the restore commit")
	}
	return RestoreOutcome{base, restore}, nil
}
