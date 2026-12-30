package basesync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func (f *fixture) integrate() MergeOutcome {
	f.t.Helper()
	o, e := f.r.Integrate(f.wt, "develop", "origin", "feat/145", "", true, true)
	if e != nil {
		f.t.Fatal(e)
	}
	return o
}
func readFile(t *testing.T, p string) string {
	t.Helper()
	b, e := os.ReadFile(p)
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}

// Python TestResolvableRecovery: merge, guard lookup, no-op, reverse-stale default,
// snapshot recursion. Exact merge argv/message: base_sync.integrate_base.
func TestResolvableRecovery(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	f.write(f.wt, "tmp/review-result.json", `{"status": "clean"}`)
	f.git(f.origin, "symbolic-ref", "HEAD", "refs/heads/feat/145")
	f.git(f.wt, "remote", "set-head", "origin", "--auto")
	f.git(f.origin, "symbolic-ref", "HEAD", "refs/heads/main")
	r, argv := f.loggingRunner()
	f.r = *r
	o := f.integrate()
	requireEqual(t, o.Status, "merged")
	requireEqual(t, readFile(t, f.wt+"/tmp/review-result.json"), `{"status": "clean"}`)
	requireEqual(t, readFile(t, o.SnapshotDir+"/tmp/review-result.json"), `{"status": "clean"}`)
	requireEqual(t, o.SnapshottedPaths, []string{"tmp/review-result.json"})
	msg := fmt.Sprintf("Merge origin/develop (%s) into feat/145\n\nBase-branch recovery: feat/145 was 2 commit(s) behind origin/develop.", f.new[:12])
	lookups, merges := 0, 0
	for _, a := range argv() {
		if a[2] == "ls-remote" {
			lookups++
		}
		if a[2] == "merge" {
			merges++
			requireEqual(t, a, []string{"-C", f.wt, "merge", "--no-edit", "-m", msg, f.new})
		}
	}
	requireEqual(t, lookups, 2)
	requireEqual(t, merges, 1)
	requireEqual(t, o.Reason, fmt.Sprintf("merged origin/develop (%s) into feat/145; re-run verification, push, and re-review the diff.", f.new[:12]))
	f.git(f.wt, "merge-base", "--is-ancestor", f.new, "HEAD")
	requireEqual(t, f.git(f.wt, "rev-parse", "--abbrev-ref", "HEAD"), "feat/145")
	requireEqual(t, f.git(f.origin, "rev-parse", "develop"), f.new)
	if _, e := f.r.Push(f.wt, "develop", "feat/145", "", "origin"); e != nil {
		t.Fatal(e)
	}
	requireEqual(t, f.git(f.origin, "rev-parse", "feat/145"), o.MergeCommit)
	d := f.diagnose("develop", true)
	requireEqual(t, d.blockingDirtyPaths(), []string{})
	again := f.integrate()
	requireEqual(t, again.Status, "up_to_date")
	requireEqual(t, again.MergeCommit, "")
	requireEqual(t, again.Reason, fmt.Sprintf("feat/145 already contains origin/develop (%s); no history operation needed.", f.new[:12]))
}

// Python TestBranchPinning :565, :579.
func TestIntegrateBranchPinning(t *testing.T) {
	for _, switchAfter := range []bool{false, true} {
		t.Run(fmt.Sprint(switchAfter), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, false)
			if switchAfter {
				f.r.AfterSnapshot = func() { f.git(f.wt, "checkout", "--quiet", "-b", "sneaky") }
			} else {
				f.git(f.wt, "checkout", "--quiet", "--ignore-other-worktrees", "main")
			}
			_, e := f.r.Integrate(f.wt, "develop", "origin", "feat/145", "", true, true)
			requireError(t, e, "expected feature branch 'feat/145'")
			if switchAfter {
				requireError(t, e, "refusing to merge")
				requireEqual(t, f.git(f.wt, "rev-parse", "HEAD"), f.feature)
			}
		})
	}
}

