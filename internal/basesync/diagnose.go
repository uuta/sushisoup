package basesync

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
)

type BaseRef struct {
	Branch, Remote, CachedSHA, FetchedSHA string
	Fetched                               bool
	trackingConflict                      bool
}

func (b BaseRef) object() *pyjson.Object {
	return pyjson.O("branch", b.Branch, "cached_sha", b.CachedSHA, "fetched", b.Fetched, "fetched_sha", b.FetchedSHA, "ref", b.Remote+"/"+b.Branch, "remote", b.Remote, "stale", b.Fetched && b.CachedSHA != b.FetchedSHA)
}
func (w *Runner) rev(wt, ref string) (string, error) {
	r, e := w.git(wt, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if e != nil {
		return "", e
	}
	if r.code != 0 {
		return "", nil
	}
	return pytext.Strip(r.out), nil
}
func (w *Runner) fetchBase(wt, base, remote string, fetch bool) (BaseRef, error) {
	b := BaseRef{Branch: base, Remote: remote}
	if e := validateRemote(remote); e != nil {
		return b, e
	}
	if e := w.validateBranch(wt, base, "the base branch"); e != nil {
		return b, e
	}
	var e error
	namespace := "refs/remotes/" + remote
	trackingRef := namespace + "/" + base
	b.CachedSHA, e = w.rev(wt, trackingRef)
	if e != nil {
		return b, e
	}
	if b.CachedSHA == "" {
		refs, err := w.ok(wt, "checking the base tracking namespace", "for-each-ref", "--format=%(refname)%09%(symref)", namespace)
		if err != nil {
			return b, err
		}
		b.trackingConflict = gittext.TrackingRefConflict(trackingRef, refs)
	}
	if !fetch {
		if b.CachedSHA == "" {
			return b, baseError(fmt.Sprintf("%s/%s is not present locally and fetching is disabled; cannot diagnose against it", remote, base))
		}
		b.FetchedSHA = b.CachedSHA
		return b, nil
	}
	fetchArgs := []string{"fetch"}
	if b.trackingConflict {
		// A stale ancestor or child tracking ref can obstruct a new cache entry.
		fetchArgs = append(fetchArgs, "--refmap=")
	}
	r, e := w.git(wt, append(fetchArgs, remote, "--", "refs/heads/"+base)...)
	if e != nil {
		return b, e
	}
	if r.code != 0 {
		return b, baseError(fmt.Sprintf("git fetch %s %s failed in %s: %s", remote, base, wt, pytext.Strip(r.stderr)))
	}
	b.FetchedSHA, e = w.rev(wt, "FETCH_HEAD")
	if e != nil {
		return b, e
	}
	if b.FetchedSHA == "" {
		return b, baseError(fmt.Sprintf("git fetch %s %s in %s left no resolvable FETCH_HEAD; cannot determine the current base commit", remote, base, wt))
	}
	b.Fetched = true
	return b, nil
}
func nulPaths(s string) []string {
	p := []string{}
	for _, v := range strings.Split(s, "\x00") {
		if v != "" {
			p = append(p, v)
		}
	}
	return p
}
func sortedUnique(p []string) []string {
	sort.Strings(p)
	out := []string{}
	for _, v := range p {
		if len(out) == 0 || out[len(out)-1] != v {
			out = append(out, v)
		}
	}
	return out
}
func (w *Runner) statePaths(wt, what string, args ...string) ([]string, error) {
	r, e := w.git(wt, args...)
	if e != nil {
		return nil, e
	}
	if r.code != 0 {
		return nil, baseError(fmt.Sprintf("%s failed in %s: %s", what, wt, pytext.Strip(r.stderr)))
	}
	return nulPaths(r.out), nil
}
func (w *Runner) dirtyPaths(wt string) ([]string, error) {
	entries, e := w.statePaths(wt, "reading worktree status", "status", "--porcelain", "-z", "--untracked-files=all")
	if e != nil {
		return nil, e
	}
	p := []string{}
	source := false
	for _, entry := range entries {
		if source {
			p = append(p, entry)
			source = false
			continue
		}
		r := []rune(entry)
		if len(r) < 4 {
			continue
		}
		source = strings.ContainsAny(string(r[:2]), "RC")
		p = append(p, string(r[3:]))
	}
	return sortedUnique(p), nil
}
func (w *Runner) stagedPaths(wt string) ([]string, error) {
	p, e := w.statePaths(wt, "reading the staged index", "diff", "--cached", "--name-only", "--no-renames", "-z")
	return sortedUnique(p), e
}
func (w *Runner) untrackedOverwrites(wt string, incoming []string) ([]string, error) {
	out := []string{}
	if len(incoming) == 0 {
		return out, nil
	}
	p, e := w.statePaths(wt, "listing tracked paths", append([]string{"ls-files", "-z", "--"}, incoming...)...)
	if e != nil {
		return nil, e
	}
	tracked := map[string]bool{}
	for _, v := range p {
		tracked[v] = true
	}
	for _, v := range incoming {
		if !tracked[v] {
			if _, e := os.Lstat(wt + "/" + v); e == nil {
				out = append(out, v)
			}
		}
	}
	return sortedUnique(out), nil
}

// Python's DOTALL + \Z: paths include newlines, with no final-LF shortcut.
var mergeStage = regexp.MustCompile(`(?s)^[0-7]{6} [0-9a-f]{7,64} [123]\t(.+)$`)

func (w *Runner) mergeConflicts(wt, ours, theirs string) ([]string, error) {
	r, e := w.git(wt, "merge-tree", "--write-tree", "-z", ours, theirs)
	if e != nil {
		return nil, e
	}
	p := []string{}
	if r.code == 0 {
		return p, nil
	}
	if r.code > 1 {
		msg := r.stderr
		if msg == "" {
			msg = r.out
		}
		return nil, baseError(fmt.Sprintf("git merge-tree %s %s failed in %s: %s", ours, theirs, wt, pytext.Strip(msg)))
	}
	for _, record := range strings.Split(r.out, "\x00")[1:] {
		if m := mergeStage.FindStringSubmatch(record); m != nil {
			p = append(p, m[1])
		}
	}
	return sortedUnique(p), nil
}

type Diagnosis struct {
	Worktree, Branch, MergeBase                                                  string
	Base                                                                         BaseRef
	Ahead, Behind                                                                int
	ConflictedPaths, IncomingPaths, DirtyPaths, StagedPaths, UntrackedOverwrites []string
}

func (d Diagnosis) blockingDirtyPaths() []string {
	p := []string{}
	incoming := map[string]bool{}
	for _, v := range d.IncomingPaths {
		incoming[v] = true
	}
	for _, v := range d.DirtyPaths {
		if incoming[v] && v != "tmp/base-sync" && !strings.HasPrefix(v, "tmp/base-sync/") {
			p = append(p, v)
		}
	}
	return p
}
func (d Diagnosis) recommendation() string {
	switch {
	case d.Behind <= 0:
		return "up_to_date"
	case len(d.StagedPaths) > 0:
		return "commit_or_unstage"
	case len(d.blockingDirtyPaths()) > 0:
		return "isolate_dirty_paths"
	case len(d.UntrackedOverwrites) > 0:
		return "isolate_untracked_paths"
	case len(d.ConflictedPaths) > 0:
		return "resolve_conflicts"
	default:
		return "merge"
	}
}
func (d Diagnosis) object(command bool) *pyjson.Object {
	o := pyjson.O("ahead", d.Ahead, "base", d.Base.object(), "behind", d.Behind, "blocking_dirty_paths", d.blockingDirtyPaths(), "branch", d.Branch)
	if command {
		o.Set("command", "diagnose")
	}
	for _, f := range pyjson.O("conflicted_paths", d.ConflictedPaths, "conflicting", len(d.ConflictedPaths) > 0, "dirty_paths", d.DirtyPaths, "incoming_paths", d.IncomingPaths, "merge_base", d.MergeBase, "recommendation", d.recommendation(), "staged_paths", d.StagedPaths, "untracked_overwrites", d.UntrackedOverwrites, "verified", d.Base.Fetched, "worktree", d.Worktree).Fields {
		o.Set(f.Key, f.Value)
	}
	return o
}

// pythonPath follows pathlib.Path construction: remove empty and dot components,
// but retain parent components so the OS follows symlinks before resolving '..'.
func pythonPath(path string) string {
	prefix := ""
	if strings.HasPrefix(path, "/") {
		prefix = "/"
	}
	if strings.HasPrefix(path, "//") && !strings.HasPrefix(path, "///") {
		prefix = "//"
	}
	parts := []string{}
	for _, part := range strings.Split(path, "/") {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	result := prefix + strings.Join(parts, "/")
	if result == "" {
		return "."
	}
	return result
}

func (w *Runner) Diagnose(wt, base, remote, expected, managed string, fetch, fresh bool) (Diagnosis, error) {
	d := Diagnosis{}
	var e error
	wt = pythonPath(wt)
	if _, e = os.Stat(wt + "/.git"); e != nil {
		return d, baseError(fmt.Sprintf("%s is not a git worktree", wt))
	}
	if e = validateRemote(remote); e != nil {
		return d, e
	}
	if e = w.validateBranch(wt, base, "the base branch"); e != nil {
		return d, e
	}
	var branch string
	if expected != "" {
		branch, e = w.assertBranch(wt, expected, "diagnose", managed, remote, fresh)
	} else {
		branch, e = w.currentBranch(wt)
	}
	if e != nil {
		return d, e
	}
	if e = assertNotBase(branch, base, "diagnose"); e != nil {
		return d, e
	}
	d.Worktree = wt
	d.Branch = branch
	d.Base, e = w.fetchBase(wt, base, remote, fetch)
	if e != nil {
		return d, e
	}
	d.MergeBase, e = w.ok(wt, "computing the merge base", "merge-base", "HEAD", d.Base.FetchedSHA)
	if e != nil {
		return d, e
	}
	count, e := w.ok(wt, "counting divergence", "rev-list", "--left-right", "--count", d.Base.FetchedSHA+"...HEAD")
	if e != nil {
		return d, e
	}
	counts := strings.FieldsFunc(count, pytext.Space)
	if len(counts) != 2 {
		return d, baseError(fmt.Sprintf("counting divergence returned an unexpected result in %s: expected behind and ahead counts, got %s", wt, pyjson.Repr(counts)))
	}
	d.Behind, e = strconv.Atoi(counts[0])
	var ae error
	d.Ahead, ae = strconv.Atoi(counts[1])
	if e != nil || ae != nil {
		return d, baseError(fmt.Sprintf("counting divergence returned non-numeric counts in %s: %s", wt, pyjson.Repr(counts)))
	}
	incoming, e := w.okPaths(wt, "listing incoming base changes", "diff", "--name-only", "-z", d.MergeBase, d.Base.FetchedSHA, "--")
	if e != nil {
		return d, e
	}
	d.IncomingPaths = incoming
	d.ConflictedPaths = []string{}
	if d.Behind != 0 {
		d.ConflictedPaths, e = w.mergeConflicts(wt, "HEAD", d.Base.FetchedSHA)
		if e != nil {
			return d, e
		}
	}
	d.DirtyPaths, e = w.dirtyPaths(wt)
	if e != nil {
		return d, e
	}
	d.StagedPaths, e = w.stagedPaths(wt)
	if e != nil {
		return d, e
	}
	d.UntrackedOverwrites, e = w.untrackedOverwrites(wt, incoming)
	return d, e
}
func (w *Runner) okPaths(wt, what string, args ...string) ([]string, error) {
	r, e := w.git(wt, args...)
	if e != nil {
		return nil, e
	}
	if r.code != 0 {
		msg := r.stderr
		if msg == "" {
			msg = r.out
		}
		return nil, baseError(fmt.Sprintf("%s failed in %s: git %s: %s", what, wt, strings.Join(args, " "), pytext.Strip(msg)))
	}
	return nulPaths(r.out), nil
}
