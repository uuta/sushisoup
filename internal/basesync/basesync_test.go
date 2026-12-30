package basesync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

type fixture struct {
	t                                                *testing.T
	r                                                Runner
	root, origin, seed, clone, wt, old, new, feature string
}

func newFixture(t *testing.T, conflict bool) *fixture {
	t.Helper()
	f := &fixture{t: t, root: t.TempDir()}
	f.origin = filepath.Join(f.root, "origin.git")
	f.seed = filepath.Join(f.root, "seed")
	f.clone = filepath.Join(f.root, "clone")
	f.wt = filepath.Join(f.root, "worktree")
	f.r.Environment = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com", "GIT_TERMINAL_PROMPT=0")
	f.git(f.root, "init", "--bare", "-b", "main", f.origin)
	f.git(f.root, "clone", "--quiet", f.origin, f.seed)
	f.write(f.seed, "doc", "initial\n")
	f.commit(f.seed)
	f.git(f.seed, "push", "--quiet", "origin", "main")
	f.git(f.seed, "checkout", "--quiet", "-b", "develop")
	f.git(f.seed, "push", "--quiet", "origin", "develop")
	f.old = f.git(f.seed, "rev-parse", "HEAD")
	f.git(f.root, "clone", "--quiet", f.origin, f.clone)
	f.git(f.clone, "worktree", "add", "-b", "feat/145", f.wt, "origin/develop")
	f.write(f.wt, "doc", "initial\nfeature\n")
	f.commit(f.wt)
	f.feature = f.git(f.wt, "rev-parse", "HEAD")
	f.git(f.wt, "push", "--quiet", "origin", "feat/145")
	if conflict {
		f.write(f.seed, "doc", "initial\nbase\n")
	} else {
		f.write(f.seed, "other", "base\n")
	}
	f.commit(f.seed)
	f.write(f.seed, "second", "second\n")
	f.commit(f.seed)
	f.git(f.seed, "push", "--quiet", "origin", "develop")
	f.new = f.git(f.seed, "rev-parse", "HEAD")
	return f
}
func (f *fixture) git(wt string, args ...string) string {
	f.t.Helper()
	r, e := f.r.git(wt, args...)
	if e != nil || r.code != 0 {
		f.t.Fatalf("git %q: %v %s", args, e, r.stderr)
	}
	return pytext.Strip(r.out)
}
func (f *fixture) write(wt, path, content string) {
	f.t.Helper()
	p := filepath.Join(wt, path)
	if e := os.MkdirAll(filepath.Dir(p), 0755); e != nil {
		f.t.Fatal(e)
	}
	if e := os.WriteFile(p, []byte(content), 0644); e != nil {
		f.t.Fatal(e)
	}
}
func (f *fixture) commit(wt string) {
	f.git(wt, "add", "--all")
	f.git(wt, "commit", "--quiet", "-m", "change")
}
func requireError(t *testing.T, e error, want string) {
	t.Helper()
	if e == nil || !strings.Contains(e.Error(), want) {
		t.Fatalf("error=%v; want %q", e, want)
	}
}
func requireEqual(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v; want %#v", got, want)
	}
}
func (f *fixture) diagnose(base string, fetch bool) Diagnosis {
	f.t.Helper()
	d, e := f.r.Diagnose(f.wt, base, "origin", "", "", fetch, false)
	if e != nil {
		f.t.Fatal(e)
	}
	return d
}
func (f *fixture) wrapper(body string) string {
	f.t.Helper()
	p := filepath.Join(f.root, fmt.Sprintf("git-wrapper-%d", time.Now().UnixNano()))
	real, e := exec.LookPath("git")
	if e != nil {
		f.t.Fatal(e)
	}
	script := "#!/bin/sh\n" + body + "\nexec " + "'" + strings.ReplaceAll(real, "'", "'\\''") + "' \"$@\"\n"
	// A concurrent fork can inherit the writable script FD until exec closes it.
	// Linux rejects executing that inode with ETXTBSY in the meantime.
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
	if e = os.WriteFile(p, []byte(script), 0755); e != nil {
		f.t.Fatal(e)
	}
	return p
}
func (f *fixture) loggingRunner() (*Runner, func() [][]string) {
	f.t.Helper()
	log := filepath.Join(f.root, "argv.jsonl")
	real, e := exec.LookPath("git")
	if e != nil {
		f.t.Fatal(e)
	}
	binary, e := os.Executable()
	if e != nil {
		f.t.Fatal(e)
	}
	p := f.wrapper("exec '" + strings.ReplaceAll(binary, "'", "'\\''") + "' -test.run=^TestLoggingGitHelper$ -- '" + strings.ReplaceAll(log, "'", "'\\''") + "' '" + strings.ReplaceAll(real, "'", "'\\''") + "' \"$@\"")
	r := f.r
	r.Environment = append(r.Environment, "SUSHISOUP_TEST_LOGGING_GIT=1")
	r.Git = p
	return &r, func() [][]string {
		data, e := os.ReadFile(log)
		if e != nil {
			f.t.Fatal(e)
		}
		out := [][]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			var argv []string
			if e = json.Unmarshal([]byte(line), &argv); e != nil {
				f.t.Fatal(e)
			}
			out = append(out, argv)
		}
		return out
	}
}