// Python snapshot_dirty and TestResolvableRecovery :505; symlink-to-directory
// is deliberately skipped, while dangling links and copy2 metadata survive.
func TestSnapshot(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	f.r.Clock = func() time.Time { return time.Date(2026, 9, 4, 9, 0, 0, 0, time.FixedZone("JST", 9*3600)) }
	f.write(f.wt, "file", "content")
	p := f.wt + "/file"
	if e := os.Chmod(p, 0751); e != nil {
		t.Fatal(e)
	}
	stamp := time.Unix(1234567890, 0)
	if e := os.Chtimes(p, stamp, stamp); e != nil {
		t.Fatal(e)
	}
	for name, target := range map[string]string{"link": "file", "dangling": "absent", "directory": "tmp"} {
		if e := os.Symlink(target, f.wt+"/"+name); e != nil {
			t.Fatal(e)
		}
	}
	f.write(f.wt, "tmp/base-sync/20260904T000000Z/old", "old")
	dest, copied, e := f.r.snapshotDirty(f.wt, []string{"file", "link", "dangling", "directory", "tmp", "absent", "tmp/base-sync/20260904T000000Z/old"})
	if e != nil {
		t.Fatal(e)
	}
	requireEqual(t, dest, f.wt+"/tmp/base-sync/20260904T000000Z-1")
	requireEqual(t, copied, []string{"file", "link", "dangling"})
	info, e := os.Stat(dest + "/file")
	if e != nil {
		t.Fatal(e)
	}
	requireEqual(t, info.Mode().Perm(), os.FileMode(0751))
	requireEqual(t, info.ModTime(), stamp)
	for name, target := range map[string]string{"link": "file", "dangling": "absent"} {
		got, e := os.Readlink(dest + "/" + name)
		if e != nil {
			t.Fatal(e)
		}
		requireEqual(t, got, target)
	}
	empty, paths, e := f.r.snapshotDirty(f.wt, []string{"directory", "absent", "tmp/base-sync"})
	if e != nil {
		t.Fatal(e)
	}
	requireEqual(t, empty, "")
	requireEqual(t, paths, []string{})
}

// Python TestIgnoredFileOverwrite, TestIgnoredSymlinkOverwrite,
// TestUnusualPathnames :951. Incoming files must never overwrite local copies.
func TestIgnoredOverwrite(t *testing.T) {
	for _, kind := range []string{"file", "odd", "dangling", "link", "moved", "absent"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, false)
			path := "localconf"
			if kind == "odd" {
				path = "docs/od\td\nname.md"
			}
			f.write(f.seed, path, "BASE VERSION\n")
			f.commit(f.seed)
			f.git(f.seed, "push", "--quiet", "origin", "develop")
			f.write(f.wt, ".gitignore", "localconf\ndocs/od*\n")
			f.commit(f.wt)
			head := f.git(f.wt, "rev-parse", "HEAD")
			target := "missing"
			if kind == "link" {
				target = "target"
				f.write(f.wt, target, "LOCAL VALUE\n")
			}
			if kind == "dangling" || kind == "link" {
				if e := os.Symlink(target, f.wt+"/"+path); e != nil {
					t.Fatal(e)
				}
			} else {
				f.write(f.wt, path, "LOCAL VALUE\n")
			}
			if kind == "moved" {
				if e := os.Rename(f.wt+"/"+path, f.root+"/saved"); e != nil {
					t.Fatal(e)
				}
			}
			if kind == "absent" {
				if e := os.Remove(f.wt + "/" + path); e != nil {
					t.Fatal(e)
				}
			}
			o := f.integrate()
			if kind == "moved" || kind == "absent" {
				requireEqual(t, o.Diagnosis.UntrackedOverwrites, []string{})
				requireEqual(t, o.Status, "merged")
				requireEqual(t, readFile(t, f.wt+"/"+path), "BASE VERSION\n")
				return
			}
			requireEqual(t, o.Status, "refused")
			requireEqual(t, o.Diagnosis.UntrackedOverwrites, []string{path})
			requireEqual(t, o.SnapshottedPaths, []string{path})
			requireEqual(t, f.git(f.wt, "rev-parse", "HEAD"), head)
			if kind == "dangling" || kind == "link" {
				for _, p := range []string{f.wt, o.SnapshotDir} {
					got, e := os.Readlink(p + "/" + path)
					if e != nil {
						t.Fatal(e)
					}
					requireEqual(t, got, target)
				}
			} else {
				requireEqual(t, readFile(t, o.SnapshotDir+"/"+path), "LOCAL VALUE\n")
				requireEqual(t, readFile(t, f.wt+"/"+path), "LOCAL VALUE\n")
			}
			requireEqual(t, o.Reason, "the base branch now tracks path(s) that already exist here untracked, and merging would overwrite the local copies: "+path+". The local content was copied to "+o.SnapshotDir+" first. Move the local file(s) out of the worktree (or commit them, if they belong to this issue), then re-run. Nothing was merged and nothing was discarded.")
		})
	}
}

