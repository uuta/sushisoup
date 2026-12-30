package basesync

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func isSnapshotPath(p string) bool {
	return p == "tmp/base-sync" || strings.HasPrefix(p, "tmp/base-sync/")
}

// snapshotDirty ports snapshot_dirty: copy links as links and regular files
// with copy2 mode/timestamps. A symlink to a directory is excluded by Stat.
func (w *Runner) snapshotDirty(wt string, paths []string) (string, []string, error) {
	keep := []string{}
	for _, p := range paths {
		if isSnapshotPath(p) {
			continue
		}
		if _, e := os.Lstat(wt + "/" + p); e != nil {
			continue
		}
		if info, e := os.Stat(wt + "/" + p); e == nil && info.IsDir() {
			continue
		}
		keep = append(keep, p)
	}
	if len(keep) == 0 {
		return "", keep, nil
	}
	now := time.Now()
	if w.Clock != nil {
		now = w.Clock()
	}
	stamp := now.UTC().Format("20060102T150405Z")
	root := wt + "/tmp/base-sync/" + stamp
	for n := 1; ; n++ {
		if _, e := os.Stat(root); e != nil {
			break
		}
		root = fmt.Sprintf("%s/tmp/base-sync/%s-%d", wt, stamp, n)
	}
	copied := []string{}
	for _, p := range keep {
		src, dest := wt+"/"+p, root+"/"+p
		if e := os.MkdirAll(filepath.Dir(dest), 0777); e != nil {
			return "", nil, e
		}
		info, e := os.Lstat(src)
		if e != nil {
			return "", nil, e
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, e := os.Readlink(src)
			if e != nil {
				return "", nil, e
			}
			if e = os.Symlink(target, dest); e != nil {
				return "", nil, e
			}
		} else if e = copyFile(src, dest, info); e != nil {
			return "", nil, e
		}
		copied = append(copied, p)
	}
	return root, copied, nil
}
func copyFile(src, dest string, info os.FileInfo) error {
	// shutil.copyfile rejects named pipes before open; opening one can wait
	// indefinitely for a writer, outside the Git subprocess deadline.
	if info.Mode()&os.ModeNamedPipe != 0 {
		return &reviewprotocol.Error{Class: "SpecialFileError", Message: "`" + src + "` is a named pipe"}
	}
	in, e := os.Open(src)
	if e != nil {
		return e
	}
	defer in.Close()
	out, e := os.Create(dest)
	if e != nil {
		return e
	}
	_, e = io.Copy(out, in)
	closeErr := out.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	if e = os.Chmod(dest, info.Mode()); e != nil {
		return e
	}
	// Both supported hosts expose the original atime through Stat_t.
	stat := info.Sys().(*syscall.Stat_t)
	return os.Chtimes(dest, statAccessTime(stat), info.ModTime())
}

func conflictSections(wt, path string) string {
	data, e := os.ReadFile(wt + "/" + path)
	class := ""
	if e != nil {
		class = "OSError"
		switch {
		case errors.Is(e, os.ErrNotExist):
			class = "FileNotFoundError"
		case errors.Is(e, os.ErrPermission):
			class = "PermissionError"
		case errors.Is(e, syscall.EISDIR):
			class = "IsADirectoryError"
		case errors.Is(e, syscall.ENOTDIR):
			class = "NotADirectoryError"
		}
	}
	if e == nil && !utf8.Valid(data) {
		class = "UnicodeDecodeError"
		e = fmt.Errorf("file is not UTF-8")
	}
	if e != nil {
		return fmt.Sprintf("(could not read %s: %s: %s)", path, class, e)
	}
	out := []string{}
	inside := false
	for i, line := range splitlines(universal(string(data))) {
		if strings.HasPrefix(line, "<<<<<<<") {
			inside = true
		}
		if inside {
			if len(out) >= 60 {
				out = append(out, "... (truncated at 60 lines)")
				break
			}
			out = append(out, fmt.Sprintf("%d: %s", i+1, line))
		}
		if strings.HasPrefix(line, ">>>>>>>") {
			inside = false
		}
	}
	return strings.Join(out, "\n")
}

type MergeOutcome struct {
	Status           string
	Diagnosis        Diagnosis
	MergeCommit      string
	ConflictedPaths  []string
	Sections         [][2]string
	SnapshotDir      string
	SnapshottedPaths []string
	Reason           string
}