// Python TestStaleRefDiagnosis: all seven cases.
func TestStaleRefDiagnosis(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	d := f.diagnose("develop", false)
	requireEqual(t, d.Behind, 0)
	requireEqual(t, d.Base.Fetched, false)
	requireEqual(t, d.recommendation(), "up_to_date")
	d = f.diagnose("develop", true)
	requireEqual(t, []int{d.Behind, d.Ahead}, []int{2, 1})
	requireEqual(t, d.Base.CachedSHA, f.old)
	requireEqual(t, d.Base.FetchedSHA, f.new)
	requireEqual(t, d.ConflictedPaths, []string{"doc"})
	requireEqual(t, d.recommendation(), "resolve_conflicts")
	ref, e := f.r.fetchBase(f.wt, "develop", "origin", true)
	if e != nil {
		t.Fatal(e)
	}
	requireEqual(t, ref.CachedSHA, ref.FetchedSHA)
	requireEqual(t, f.diagnose("main", true).Behind, 0)
	_, e = f.r.Diagnose(f.wt, "missing", "origin", "", "", true, false)
	requireError(t, e, "git fetch origin missing failed in ")
	f.git(f.wt, "checkout", "--quiet", "-b", "develop", "origin/develop")
	_, e = f.r.Diagnose(f.wt, "develop", "origin", "", "", false, false)
	requireError(t, e, "the worktree is on the base branch 'develop'")
	f.git(f.wt, "checkout", "--quiet", "feat/145")
	for _, count := range []string{"0", "x y"} {
		r := f.r
		r.Git = f.wrapper("if [ \"$3\" = rev-list ]; then printf '" + count + "'; exit 0; fi")
		_, e = r.Diagnose(f.wt, "develop", "origin", "", "", false, false)
		want := "unexpected result"
		if count == "x y" {
			want = "non-numeric counts"
		}
		requireError(t, e, want)
	}
}

// Python TestBranchGuardFailsClosed and TestBranchPinning (integration deferred).
func TestBranchGuardFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, branch, managed, remote, head, want string
		localDelete                               bool
	}{
		{name: "empty", want: "no expected feature branch was given"},
		{name: "named_default", branch: "main", want: "repository default branch"},
		{name: "remote_HEAD_after_clone_change", branch: "feat/145", managed: "develop", head: "feat/145", want: "repository default branch"},
		{name: "managed_differs", branch: "feat/145", managed: "develop"},
		{name: "known_managed", branch: "main", managed: "main", localDelete: true, want: "configured managed checkout branch"},
		{name: "supplied_not_fallback", branch: "main", managed: "develop", head: "unborn", want: "could not be determined safely"},
		{name: "unresolved", branch: "main", head: "unborn", want: "could not be determined safely"},
		{name: "selected_remote", branch: "feat/145", remote: "upstream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, false)
			remote := tc.remote
			if remote == "" {
				remote = "origin"
			}
			if remote != "origin" {
				f.git(f.clone, "remote", "rename", "origin", remote)
			}
			if tc.head != "" {
				f.git(f.origin, "symbolic-ref", "HEAD", "refs/heads/"+tc.head)
			}
			if tc.localDelete {
				f.git(f.clone, "symbolic-ref", "-d", "refs/remotes/"+remote+"/HEAD")
			}
			local, e := f.r.resolveDefault(f.wt, "", remote, false)
			if e != nil {
				t.Fatal(e)
			}
			if tc.head == "feat/145" {
				requireEqual(t, local, "main")
			}
			before := f.git(f.origin, "rev-parse", "main")
			_, e = f.r.Push(f.wt, "develop", tc.branch, tc.managed, remote)
			if tc.want != "" {
				requireError(t, e, tc.want)
				e = f.r.Abort(f.wt, tc.branch, tc.managed, remote)
				requireError(t, e, tc.want)
			} else if e != nil {
				t.Fatal(e)
			}
			requireEqual(t, f.git(f.origin, "rev-parse", "main"), before)
		})
	}
}
func TestBranchPinning(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	_, e := f.r.Push(f.clone, "develop", "feat/145", "", "origin")
	requireError(t, e, "is on 'main', not the expected feature branch 'feat/145'")
	e = f.r.Abort(f.clone, "feat/145", "", "origin")
	requireError(t, e, "refusing to abort a merge:")
	_, e = f.r.Push(f.wt, "feat/145", "feat/145", "", "origin")
	requireError(t, e, "the worktree is on the base branch 'feat/145'")
	_, e = f.r.Push(f.wt, "develop", "feat/145", "", "origin")
	if e != nil {
		t.Fatal(e)
	}
	f.git(f.wt, "checkout", "--detach", "HEAD")
	_, e = f.r.currentBranch(f.wt)
	requireError(t, e, "is on a detached HEAD")
}
func TestOperandInjection(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	for _, b := range []string{"--upload-pack=/tmp/evil", "bad..name", "has space", "tilde~1", "ends.lock", "+x", "", "日本/ok"} {
		e := f.r.validateBranch(f.wt, b, "the base branch")
		if b == "日本/ok" {
			if e != nil {
				t.Fatal(e)
			}
		} else if e == nil {
			t.Fatalf("accepted %q", b)
		}
	}
	for _, b := range []string{"--upload-pack=/tmp/evil", "+x"} {
		_, e := f.r.Diagnose(f.wt, b, "origin", "", "", true, false)
		requireError(t, e, "refusing to use ")
		_, e = f.r.Push(f.wt, "develop", b, "", "origin")
		requireError(t, e, "refusing to use ")
		_, e = f.r.Push(f.wt, "develop", "feat/145", b, "origin")
		requireError(t, e, "the default branch")
	}
	_, e := f.r.Diagnose(f.wt, "develop", "--upload-pack=/tmp/evil", "", "", true, false)
	requireError(t, e, "as a git remote")
	f.git(f.wt, "branch", "+x")
	_, e = f.r.Push(f.wt, "develop", "+x", "", "origin")
	requireError(t, e, "becomes git's force marker")
	f.git(f.wt, "checkout", "-b", "feat/slashed")
	_, e = f.r.Push(f.wt, "develop", "feat/slashed", "", "origin")
	if e != nil {
		t.Fatal(e)
	}
}