// Python TestStagedIndex (all), TestStagedRename :1130,
// TestUnusualPathnames :968 and TestConflictingRecovery dirty overlap.
func TestIntegrateDirtyIndex(t *testing.T) {
	for _, kind := range []string{"staged", "rename", "clean", "up_to_date", "dirty", "odd"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, kind == "dirty" || kind == "rename")
			path := "unrelated.txt"
			if kind == "odd" {
				path = "docs/od\td\nname.md"
				f.write(f.seed, path, "base\n")
				f.commit(f.seed)
				f.git(f.seed, "push", "--quiet", "origin", "develop")
				f.write(f.wt, path, "feature\n")
				f.commit(f.wt)
			}
			if kind == "up_to_date" {
				f.integrate()
			}
			head := f.git(f.wt, "rev-parse", "HEAD")
			if kind == "rename" {
				f.git(f.wt, "mv", "doc", "renamed")
			} else {
				if kind == "dirty" {
					path = "doc"
				}
				f.write(f.wt, path, "local work\n")
				if kind == "staged" || kind == "up_to_date" {
					f.git(f.wt, "add", path)
				}
			}
			o := f.integrate()
			if kind == "up_to_date" {
				requireEqual(t, o.Status, "up_to_date")
				return
			}
			if kind == "clean" {
				requireEqual(t, o.Status, "merged")
				return
			}
			requireEqual(t, o.Status, "refused")
			requireEqual(t, f.git(f.wt, "rev-parse", "HEAD"), head)
			if kind == "rename" {
				requireEqual(t, readFile(t, f.wt+"/renamed"), "initial\nfeature\n")
				path = "doc, renamed"
			} else {
				requireEqual(t, readFile(t, f.wt+"/"+path), "local work\n")
			}
			if kind == "dirty" || kind == "odd" {
				requireEqual(t, o.Reason, "uncommitted changes overlap the incoming base changes: "+path+". Commit, or move them out of the worktree, then re-run. Nothing was merged and nothing was discarded.")
			} else {
				requireEqual(t, o.Reason, "the index has staged changes git will not merge over: "+path+". Commit them (`git commit`), or unstage them (`git restore --staged <paths>`, which keeps the file contents), then re-run. Nothing was merged and nothing was discarded.")
			}
			if kind == "staged" {
				f.git(f.wt, "commit", "--quiet", "-m", "local")
				requireEqual(t, f.integrate().Status, "merged")
			}
		})
	}
}