func (o MergeOutcome) needsDecision() bool {
	return o.Status == "conflicted" || o.Status == "interrupted" || o.Status == "refused"
}
func (o MergeOutcome) object() *pyjson.Object {
	sections := pyjson.O()
	for _, s := range o.Sections {
		sections.Set(s[0], s[1])
	}
	paths, copied := o.ConflictedPaths, o.SnapshottedPaths
	if paths == nil {
		paths = []string{}
	}
	if copied == nil {
		copied = []string{}
	}
	return pyjson.O("status", o.Status, "needs_decision", o.needsDecision(), "merge_commit", o.MergeCommit, "conflicted_paths", paths, "conflict_sections", sections, "snapshot_dir", o.SnapshotDir, "snapshotted_paths", copied, "reason", o.Reason, "diagnosis", o.Diagnosis.object(false))
}
func (o *MergeOutcome) conflicts(wt string, paths []string) {
	o.ConflictedPaths = paths
	for _, p := range paths {
		o.Sections = append(o.Sections, [2]string{p, conflictSections(wt, p)})
	}
}
func (w *Runner) mergeInProgress(wt string) (bool, error) {
	r, e := w.git(wt, "rev-parse", "--git-path", "MERGE_HEAD")
	if e != nil {
		return false, e
	}
	if r.code != 0 {
		return false, nil
	}
	path := pytext.Strip(r.out)
	if !filepath.IsAbs(path) {
		path = wt + "/" + path
	}
	_, e = os.Stat(path)
	return e == nil, nil
}