func TestRegexAndSplitlines(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		s  string
		ok bool
	}{{"origin", true}, {"origin\n", true}, {"a/b._-0", true}, {"origin\n\n", false}, {"-origin", false}, {"éorigin", false}, {"originé", false}, {"origin\u2028", false}, {"", false}, {"origin\rx", false}} {
		requireEqual(t, validateRemote(tc.s) == nil, tc.ok)
	}
	for _, tc := range []struct {
		s  string
		ok bool
	}{{"100644 abcdef0 1\tx\n日", true}, {"100644 abcdef0 3\tx\n", true}, {"100644 abcdef0 2\t", false}, {"é100644 abcdef0 1\tx", false}, {"100648 abcdef0 1\tx", false}, {"100644 abcdefé 1\tx", false}, {"100644 abcdef0 4\tx", false}} {
		requireEqual(t, mergeStage.MatchString(tc.s), tc.ok)
	}
	requireEqual(t, splitlines("a\r\nb\rc\nd\ve\ff\x1cg\x1dh\x1ei\u0085j\u2028k\u2029"), []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"})
	requireEqual(t, splitlines("\n\n"), []string{"", ""})
	requireEqual(t, splitlines(""), []string{})
}

// Python TestReviewedFeaturePublication: the CLI's plain publication cases.
func TestReviewedFeaturePublication(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	baseBefore := f.git(f.origin, "rev-parse", "develop")
	f.git(f.origin, "update-ref", "-d", "refs/heads/feat/145")
	r, read := f.loggingRunner()
	_, e := r.Push(f.wt, "develop", "feat/145", "", "origin")
	if e != nil {
		t.Fatal(e)
	}
	requireEqual(t, f.git(f.origin, "rev-parse", "feat/145"), f.feature)
	requireEqual(t, f.git(f.origin, "rev-parse", "develop"), baseBefore)
	calls := read()
	requireEqual(t, calls, [][]string{{"-C", f.wt, "check-ref-format", "refs/heads/feat/145"}, {"-C", f.wt, "ls-remote", "--symref", "--", "origin", "HEAD"}, {"-C", f.wt, "check-ref-format", "refs/heads/main"}, {"-C", f.wt, "rev-parse", "--abbrev-ref", "HEAD"}, {"-C", f.wt, "push", "origin", "--", "feat/145:refs/heads/feat/145"}})
	f.git(f.origin, "update-ref", "refs/heads/feat/145", f.old)
	_, e = f.r.Push(f.wt, "develop", "feat/145", "", "origin")
	if e != nil {
		t.Fatal(e)
	}
	f.git(f.seed, "fetch", "origin", "feat/145")
	f.git(f.seed, "checkout", "-b", "feat/145", "FETCH_HEAD")
	f.write(f.seed, "remote-only", "remote")
	f.commit(f.seed)
	f.git(f.seed, "push", "origin", "feat/145")
	remoteHead := f.git(f.origin, "rev-parse", "feat/145")
	f.write(f.wt, "local-only", "local")
	f.commit(f.wt)
	_, e = f.r.Push(f.wt, "develop", "feat/145", "", "origin")
	requireError(t, e, "git push origin feat/145 failed")
	requireEqual(t, f.git(f.origin, "rev-parse", "feat/145"), remoteHead)
}