// Python TestConflictingRecovery (all), TestCli :1317.
func TestConflictingRecovery(t *testing.T) {
	for _, resolve := range []bool{false, true} {
		t.Run(fmt.Sprint(resolve), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, true)
			branch := "feat/145"
			if resolve {
				branch += "-12345678"
				f.git(f.wt, "branch", "-m", branch)
				f.git(f.wt, "branch", "feat/145", f.feature)
				_, err := f.r.Integrate(f.wt, "develop", "origin", "feat/145", "", true, true)
				if err == nil || !strings.Contains(err.Error(), "expected feature branch") {
					t.Fatalf("expected branch mismatch, got %v", err)
				}
				requireEqual(t, f.git(f.wt, "rev-parse", "HEAD"), f.feature)
			}
			f.write(f.wt, "tmp/review-result.json", "{}")
			var out, errout bytes.Buffer
			code := f.r.command([]string{"integrate", "--worktree", f.wt, "--base", "develop", "--branch", branch}, &out, &errout)
			requireEqual(t, code, 2)
			requireEqual(t, errout.String(), "")
			var payload map[string]any
			if e := json.Unmarshal(out.Bytes(), &payload); e != nil {
				t.Fatal(e)
			}
			requireEqual(t, payload["status"], "conflicted")
			requireEqual(t, payload["needs_decision"], true)
			report := payload["escalation"].(string)
			for _, s := range []string{"<<<<<<<", "feature", "base", "cached ref was stale", "Exact decision required:", "Uncommitted files were preserved"} {
				if !strings.Contains(report, s) {
					t.Fatalf("missing %q: %s", s, report)
				}
			}
			o, err := f.r.Integrate(f.wt, "develop", "origin", branch, "", true, true)
			requireEqual(t, err, nil)
			requireEqual(t, o.Status, "refused")
			requireEqual(t, o.ConflictedPaths, []string{"doc"})
			requireEqual(t, o.Reason, "a merge is already in progress in this worktree: resolve doc, then `git add` them and `git commit --no-edit`, or abort it with `sushisoup base-sync abort`. Nothing was merged and nothing was discarded.")
			if resolve {
				f.write(f.wt, "doc", "initial\nbase\nfeature\n")
				f.git(f.wt, "add", "doc")
				f.git(f.wt, "commit", "--quiet", "--no-edit")
				requireEqual(t, f.diagnose("develop", true).Behind, 0)
				requireEqual(t, f.git(f.wt, "rev-parse", "feat/145"), f.feature)
				if _, e := f.r.Push(f.wt, "develop", branch, "", "origin"); e != nil {
					t.Fatal(e)
				}
			} else {
				if e := f.r.Abort(f.wt, branch, "", "origin"); e != nil {
					t.Fatal(e)
				}
				requireEqual(t, f.git(f.wt, "rev-parse", "HEAD"), f.feature)
			}
		})
	}
}

func TestConflictSections(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, tc := range []struct{ name, text, want string }{
		{"newlines", "outside\r\n<<<<<<< HEAD\rours\u0085=======\u2028theirs\v>>>>>>> base\nend", "2: <<<<<<< HEAD\n3: ours\n4: =======\n5: theirs\n6: >>>>>>> base"},
		{"truncated", "<<<<<<<\n" + strings.Repeat("line\n", 60) + ">>>>>>>", "1: <<<<<<<\n"},
		{"invalid", string([]byte{255}), "(could not read invalid: UnicodeDecodeError:"},
		{"missing", "", "(could not read missing: FileNotFoundError:"},
		{"directory", "", "(could not read directory: IsADirectoryError:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "directory" {
				if e := os.Mkdir(root+"/directory", 0755); e != nil {
					t.Fatal(e)
				}
			} else if tc.name != "missing" {
				if e := os.WriteFile(filepath.Join(root, tc.name), []byte(tc.text), 0644); e != nil {
					t.Fatal(e)
				}
			}
			got := conflictSections(root, tc.name)
			if tc.name == "newlines" {
				requireEqual(t, got, tc.want)
			} else if !strings.HasPrefix(got, tc.want) {
				t.Fatal(got)
			}
			if tc.name == "truncated" {
				requireEqual(t, len(strings.Split(got, "\n")), 61)
				if !strings.HasSuffix(got, "... (truncated at 60 lines)") {
					t.Fatal(got)
				}
			}
		})
	}
}