// Integrate ports integrate_base. Only merge changes history; every obstacle
// returns data and leaves local work intact. The second guard follows snapshot.
func (w *Runner) Integrate(wt, base, remote, expected, managed string, fetch, snapshot bool, selected ...RunIdentity) (MergeOutcome, error) {
	d, e := w.Diagnose(wt, base, remote, expected, managed, fetch, true)
	o := MergeOutcome{Diagnosis: d}
	if e != nil {
		return o, e
	}
	wt = d.Worktree
	open, e := w.mergeInProgress(wt)
	if e != nil {
		return o, e
	}
	if open {
		paths, e := w.statePaths(wt, "listing conflicted paths", "diff", "--name-only", "--diff-filter=U", "-z")
		if e != nil {
			return o, e
		}
		o.Status = "refused"
		o.conflicts(wt, paths)
		ending := ": conclude it with `git commit --no-edit`"
		if len(paths) > 0 {
			ending = ": resolve " + strings.Join(paths, ", ") + ", then `git add` them and `git commit --no-edit`"
		}
		o.Reason = "a merge is already in progress in this worktree" + ending + ", or abort it with `sushisoup base-sync abort`. Nothing was merged and nothing was discarded."
		return o, nil
	}
	ref := d.Base.Remote + "/" + d.Base.Branch
	sha := shortSHA(d.Base.FetchedSHA)
	if d.Behind == 0 {
		o.Status = "up_to_date"
		o.Reason = fmt.Sprintf("%s already contains %s (%s); no history operation needed.", d.Branch, ref, sha)
		return o, nil
	}
	o.Status = "refused"
	if len(d.StagedPaths) > 0 {
		o.Reason = "the index has staged changes git will not merge over: " + strings.Join(d.StagedPaths, ", ") + ". Commit them (`git commit`), or unstage them (`git restore --staged <paths>`, which keeps the file contents), then re-run. Nothing was merged and nothing was discarded."
		return o, nil
	}
	if paths := d.blockingDirtyPaths(); len(paths) > 0 {
		o.Reason = "uncommitted changes overlap the incoming base changes: " + strings.Join(paths, ", ") + ". Commit, or move them out of the worktree, then re-run. Nothing was merged and nothing was discarded."
		return o, nil
	}
	if len(d.UntrackedOverwrites) > 0 {
		if snapshot {
			o.SnapshotDir, o.SnapshottedPaths, e = w.snapshotDirty(wt, d.UntrackedOverwrites)
			if e != nil {
				return o, e
			}
		}
		preserved := ""
		if o.SnapshotDir != "" {
			preserved = ". The local content was copied to " + o.SnapshotDir + " first"
		}
		o.Reason = "the base branch now tracks path(s) that already exist here untracked, and merging would overwrite the local copies: " + strings.Join(d.UntrackedOverwrites, ", ") + preserved + ". Move the local file(s) out of the worktree (or commit them, if they belong to this issue), then re-run. Nothing was merged and nothing was discarded."
		return o, nil
	}
	if snapshot {
		o.SnapshotDir, o.SnapshottedPaths, e = w.snapshotDirty(wt, d.DirtyPaths)
		if e != nil {
			return o, e
		}
		if w.AfterSnapshot != nil {
			w.AfterSnapshot()
		}
	}
	message := fmt.Sprintf("Merge %s (%s) into %s\n\nBase-branch recovery: %s was %d commit(s) behind %s.", ref, sha, d.Branch, d.Branch, d.Behind, ref)
	if len(selected) != 0 && selected[0].SourceRepository != "" {
		run := selected[0]
		message += "\n\nTask run " + run.ID + "."
		if err := ValidateExternalTaskText(run.SourceRepository, run.Repo, run.Issue, message); err != nil {
			return o, err
		}
	}
	if _, e = w.assertBranch(wt, expected, "merge", managed, remote, true); e != nil {
		return o, e
	}
	before, e := w.rev(wt, "HEAD")
	if e != nil {
		return o, e
	}
	r, e := w.git(wt, "merge", "--no-edit", "-m", message, d.Base.FetchedSHA)
	if e != nil {
		var pe *reviewprotocol.Error
		if errors.As(e, &pe) && pe.Class == "GitExecutionError" {
			return w.reconcileMerge(wt, o, before, e)
		}
		return o, e
	}
	if r.code == 0 {
		o.Status = "merged"
		o.MergeCommit, e = w.rev(wt, "HEAD")
		o.Reason = fmt.Sprintf("merged %s (%s) into %s; re-run verification, push, and re-review the diff.", ref, sha, d.Branch)
		return o, e
	}
	paths, e := w.statePaths(wt, "listing conflicted paths", "diff", "--name-only", "--diff-filter=U", "-z")
	if e != nil {
		return o, e
	}
	if len(paths) == 0 {
		detail := r.stderr
		if detail == "" {
			detail = r.out
		}
		detail = pytext.Strip(detail)
		open, e = w.mergeInProgress(wt)
		if e != nil {
			return o, e
		}
		if !open {
			o.Status = "refused"
			o.Reason = fmt.Sprintf("git declined to merge %s into %s: %s. Nothing was merged and nothing was discarded.", ref, d.Branch, detail)
			return o, nil
		}
		abort, e := w.git(wt, "merge", "--abort")
		if e != nil {
			return o, e
		}
		cleanup := ""
		if abort.code != 0 {
			cleanup = " (git merge --abort also failed: " + pytext.Strip(abort.stderr) + ")"
		}
		return o, baseError(fmt.Sprintf("git merge %s failed in %s without producing conflicts: %s%s", ref, wt, detail, cleanup))
	}
	o.Status = "conflicted"
	o.conflicts(wt, paths)
	o.Reason = fmt.Sprintf("merging %s (%s) into %s conflicts in %d file(s); the merge is left in progress for resolution.", ref, sha, d.Branch, len(paths))
	return o, nil
}
func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// reconcileMerge preserves Python's outcome order: inspection failure, conflicts,
// open merge, changed HEAD/ancestry, changed index/worktree, then safe refusal.
func (w *Runner) reconcileMerge(wt string, o MergeOutcome, before string, failure error) (MergeOutcome, error) {
	detail := failure.Error()
	d := o.Diagnosis
	var after string
	var open bool
	var paths, staged, dirty []string
	inspect := func() error {
		var e error
		after, e = w.rev(wt, "HEAD")
		if e != nil {
			return e
		}
		open, e = w.mergeInProgress(wt)
		if e != nil {
			return e
		}
		paths, e = w.statePaths(wt, "reconciling unmerged paths after git execution failure", "diff", "--name-only", "--diff-filter=U", "-z")
		if e != nil {
			return e
		}
		staged, e = w.stagedPaths(wt)
		if e != nil {
			return e
		}
		dirty, e = w.dirtyPaths(wt)
		return e
	}
	o.Status = "interrupted"
	if e := inspect(); e != nil {
		if !isBaseError(e) {
			return o, e
		}
		o.Reason = fmt.Sprintf("%s. The git process group was stopped, but repository state could not be fully inspected afterward: %s. Inspect HEAD, MERGE_HEAD, the index, and unmerged paths before any retry or push.", detail, e)
		return o, nil
	}
	if len(paths) > 0 {
		o.Status = "conflicted"
		o.conflicts(wt, paths)
		o.Reason = fmt.Sprintf("%s. After the git process group was stopped, the merge is in progress with conflicts in %d file(s). Resolve them and commit, or use `sushisoup base-sync abort`; do not start another merge.", detail, len(paths))
		return o, nil
	}
	if open {
		change := " Conclude the existing merge with `git commit --no-edit`, or use `sushisoup base-sync abort`."
		if after != "" && after != before {
			change = fmt.Sprintf(" HEAD also advanced from %s to %s; do not create another merge commit. Inspect the new commit and, if it is the intended completed merge, clear the stale merge state with `git merge --quit`. Otherwise use `sushisoup base-sync abort`.", shortSHA(before), shortSHA(after))
		}
		o.Reason = detail + ". After the git process group was stopped, MERGE_HEAD still exists without unmerged paths." + change + " Do not start another merge or push first."
		return o, nil
	}
	if after != "" && after != before {
		previous, e := w.git(wt, "merge-base", "--is-ancestor", before, after)
		var base gitReply
		if e == nil {
			base, e = w.git(wt, "merge-base", "--is-ancestor", d.Base.FetchedSHA, after)
		}
		o.MergeCommit = after
		if e != nil {
			if !isBaseError(e) {
				return o, e
			}
			o.Reason = fmt.Sprintf("%s. HEAD changed from %s to %s, and ancestry inspection failed: %s. Inspect the history before any retry or push.", detail, shortSHA(before), shortSHA(after), e)
			return o, nil
		}
		if previous.code == 0 && base.code == 0 {
			o.Status = "merged"
			o.Reason = fmt.Sprintf("%s. Reconciliation confirmed HEAD advanced to %s, contains both the prior feature HEAD and %s/%s, and has no open merge. Treat the merge as completed; re-run verification before pushing.", detail, shortSHA(after), d.Base.Remote, d.Base.Branch)
			return o, nil
		}
		o.Reason = fmt.Sprintf("%s. HEAD changed from %s to %s, but reconciliation could not prove the new commit contains both the prior feature HEAD and current base. Inspect the history before any retry or push.", detail, shortSHA(before), shortSHA(after))
		return o, nil
	}
	changed := append([]string{}, staged...)
	for _, p := range dirty {
		found := false
		for _, old := range d.DirtyPaths {
			if p == old {
				found = true
				break
			}
		}
		if !found && !isSnapshotPath(p) {
			changed = append(changed, p)
		}
	}
	if len(changed) > 0 {
		o.Reason = detail + ". HEAD and MERGE_HEAD did not change, but git left index/worktree changes in: " + strings.Join(sortedUnique(changed), ", ") + ". Inspect and preserve them before any retry; nothing was discarded."
		return o, nil
	}
	o.Status = "refused"
	o.Reason = detail + ". Reconciliation confirmed HEAD is unchanged, no merge is open, and git left no new index/worktree changes. It is safe to retry after correcting the execution failure."
	return o, nil
}
func isBaseError(e error) bool {
	var pe *reviewprotocol.Error
	return errors.As(e, &pe) && (pe.Class == "BaseSyncError" || pe.Class == "GitExecutionError")
}