// Python unusual path and staged rename diagnosis cases (:945, :1123, :1149).
func TestPaths(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	odd := "odd\t\n\"日本"
	f.write(f.seed, odd, "incoming")
	f.commit(f.seed)
	f.git(f.seed, "push", "origin", "develop")
	f.write(f.wt, ".gitignore", odd+"\nignored\n")
	f.write(f.wt, odd, "local")
	f.write(f.wt, "ignored", "local")
	f.git(f.wt, "mv", "doc", "renamed")
	d := f.diagnose("develop", true)
	if !contains(d.IncomingPaths, odd) || !contains(d.DirtyPaths, odd) {
		t.Fatal(d)
	}
	requireEqual(t, d.StagedPaths, []string{"doc", "renamed"})
	if !contains(d.DirtyPaths, "doc") {
		t.Fatal(d.DirtyPaths)
	}
	requireEqual(t, d.recommendation(), "commit_or_unstage")
	if !contains(d.blockingDirtyPaths(), odd) {
		t.Fatal(d.blockingDirtyPaths())
	}
	p, e := f.r.untrackedOverwrites(f.wt, []string{odd, "ignored", "absent"})
	if e != nil {
		t.Fatal(e)
	}
	requireEqual(t, p, sortedUnique([]string{odd, "ignored"}))
	f.write(f.seed, "doc", "changed\n")
	f.commit(f.seed)
	f.git(f.seed, "push", "origin", "develop")
	d = f.diagnose("develop", true)
	if !contains(d.blockingDirtyPaths(), "doc") {
		t.Fatal(d.blockingDirtyPaths())
	}
}
func contains(p []string, v string) bool {
	for _, s := range p {
		if s == v {
			return true
		}
	}
	return false
}

func TestAbort(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	f.diagnose("develop", true)
	r, e := f.r.git(f.wt, "merge", "--no-edit", "FETCH_HEAD")
	if e != nil || r.code != 1 {
		t.Fatalf("%v %#v", e, r)
	}
	runner, read := f.loggingRunner()
	var out, errout bytes.Buffer
	code := runner.command([]string{"abort", "--worktree", f.wt, "--branch", "feat/145"}, &out, &errout)
	requireEqual(t, code, 0)
	requireEqual(t, out.String(), "{\n  \"command\": \"abort\",\n  \"status\": \"aborted\"\n}\n")
	calls := read()
	requireEqual(t, calls[len(calls)-1], []string{"-C", f.wt, "merge", "--abort"})
	requireEqual(t, f.git(f.wt, "rev-parse", "HEAD"), f.feature)
	requireError(t, f.r.Abort(f.wt, "feat/145", "", "origin"), "git merge --abort failed in ")
}