// Python TestResolvableRecovery :373: post-merge descendants outlive the
// shortened deadline; the caller kills the whole group without waiting 60s.
func TestMergeTimeoutAfterHeadAdvance(t *testing.T) {
	f := newFixture(t, false)
	hook := f.git(f.wt, "rev-parse", "--git-path", "hooks/post-merge")
	if !filepath.IsAbs(hook) {
		hook = f.wt + "/" + hook
	}
	marker, completed := f.root+"/child-started", f.root+"/child-completed"
	script := fmt.Sprintf("#!/bin/sh\n(sleep 60; touch '%s') &\necho $! > '%s'\nwait\n", completed, marker)
	if e := os.WriteFile(hook, []byte(script), 0755); e != nil {
		t.Fatal(e)
	}
	// Match Python's synchronized communicate seam: begin the shortened
	// timeout only once the post-merge hook's descendant is running.
	f.r.TimeoutFor = func(args []string) time.Duration {
		if args[0] != "merge" {
			return 0
		}
		waitForMarker(t, marker)
		return 50 * time.Millisecond
	}
	start := time.Now()
	o := f.integrate()
	elapsed := time.Since(start)
	if elapsed > 30*time.Second {
		t.Fatalf("merge/reconciliation took %s", elapsed)
	}
	if _, e := os.Stat(marker); e != nil {
		t.Fatalf("hook did not start: %v (%s)", e, o.Reason)
	}
	if _, e := os.Stat(completed); !os.IsNotExist(e) {
		t.Fatalf("descendant completed: %v", e)
	}
	requireEqual(t, o.Status, "interrupted")
	if !strings.Contains(o.Reason, "MERGE_HEAD still exists") || !strings.Contains(o.Reason, "HEAD also advanced") || !strings.Contains(o.Reason, "git merge --quit") {
		t.Fatal(o.Reason)
	}
	open, e := f.r.mergeInProgress(f.wt)
	if e != nil {
		t.Fatal(e)
	}
	requireEqual(t, open, true)
}

// Python :431 / :453 use a temporary Git executable at the adapter boundary.
// The wrapper opens a merge or leaves HEAD alone before its channel times out.
func TestMergeExecutionError(t *testing.T) {
	for _, open := range []bool{false, true} {
		t.Run(fmt.Sprint(open), func(t *testing.T) {
			f := newFixture(t, false)
			real, e := exec.LookPath("git")
			if e != nil {
				t.Fatal(e)
			}
			body := `if [ "$3" = merge ]; then
 `
			if open {
				body += fmt.Sprintf(`'%s' -C "$2" merge --no-commit --no-edit "$7"
 `, real)
			}
			body += fmt.Sprintf(`touch '%s'
 sleep 2
 fi`, f.root+"/ready")
			f.r.Git = f.wrapper(body)
			f.r.TimeoutFor = func(args []string) time.Duration {
				if args[0] == "merge" {
					waitForMarker(t, f.root+"/ready")
					return 50 * time.Millisecond
				}
				return 0
			}
			o := f.integrate()
			if open {
				requireEqual(t, o.Status, "interrupted")
				if !strings.Contains(o.Reason, "MERGE_HEAD still exists") {
					t.Fatal(o.Reason)
				}
			} else {
				requireEqual(t, o.Status, "refused")
				if !strings.Contains(o.Reason, "HEAD is unchanged") {
					t.Fatal(o.Reason)
				}
			}
			requireEqual(t, f.git(f.wt, "rev-parse", "HEAD"), f.feature)
		})
	}
}