func buildEscalationReport(o MergeOutcome, decision string) string {
	d := o.Diagnosis
	ref := d.Base.Remote + "/" + d.Base.Branch
	base := fmt.Sprintf("- base: `%s` at `%s`", ref, shortSHA(d.Base.FetchedSHA))
	if d.Base.Fetched && d.Base.CachedSHA != d.Base.FetchedSHA {
		cached := d.Base.CachedSHA
		if cached == "" {
			cached = "absent"
		}
		base += fmt.Sprintf(" (the worktree's cached ref was stale at `%s`)", shortSHA(cached))
	}
	lines := []string{fmt.Sprintf("Base-branch recovery on `%s` needs a decision.", d.Branch), "", base, fmt.Sprintf("- divergence: %d behind, %d ahead", d.Behind, d.Ahead), fmt.Sprintf("- worktree: `%s`", d.Worktree)}
	switch {
	case o.Status == "refused":
		lines = append(lines, "", "Recovery stopped without changing anything: "+o.Reason)
	case o.Status == "interrupted":
		lines = append(lines, "", "Recovery stopped in an interrupted state: "+o.Reason)
	case len(o.ConflictedPaths) > 0:
		lines = append(lines, "", "Conflicting files:")
		for _, p := range o.ConflictedPaths {
			lines = append(lines, "- `"+p+"`")
		}
		lines = append(lines, "", "Conflict sections:")
		for _, s := range o.Sections {
			lines = append(lines, "", "`"+s[0]+"`:", "", "```", s[1], "```")
		}
	}
	if len(o.SnapshottedPaths) > 0 {
		paths := []string{}
		for _, p := range o.SnapshottedPaths {
			paths = append(paths, "`"+p+"`")
		}
		lines = append(lines, "", "Uncommitted files were preserved under `"+o.SnapshotDir+"`: "+strings.Join(paths, ", "))
	}
	if decision == "" {
		decision = "which of the conflicting versions is intended (or what the merged result should say), because the issue contract does not determine it."
		if o.Status == "interrupted" {
			decision = "which inspected recovery action to take before retrying or pushing."
		}
	}
	return strings.Join(append(lines, "", "Exact decision required: "+decision), "\n")
}