func TestCli(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	var out, errout bytes.Buffer
	args := []string{"diagnose", "--worktree", f.wt, "--base", "develop"}
	requireEqual(t, f.r.command(args, &out, &errout), 0)
	d := f.diagnose("develop", true)
	d.Base.CachedSHA = f.old
	want, e := pyjson.Encode(d.object(true), pyjson.ASCIIIndent)
	if e != nil {
		t.Fatal(e)
	}
	requireEqual(t, out.String(), string(want)+"\n")
	f.git(f.origin, "symbolic-ref", "HEAD", "refs/heads/feat/145")
	out.Reset()
	errout.Reset()
	requireEqual(t, f.r.command(append(args, "--branch", "feat/145", "--default-branch", "develop"), &out, &errout), 1)
	if !strings.Contains(errout.String(), "repository default branch") {
		t.Fatal(errout.String())
	}
	f.git(f.origin, "symbolic-ref", "HEAD", "refs/heads/main")
	f.git(f.clone, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/feat/145")
	local, err := f.r.resolveDefault(f.wt, "", "origin", false)
	if err != nil {
		t.Fatal(err)
	}
	requireEqual(t, local, "feat/145")
	out.Reset()
	errout.Reset()
	requireEqual(t, f.r.command(append(args, "--branch", "feat/145", "--default-branch", "develop"), &out, &errout), 0)
	requireEqual(t, f.git(f.wt, "rev-parse", "HEAD"), f.feature)
	for _, tc := range []struct {
		args    []string
		code    int
		message string
	}{
		{[]string{"integrate"}, 2, ""}, {[]string{"push", "--worktree", f.wt, "--base", "develop"}, 2, ""},
		{[]string{"diagnose", "--worktree", "/no/such/path", "--base", "develop"}, 1, "is not a git worktree"},
		{[]string{"push", "--worktree", f.clone, "--base", "develop", "--branch", "feat/145"}, 1, "not the expected feature branch"},
		{[]string{"push", "--worktree", f.wt, "--base", "develop", "--branch", ""}, 1, "no expected feature branch"},
		{[]string{"diagnose", "--worktree", f.wt, "--base", "develop", "--no-snapshot"}, 2, ""},
	} {
		out.Reset()
		errout.Reset()
		requireEqual(t, f.r.command(tc.args, &out, &errout), tc.code)
		if tc.message != "" {
			if !strings.HasPrefix(errout.String(), "ERROR: ") || !strings.Contains(errout.String(), tc.message) {
				t.Fatal(errout.String())
			}
		}
	}
	out.Reset()
	errout.Reset()
	requireEqual(t, f.r.command([]string{"push", "--worktree", f.wt, "--base", "develop", "--branch", "feat/145"}, &out, &errout), 0)
	requireEqual(t, out.String(), "{\n  \"branch\": \"feat/145\",\n  \"command\": \"push\",\n  \"status\": \"pushed\"\n}\n")
}

func TestRunner(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	for _, stream := range []string{"stdout", "stderr"} {
		t.Run(stream, func(t *testing.T) {
			r := f.r
			body := "printf '\\377'"
			if stream == "stderr" {
				body += " >&2"
			}
			r.Git = f.wrapper(body + "\nexit 0")
			_, e := r.git(f.wt, "status")
			pe, ok := e.(*reviewprotocol.Error)
			if !ok || pe.Class != "UnicodeDecodeError" {
				t.Fatal(e)
			}
		})
	}
	r := f.r
	r.Git = f.wrapper("printf 'a\\r\\nb\\rc\\n'\nprintf 'd\\r\\ne\\r' >&2\nexit 3")
	reply, e := r.git(f.wt, "status")
	if e != nil {
		t.Fatal(e)
	}
	requireEqual(t, reply, gitReply{"a\nb\nc\n", "d\ne\n", 3})
	r.Git = filepath.Join(f.root, "missing")
	_, e = r.git(f.wt, "status")
	requireError(t, e, "could not run git in ")
	r.Git = f.wrapper("sleep 30 &\nwait\nexit 0")
	r.Timeout = 30 * time.Millisecond
	start := time.Now()
	_, e = r.git(f.wt, "status")
	requireError(t, e, "git status timed out after 120s in ")
	if time.Since(start) > 10*time.Second {
		t.Fatal("timeout did not terminate child group")
	}
}

func TestDiagnoseFetchesBranchWithSameNameAsTag(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	f.git(f.origin, "tag", "develop", f.old)

	d := f.diagnose("develop", true)
	requireEqual(t, d.Base.FetchedSHA, f.new)
}

// Every argv in base_sync.diagnose, including guard duplication and FETCH_HEAD.
func TestDiagnoseArgv(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	r, read := f.loggingRunner()
	_, e := r.Diagnose(f.wt, "develop", "origin", "feat/145", "develop", true, true)
	if e != nil {
		t.Fatal(e)
	}
	expected := [][]string{
		{"check-ref-format", "refs/heads/develop"}, {"check-ref-format", "refs/heads/feat/145"}, {"check-ref-format", "refs/heads/develop"}, {"ls-remote", "--symref", "--", "origin", "HEAD"}, {"check-ref-format", "refs/heads/main"}, {"rev-parse", "--abbrev-ref", "HEAD"},
		{"check-ref-format", "refs/heads/develop"}, {"rev-parse", "--verify", "--quiet", "refs/remotes/origin/develop^{commit}"}, {"fetch", "origin", "--", "refs/heads/develop"}, {"rev-parse", "--verify", "--quiet", "FETCH_HEAD^{commit}"}, {"merge-base", "HEAD", f.new}, {"rev-list", "--left-right", "--count", f.new + "...HEAD"}, {"diff", "--name-only", "-z", f.old, f.new, "--"}, {"merge-tree", "--write-tree", "-z", "HEAD", f.new}, {"status", "--porcelain", "-z", "--untracked-files=all"}, {"diff", "--cached", "--name-only", "--no-renames", "-z"}, {"ls-files", "-z", "--", "doc", "second"},
	}
	for i := range expected {
		expected[i] = append([]string{"-C", f.wt}, expected[i]...)
	}
	requireEqual(t, read(), expected)
}

// Python guard texts and precedence are literals, independent of production builders.
func TestGuardMessages(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	for _, tc := range []struct{ branch, managed, remote, want string }{
		{"", "", "-bad", "refusing to push: no expected feature branch was given. Base recovery must name the branch the run owns (feat/<issue>); an empty value is refused rather than treated as no constraint."},
		{"-bad", "", "-bad", "refusing to use '-bad' as the feature branch: a branch name beginning with '-' is read by git as an option (e.g. --upload-pack=..., which would execute a program), not as a ref."},
		{"+x", "", "origin", "refusing to use '+x' as the feature branch: a branch name beginning with '+' becomes git's force marker in a push refspec. Base recovery only performs plain non-force pushes."},
		{"bad..name", "", "origin", "refusing to use 'bad..name' as the feature branch: it is not a valid git branch name."},
		{"feat/145", "feat/145", "-bad", "refusing to push: 'feat/145' is the configured managed checkout branch. Base recovery only ever operates on an issue's own feature branch; it never modifies or pushes a base or managed checkout branch."},
		{"feat/145", "", "-bad", "refusing to use '-bad' as a git remote: a remote must be a plain name and must not begin with '-', which git would read as an option."},
		{"main", "", "origin", "refusing to push: 'main' is the repository default branch. Base recovery only ever operates on an issue's own feature branch; it never modifies or pushes a base or default branch, whatever branch the caller names."},
	} {
		_, e := f.r.Push(f.wt, "develop", tc.branch, tc.managed, tc.remote)
		if e == nil {
			t.Fatal("accepted")
		}
		requireEqual(t, e.(*reviewprotocol.Error).Message, tc.want)
	}
	_, e := f.r.Push(f.clone, "develop", "feat/145", "", "origin")
	requireEqual(t, e.(*reviewprotocol.Error).Message, "refusing to push: "+f.clone+" is on 'main', not the expected feature branch 'feat/145'. Base recovery only ever operates on the issue's own branch in its own worktree; it never modifies or pushes a base or default branch.")
	_, e = f.r.Push(f.wt, "feat/145", "feat/145", "", "origin")
	requireEqual(t, e.(*reviewprotocol.Error).Message, "refusing to push: the worktree is on the base branch 'feat/145'. Base recovery only ever operates on the issue's own feature branch inside its own worktree.")
	f.git(f.origin, "symbolic-ref", "HEAD", "refs/heads/unborn")
	_, e = f.r.Push(f.wt, "develop", "feat/145", "", "origin")
	requireEqual(t, e.(*reviewprotocol.Error).Message, "refusing to push: the repository default branch could not be determined safely from remote 'origin' in "+f.wt+". Recovery will not mutate a branch it cannot prove is not the current remote default; repair remote HEAD resolution and retry.")
}

func TestGitFailureMessages(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	r := f.r
	r.Git = f.wrapper("printf ' problem \\n' >&2\nexit 2")
	_, e := r.ok(f.wt, "reading HEAD", "rev-parse", "--abbrev-ref", "HEAD")
	requireEqual(t, e.(*reviewprotocol.Error).Message, "reading HEAD failed in "+f.wt+": git rev-parse --abbrev-ref HEAD: problem")
	_, e = r.okPaths(f.wt, "listing incoming base changes", "diff", "--name-only", "-z", "ours", "theirs", "--")
	requireEqual(t, e.(*reviewprotocol.Error).Message, "listing incoming base changes failed in "+f.wt+": git diff --name-only -z ours theirs --: problem")
	_, e = r.dirtyPaths(f.wt)
	requireEqual(t, e.(*reviewprotocol.Error).Message, "reading worktree status failed in "+f.wt+": problem")
	_, e = r.stagedPaths(f.wt)
	requireEqual(t, e.(*reviewprotocol.Error).Message, "reading the staged index failed in "+f.wt+": problem")
	_, e = r.untrackedOverwrites(f.wt, []string{"doc"})
	requireEqual(t, e.(*reviewprotocol.Error).Message, "listing tracked paths failed in "+f.wt+": problem")
	_, e = r.mergeConflicts(f.wt, "ours", "theirs")
	requireEqual(t, e.(*reviewprotocol.Error).Message, "git merge-tree ours theirs failed in "+f.wt+": problem")
	r.Git = f.wrapper("if [ \"$3\" = fetch ]; then printf ' problem \\n' >&2; exit 1; fi")
	_, e = r.fetchBase(f.wt, "develop", "origin", true)
	requireEqual(t, e.(*reviewprotocol.Error).Message, "git fetch origin develop failed in "+f.wt+": problem")
	r.Git = f.wrapper("if [ \"$6\" = 'FETCH_HEAD^{commit}' ]; then exit 1; fi")
	_, e = r.fetchBase(f.wt, "develop", "origin", true)
	requireEqual(t, e.(*reviewprotocol.Error).Message, "git fetch origin develop in "+f.wt+" left no resolvable FETCH_HEAD; cannot determine the current base commit")
	_, e = f.r.fetchBase(f.wt, "absent", "origin", false)
	requireEqual(t, e.(*reviewprotocol.Error).Message, "origin/absent is not present locally and fetching is disabled; cannot diagnose against it")
	for _, action := range []string{"abort", "push"} {
		r.Git = f.wrapper("if [ \"$3\" = merge ] || [ \"$3\" = push ]; then printf ' problem \\n' >&2; exit 1; fi")
		if action == "abort" {
			e = r.Abort(f.wt, "feat/145", "", "origin")
			requireEqual(t, e.(*reviewprotocol.Error).Message, "git merge --abort failed in "+f.wt+": problem")
		} else {
			_, e = r.Push(f.wt, "develop", "feat/145", "", "origin")
			requireEqual(t, e.(*reviewprotocol.Error).Message, "git push origin feat/145 failed in "+f.wt+": problem")
		}
	}
}

func TestDefaultResolutionRecords(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	for _, output := range []string{"", "ref: malformed", "ref: refs/heads/main\tHEAD\nref: refs/heads/main\tHEAD\n", "ref: refs/tags/main\tHEAD\n"} {
		r := f.r
		r.Git = f.wrapper("if [ \"$3\" = ls-remote ]; then printf '%s' '" + output + "'; exit 0; fi")
		b, e := r.resolveDefault(f.wt, "", "origin", true)
		if e != nil {
			t.Fatal(e)
		}
		requireEqual(t, b, "")
	}
	f.git(f.clone, "remote", "rename", "origin", "upstream")
	b, e := f.r.resolveDefault(f.wt, "", "origin", false)
	if e != nil {
		t.Fatal(e)
	}
	requireEqual(t, b, "")
	r, read := f.loggingRunner()
	b, e = r.resolveDefault(f.wt, "", "upstream", false)
	if e != nil {
		t.Fatal(e)
	}
	requireEqual(t, b, "main")
	requireEqual(t, read(), [][]string{{"-C", f.wt, "symbolic-ref", "--quiet", "--short", "refs/remotes/upstream/HEAD"}, {"-C", f.wt, "check-ref-format", "refs/heads/main"}})
}

func TestCLIParsingAndDecodeError(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"diagnose", "--worktree", f.wt, "--base", "develop", "--no-fetch=false"}, 2},
		{[]string{"diagnose", "-worktree", f.wt, "--base", "develop"}, 2},
		{[]string{"push", "--worktree", f.wt, "--base", "develop", "--branch", "--injected"}, 2},
		{[]string{"diagnose", "--work", f.wt, "--base", "develop", "--no-f"}, 0},
		{[]string{"push", "--worktree", f.wt, "--base", "develop", "--branch=-bad"}, 1},
		{[]string{"push", "--worktree", f.wt, "--base", "develop", "--branch", "-5"}, 1},
		{[]string{"diagnose", "--worktree", f.wt, "--b", "develop"}, 2},
		{[]string{"diagnose", "--help"}, 0},
	} {
		var out, errout bytes.Buffer
		requireEqual(t, f.r.command(tc.args, &out, &errout), tc.code)
	}
	for _, stream := range []string{"", " >&2"} {
		r := f.r
		r.Git = f.wrapper("printf '\\377'" + stream + "\nexit 0")
		var out, errout bytes.Buffer
		requireEqual(t, r.command([]string{"push", "--worktree", f.wt, "--base", "develop", "--branch", "feat/145"}, &out, &errout), 1)
		requireEqual(t, errout.String(), "ERROR: UnicodeDecodeError: git output is not UTF-8\n")
	}
	// Python json.dump(sort_keys=True, ensure_ascii=True) includes nested sorting.
	d := Diagnosis{Worktree: "日本", Branch: "feat/x", Base: BaseRef{Branch: "develop", Remote: "origin"}}
	data, e := pyjson.Encode(d.object(true), pyjson.ASCIIIndent)
	if e != nil {
		t.Fatal(e)
	}
	want := "{\n  \"ahead\": 0,\n  \"base\": {\n    \"branch\": \"develop\",\n    \"cached_sha\": \"\",\n    \"fetched\": false,\n    \"fetched_sha\": \"\",\n    \"ref\": \"origin/develop\",\n    \"remote\": \"origin\",\n    \"stale\": false\n  },\n  \"behind\": 0,\n  \"blocking_dirty_paths\": [],\n  \"branch\": \"feat/x\",\n  \"command\": \"diagnose\",\n  \"conflicted_paths\": [],\n  \"conflicting\": false,\n  \"dirty_paths\": [],\n  \"incoming_paths\": [],\n  \"merge_base\": \"\",\n  \"recommendation\": \"up_to_date\",\n  \"staged_paths\": [],\n  \"untracked_overwrites\": [],\n  \"verified\": false,\n  \"worktree\": \"\\u65e5\\u672c\"\n}"
	requireEqual(t, string(data), want)
}