// _reconcile_merge_execution_error: literal reasons and precedence when several
// post-state signals coexist. Temporary real repositories own every state.
func TestMergeReconciliationOrder(t *testing.T) {
	for _, kind := range []string{"inspection", "conflicts", "open", "completed", "ancestry_failure", "unproven", "staged", "staged_predirty", "dirty", "unchanged"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, kind == "conflicts")
			if kind == "staged_predirty" {
				// doc is tracked and the non-conflicting base does not change it.
				f.write(f.wt, "doc", "local edit before diagnosis\n")
			}
			d := f.diagnose("develop", true)
			if kind == "staged_predirty" {
				requireEqual(t, d.DirtyPaths, []string{"doc"})
				requireEqual(t, d.StagedPaths, []string{})
				requireEqual(t, d.blockingDirtyPaths(), []string{})
			}
			before := f.feature
			switch kind {
			case "inspection":
				f.r.Git = f.wrapper(`if [ "$3" = rev-parse ]; then printf '\377'; exit 0; fi`)
			case "conflicts":
				r, e := f.r.git(f.wt, "merge", "--no-edit", f.new)
				if e != nil || r.code == 0 {
					t.Fatalf("expected conflicts: %+v %v", r, e)
				}
			case "open":
				f.git(f.wt, "merge", "--no-commit", f.new)
			case "completed", "ancestry_failure":
				f.git(f.wt, "merge", "--no-edit", f.new)
			case "unproven":
				f.write(f.wt, "unexpected", "new")
				f.commit(f.wt)
			case "staged":
				f.write(f.wt, "new", "local")
				f.git(f.wt, "add", "new")
			case "staged_predirty":
				f.git(f.wt, "add", "doc")
				requireEqual(t, f.git(f.wt, "rev-parse", "HEAD"), before)
				open, e := f.r.mergeInProgress(f.wt)
				if e != nil {
					t.Fatal(e)
				}
				requireEqual(t, open, false)
			case "dirty":
				f.write(f.wt, "new", "local")
			case "unchanged":
				f.write(f.wt, "tmp/base-sync/old/artifact", "snapshot")
			}
			after := ""
			if kind != "inspection" {
				after = f.git(f.wt, "rev-parse", "HEAD")
			}
			if kind == "ancestry_failure" {
				f.r.Git = f.wrapper(`if [ "$3" = merge-base ]; then printf '\377'; exit 0; fi`)
			}
			// Unicode errors are not caught as BaseSyncError by Python.
			o, e := f.r.reconcileMerge(f.wt, MergeOutcome{Diagnosis: d}, before, &reviewprotocol.Error{Class: "GitExecutionError", Message: "lost channel"})
			if kind == "inspection" || kind == "ancestry_failure" {
				var pe *reviewprotocol.Error
				if !errors.As(e, &pe) || pe.Class != "UnicodeDecodeError" {
					t.Fatalf("%v", e)
				}
				return
			}
			if e != nil {
				t.Fatal(e)
			}
			prefix := "lost channel"
			switch kind {
			case "conflicts":
				requireEqual(t, o.Status, "conflicted")
				requireEqual(t, o.Reason, prefix+". After the git process group was stopped, the merge is in progress with conflicts in 1 file(s). Resolve them and commit, or use `sushisoup base-sync abort`; do not start another merge.")
			case "open":
				requireEqual(t, o.Status, "interrupted")
				requireEqual(t, o.Reason, prefix+". After the git process group was stopped, MERGE_HEAD still exists without unmerged paths. Conclude the existing merge with `git commit --no-edit`, or use `sushisoup base-sync abort`. Do not start another merge or push first.")
			case "completed":
				requireEqual(t, o.Status, "merged")
				requireEqual(t, o.Reason, prefix+". Reconciliation confirmed HEAD advanced to "+after[:12]+", contains both the prior feature HEAD and origin/develop, and has no open merge. Treat the merge as completed; re-run verification before pushing.")
			case "unproven":
				requireEqual(t, o.Status, "interrupted")
				requireEqual(t, o.Reason, prefix+". HEAD changed from "+before[:12]+" to "+after[:12]+", but reconciliation could not prove the new commit contains both the prior feature HEAD and current base. Inspect the history before any retry or push.")
			case "staged", "dirty":
				requireEqual(t, o.Status, "interrupted")
				requireEqual(t, o.Reason, prefix+". HEAD and MERGE_HEAD did not change, but git left index/worktree changes in: new. Inspect and preserve them before any retry; nothing was discarded.")
			case "staged_predirty":
				requireEqual(t, o.Status, "interrupted")
				requireEqual(t, o.Reason, prefix+". HEAD and MERGE_HEAD did not change, but git left index/worktree changes in: doc. Inspect and preserve them before any retry; nothing was discarded.")
			case "unchanged":
				requireEqual(t, o.Status, "refused")
				requireEqual(t, o.Reason, prefix+". Reconciliation confirmed HEAD is unchanged, no merge is open, and git left no new index/worktree changes. It is safe to retry after correcting the execution failure.")
			}
			if kind == "completed" {
				r, argv := f.loggingRunner()
				_, e = r.reconcileMerge(f.wt, MergeOutcome{Diagnosis: d}, before, baseError("lost channel"))
				if e != nil {
					t.Fatal(e)
				}
				ancestry := [][]string{}
				for _, a := range argv() {
					if a[2] == "merge-base" {
						ancestry = append(ancestry, a)
					}
				}
				requireEqual(t, ancestry, [][]string{{"-C", f.wt, "merge-base", "--is-ancestor", before, after}, {"-C", f.wt, "merge-base", "--is-ancestor", f.new, after}})
			}
		})
	}
}