// Python diagnose constructs Path(worktree), which retains '..' for the OS to
// resolve after following a symlink. Diagnose, push and abort must agree on it.
func TestSymlinkParentWorktree(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	subdir := filepath.Join(f.wt, "subdir")
	checkouts := filepath.Join(f.root, "checkouts")
	for _, dir := range []string{subdir, checkouts} {
		if e := os.MkdirAll(dir, 0755); e != nil {
			t.Fatal(e)
		}
	}
	link := filepath.Join(checkouts, "link")
	if e := os.Symlink(subdir, link); e != nil {
		t.Fatal(e)
	}
	// Do not use filepath.Join: lexical collapse would select checkouts instead.
	operand := link + "/.."
	f.write(f.wt, ".gitignore", "other\n")
	f.write(f.wt, "other", "local ignored content\n")
	r, read := f.loggingRunner()
	d, e := r.Diagnose(operand, "develop", "origin", "feat/145", "", true, true)
	if e != nil {
		t.Fatal(e)
	}
	requireEqual(t, d.Worktree, operand)
	requireEqual(t, d.Base.FetchedSHA, f.new)
	requireEqual(t, d.UntrackedOverwrites, []string{"other"})
	if e = os.Remove(filepath.Join(f.wt, "other")); e != nil {
		t.Fatal(e)
	}
	_, e = r.Push(operand, "develop", "feat/145", "", "origin")
	if e != nil {
		t.Fatal(e)
	}
	f.git(f.wt, "merge", "--no-commit", "--no-ff", "FETCH_HEAD")
	if e = r.Abort(operand, "feat/145", "", "origin"); e != nil {
		t.Fatal(e)
	}
	requireEqual(t, f.git(f.wt, "rev-parse", "HEAD"), f.feature)
	for _, argv := range read() {
		requireEqual(t, argv[:2], []string{"-C", operand})
	}
	// The directory selected by lexical cleaning contains no repository.
	if _, e = os.Stat(filepath.Join(checkouts, ".git")); !os.IsNotExist(e) {
		t.Fatalf("unexpected checkout .git: %v", e)
	}
}

func TestPythonWorktreePath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"", "."}, {"./", "."}, {"./repo//sub/../", "repo/sub/.."},
		{"/a/./link/..", "/a/link/.."}, {"//a/link/..", "//a/link/.."},
		{"///a/link/..", "/a/link/.."}, {"/", "/"}, {"//", "//"},
		{"a/../../b", "a/../../b"},
	} {
		requireEqual(t, pythonPath(tc.in), tc.want)
	}
}

func TestCLINegativeNumberRegex(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		operand string
		want    bool
	}{
		{"-5", true}, {"-.5", true}, {"-0.5", true}, {"-5.", false},
		{"-٥", false}, {"é-5", false}, {"-5é", false}, {"-5\n", false},
	} {
		requireEqual(t, negativeNumber.MatchString(tc.operand), tc.want)
	}
}

// The shell wrapper re-runs only this helper, which logs exact argv as JSON
// before replacing itself with Git. Ordinary test runs do nothing here.
func TestLoggingGitHelper(t *testing.T) {
	if os.Getenv("SUSHISOUP_TEST_LOGGING_GIT") != "1" {
		return
	}
	index := 0
	for index < len(os.Args) && os.Args[index] != "--" {
		index++
	}
	if index+3 > len(os.Args) {
		os.Exit(2)
	}
	log, real, args := os.Args[index+1], os.Args[index+2], os.Args[index+3:]
	file, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		os.Exit(2)
	}
	if err = json.NewEncoder(file).Encode(args); err != nil {
		os.Exit(2)
	}
	if err = file.Close(); err != nil {
		os.Exit(2)
	}
	if err = syscall.Exec(real, append([]string{real}, args...), os.Environ()); err != nil {
		os.Exit(2)
	}
}