// integrate_base non-conflict failure branches and --no-snapshot CLI.
func TestIntegrateGitRefusals(t *testing.T) {
	for _, kind := range []string{"declined", "half_merge", "abort_failed", "no_snapshot"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, false)
			real, e := exec.LookPath("git")
			if e != nil {
				t.Fatal(e)
			}
			if kind != "no_snapshot" {
				body := `if [ "$3" = merge ]; then
 if [ "$4" = --abort ]; then
 `
				if kind == "abort_failed" {
					body += `echo 'abort failed' >&2; exit 1
 `
				}
				body += fmt.Sprintf(`exec '%s' "$@"
 fi
 `, real)
				if kind != "declined" {
					body += fmt.Sprintf(`'%s' -C "$2" merge --no-commit --no-edit "$7" >/dev/null 2>&1 || exit 2
 `, real)
				}
				body += `echo 'declined' >&2; exit 1
 fi`
				f.r.Git = f.wrapper(body)
				o, e := f.r.Integrate(f.wt, "develop", "origin", "feat/145", "", true, true)
				if kind == "declined" {
					if e != nil {
						t.Fatal(e)
					}
					requireEqual(t, o.Status, "refused")
					requireEqual(t, o.Reason, "git declined to merge origin/develop into feat/145: declined. Nothing was merged and nothing was discarded.")
				} else {
					cleanup := ""
					if kind == "abort_failed" {
						cleanup = " (git merge --abort also failed: abort failed)"
					}
					requireEqual(t, e.Error(), "git merge origin/develop failed in "+f.wt+" without producing conflicts: declined"+cleanup)
				}
			} else {
				f.write(f.wt, "artifact", "local")
				var out, errout bytes.Buffer
				code := f.r.command([]string{"integrate", "--worktree", f.wt, "--base", "develop", "--branch", "feat/145", "--no-snapshot"}, &out, &errout)
				requireEqual(t, code, 0)
				requireEqual(t, errout.String(), "")
				var payload map[string]any
				if e := json.Unmarshal(out.Bytes(), &payload); e != nil {
					t.Fatal(e)
				}
				requireEqual(t, payload["snapshot_dir"], "")
				requireEqual(t, payload["status"], "merged")
				if _, ok := payload["escalation"]; ok {
					t.Fatal("unexpected escalation")
				}
				requireEqual(t, readFile(t, f.wt+"/artifact"), "local")
			}
		})
	}
}

func TestEscalationLiteral(t *testing.T) {
	// build_escalation_report: every line, including preserved Python wording.
	o := MergeOutcome{Status: "conflicted", Diagnosis: Diagnosis{Branch: "feat/145", Worktree: "/worktree", Behind: 2, Ahead: 1, Base: BaseRef{Remote: "origin", Branch: "develop", Fetched: true, CachedSHA: "old", FetchedSHA: "new"}}, ConflictedPaths: []string{"doc"}, Sections: [][2]string{{"doc", "1: <<<<<<< HEAD"}}, SnapshotDir: "/snapshot", SnapshottedPaths: []string{"artifact"}}
	want := "Base-branch recovery on `feat/145` needs a decision.\n\n- base: `origin/develop` at `new` (the worktree's cached ref was stale at `old`)\n- divergence: 2 behind, 1 ahead\n- worktree: `/worktree`\n\nConflicting files:\n- `doc`\n\nConflict sections:\n\n`doc`:\n\n```\n1: <<<<<<< HEAD\n```\n\nUncommitted files were preserved under `/snapshot`: `artifact`\n\nExact decision required: which of the conflicting versions is intended (or what the merged result should say), because the issue contract does not determine it."
	requireEqual(t, buildEscalationReport(o, ""), want)
	requireEqual(t, buildEscalationReport(o, "keep both versions"), strings.Replace(want, "which of the conflicting versions is intended (or what the merged result should say), because the issue contract does not determine it.", "keep both versions", 1))
	for _, status := range []string{"refused", "interrupted"} {
		o.Status = status
		o.Reason = "reason"
		got := buildEscalationReport(o, "")
		line := "Recovery stopped without changing anything: reason"
		if status == "interrupted" {
			line = "Recovery stopped in an interrupted state: reason"
		}
		if !strings.Contains(got, line) {
			t.Fatal(got)
		}
	}
}

func TestMergeReconciliationInspectionErrors(t *testing.T) {
	for _, ancestry := range []bool{false, true} {
		t.Run(fmt.Sprint(ancestry), func(t *testing.T) {
			f := newFixture(t, false)
			d := f.diagnose("develop", true)
			after := ""
			if ancestry {
				f.git(f.wt, "merge", "--no-edit", f.new)
				after = f.git(f.wt, "rev-parse", "HEAD")
				f.r.Git = f.wrapper(`if [ "$3" = merge-base ]; then sleep 2; fi`)
				f.r.TimeoutFor = func(args []string) time.Duration {
					if args[0] == "merge-base" {
						return 50 * time.Millisecond
					}
					return 0
				}
			} else {
				f.r.Git = f.root + "/unavailable-git"
			}
			o, e := f.r.reconcileMerge(f.wt, MergeOutcome{Diagnosis: d}, f.feature, baseError("lost channel"))
			if e != nil {
				t.Fatal(e)
			}
			requireEqual(t, o.Status, "interrupted")
			if ancestry {
				prefix := "lost channel. HEAD changed from " + f.feature[:12] + " to " + after[:12] + ", and ancestry inspection failed: "
				if !strings.HasPrefix(o.Reason, prefix) || !strings.HasSuffix(o.Reason, ". Inspect the history before any retry or push.") {
					t.Fatal(o.Reason)
				}
				requireEqual(t, o.MergeCommit, after)
			} else {
				if !strings.HasPrefix(o.Reason, "lost channel. The git process group was stopped, but repository state could not be fully inspected afterward: ") || !strings.HasSuffix(o.Reason, ". Inspect HEAD, MERGE_HEAD, the index, and unmerged paths before any retry or push.") {
					t.Fatal(o.Reason)
				}
			}
		})
	}
}

func waitForMarker(t *testing.T, path string) {
	t.Helper()
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, e := os.Stat(path); e == nil {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("process did not reach marker %s", path)
		case <-ticker.C:
		}
	}
}

// shutil.copy2 raises SpecialFileError for a FIFO instead of blocking on open.
// Bound the regression probe in a subprocess so removing the guard cannot
// leave a goroutine or FIFO reader behind in the test process.
func TestSnapshotFIFO(t *testing.T) {
	if wt := os.Getenv("SUSHISOUP_FIFO_SNAPSHOT_PROBE"); wt != "" {
		_, _, e := (&Runner{}).snapshotDirty(wt, []string{"localconf"})
		var pe *reviewprotocol.Error
		if !errors.As(e, &pe) || pe.Class != "SpecialFileError" {
			t.Fatalf("error=%v; want SpecialFileError", e)
		}
		requireEqual(t, pe.Message, "`"+wt+"/localconf` is a named pipe")
		return
	}
	f := newFixture(t, false)
	f.write(f.seed, "localconf", "BASE VERSION\n")
	f.commit(f.seed)
	f.git(f.seed, "push", "--quiet", "origin", "develop")
	if e := syscall.Mkfifo(f.wt+"/localconf", 0600); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSnapshotFIFO$")
	cmd.Env = append(os.Environ(), "SUSHISOUP_FIFO_SNAPSHOT_PROBE="+f.wt)
	output, e := cmd.CombinedOutput()
	if e != nil {
		t.Fatalf("FIFO snapshot did not reject promptly: %v (deadline=%v) %s", e, ctx.Err(), output)
	}
	_, e = f.r.Integrate(f.wt, "develop", "origin", "feat/145", "", true, true)
	var pe *reviewprotocol.Error
	if !errors.As(e, &pe) || pe.Class != "SpecialFileError" {
		t.Fatalf("integrate error=%v; want SpecialFileError", e)
	}
	info, e := os.Lstat(f.wt + "/localconf")
	if e != nil {
		t.Fatal(e)
	}
	requireEqual(t, info.Mode()&os.ModeNamedPipe, os.ModeNamedPipe)
	requireEqual(t, f.git(f.wt, "rev-parse", "HEAD"), f.feature)
}
