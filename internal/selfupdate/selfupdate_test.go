package selfupdate

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uuta/sushisoup/internal/slack"
)

type fixture struct {
	o                                Options
	root, realGit, origin, old, next string
	stderr                           bytes.Buffer
}

func file(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(path, []byte(content), mode); e != nil {
		t.Fatal(e)
	}
}
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
func (f *fixture) git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(f.realGit, append([]string{"-C", dir}, args...)...)
	cmd.Env = f.o.Environment
	out, e := cmd.CombinedOutput()
	if e != nil {
		t.Fatalf("fixture git %q: %v %s", args, e, out)
	}
	return strings.TrimSpace(string(out))
}
func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	git, e := exec.LookPath("git")
	if e != nil {
		t.Fatal(e)
	}
	tar, e := exec.LookPath("tar")
	if e != nil {
		t.Fatal(e)
	}
	f := &fixture{root: root, realGit: git, origin: filepath.Join(root, "origin.git")}
	f.o = Options{Checkout: filepath.Join(root, "checkout"), InstallDir: filepath.Join(root, "install"), TempDir: root, Lookup: func(string) string { return "" }, Environment: []string{"HOME=" + root, "TMPDIR=" + root, "PATH=/usr/bin:/bin", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid"}, Programs: Programs{Git: git, Tar: tar, Go: filepath.Join(root, "fake-go")}, Stderr: &f.stderr, GitTimeout: 30 * time.Second, BuildTimeout: 30 * time.Second, WaitDelay: 50 * time.Millisecond}
	file(t, f.o.Programs.Go, "#!/bin/sh\nwhile [ \"$#\" -gt 0 ]; do\n case \"$1\" in -o) shift; output=\"$1\";; -ldflags) shift; commit=\"$(printf '%s' \"$1\" | /usr/bin/sed 's/.*Commit=//')\";; esac\n shift\ndone\nprintf '#!/bin/sh\\nprintf '\\''%%s\\\\n'\\'' '\\''%s'\\''\\n' \"$commit\" > \"$output\"\n/bin/chmod 700 \"$output\"\n", 0700)
	f.git(t, root, "init", "--bare", "-b", "main", f.origin)
	f.git(t, root, "clone", "--quiet", f.origin, f.o.Checkout)
	file(t, filepath.Join(f.o.Checkout, "go.mod"), "module github.com/uuta/sushisoup\n", 0600)
	file(t, filepath.Join(f.o.Checkout, ".gitignore"), "app/state/\n", 0600)
	file(t, filepath.Join(f.o.Checkout, "content"), "old", 0600)
	f.git(t, f.o.Checkout, "add", ".")
	f.git(t, f.o.Checkout, "commit", "--quiet", "-m", "initial")
	f.git(t, f.o.Checkout, "push", "--quiet", "origin", "main")
	f.old = f.git(t, f.o.Checkout, "rev-parse", "HEAD")
	publisher := filepath.Join(root, "publisher")
	f.git(t, root, "clone", "--quiet", f.origin, publisher)
	file(t, filepath.Join(publisher, "content"), "new", 0600)
	f.git(t, publisher, "commit", "--quiet", "-am", "next")
	f.git(t, publisher, "push", "--quiet", "origin", "main")
	f.next = f.git(t, publisher, "rev-parse", "HEAD")
	file(t, filepath.Join(f.o.InstallDir, "sushisoup"), "#!/bin/sh\nprintf '%s\\n' '"+f.old+"'\n", 0700)
	return f
}
func (f *fixture) proxy(t *testing.T, body string) {
	p := filepath.Join(f.root, "fake-git")
	file(t, p, "#!/bin/sh\n"+body+"\nexec "+shellQuote(f.realGit)+" \"$@\"\n", 0700)
	f.o.Programs.Git = p
}
func (f *fixture) clean(t *testing.T) {
	t.Helper()
	for _, pattern := range []string{filepath.Join(f.root, "sushisoup-build-*"), filepath.Join(f.o.InstallDir, ".sushisoup-*")} {
		matches, _ := filepath.Glob(pattern)
		if len(matches) != 0 {
			t.Errorf("leftovers: %q", matches)
		}
	}
}
func (f *fixture) head(t *testing.T) string { return f.git(t, f.o.Checkout, "rev-parse", "HEAD") }
func (f *fixture) installed(t *testing.T) string {
	t.Helper()
	cmd := exec.Command(filepath.Join(f.o.InstallDir, "sushisoup"), "version")
	cmd.Env = f.o.Environment
	out, e := cmd.Output()
	if e != nil {
		t.Fatal(e)
	}
	return strings.TrimSpace(string(out))
}
func TestFaultsAndCleanup(t *testing.T) {
	for _, fault := range []string{"git-timeout", "git-child-pipe", "build-timeout", "missing-git", "missing-go", "malformed-rev-parse", "merge-base-error", "merge-failed", "tar-failed", "archive-failed"} {
		t.Run(fault, func(t *testing.T) {
			f := newFixture(t)
			switch fault {
			case "git-timeout":
				f.o.GitTimeout = 40 * time.Millisecond
				f.proxy(t, "if [ \"$3\" = fetch ]; then /bin/sleep 60; fi")
			case "git-child-pipe":
				f.o.GitTimeout = 40 * time.Millisecond
				f.proxy(t, "if [ \"$3\" = fetch ]; then (/bin/sleep 60) & /bin/sleep 60; fi")
			case "build-timeout":
				f.o.BuildTimeout = 40 * time.Millisecond
				file(t, f.o.Programs.Go, "#!/bin/sh\n(/bin/sleep 60) & /bin/sleep 60\n", 0700)
			case "missing-git":
				f.o.Programs.Git = filepath.Join(f.root, "missing-git")
			case "missing-go":
				f.o.Programs.Go = filepath.Join(f.root, "missing-go")
			case "malformed-rev-parse":
				f.proxy(t, "if [ \"$3\" = rev-parse ] && [ \"$4\" = HEAD ]; then printf 'only-one\\n'; exit 0; fi")
			case "merge-base-error":
				f.proxy(t, "if [ \"$3\" = merge-base ]; then printf 'merge-base broken\\n' >&2; exit 9; fi")
			case "merge-failed":
				f.proxy(t, "if [ \"$3\" = merge ]; then printf 'merge broken\\n' >&2; exit 9; fi")
			case "tar-failed":
				f.o.Programs.Tar = filepath.Join(f.root, "tar")
				file(t, f.o.Programs.Tar, "#!/bin/sh\nprintf 'tar broken\\n' >&2\nexit 8\n", 0700)
			case "archive-failed":
				f.proxy(t, "if [ \"$3\" = archive ]; then printf 'archive broken\\n' >&2; exit 8; fi")
			}
			start := time.Now()
			if Update(f.o) {
				t.Fatal("fault reported updated")
			}
			elapsed := time.Since(start)
			if strings.Contains(fault, "timeout") || fault == "git-child-pipe" {
				if !strings.Contains(f.stderr.String(), "timed out after") {
					t.Fatalf("timeout missing: %s", f.stderr.String())
				}
				if elapsed > 20*time.Second {
					t.Errorf("pipe held caller for %v", elapsed)
				}
			}
			if strings.Count(f.stderr.String(), "WARN: self-update skipped:") != 1 {
				t.Fatalf("warnings: %s", f.stderr.String())
			}
			if f.head(t) != f.old || f.installed(t) != f.old {
				t.Fatal("failure changed deployment")
			}
			f.clean(t)
		})
	}
}
func TestRenameFailureRepairsNextCycle(t *testing.T) {
	f := newFixture(t)
	installed := filepath.Join(f.o.InstallDir, "sushisoup")
	os.Remove(installed)
	os.Mkdir(installed, 0700)
	if Update(f.o) || f.head(t) != f.next || !strings.Contains(f.stderr.String(), "WARN: self-update skipped: unexpected error:") {
		t.Fatalf("rename failure: %s", f.stderr.String())
	}
	f.clean(t)
	os.Remove(installed)
	f.stderr.Reset()
	if Update(f.o) {
		t.Fatal("repair must not claim another fast-forward")
	}
	if f.installed(t) != f.next || !strings.Contains(f.stderr.String(), "already at origin/main") {
		t.Fatalf("repair: %s", f.stderr.String())
	}
	f.clean(t)
}
func TestBuildMarkerDeliveryAndRetry(t *testing.T) {
	for _, delivery := range []string{"success", "failure", "unset", "blank"} {
		t.Run(delivery, func(t *testing.T) {
			f := newFixture(t)
			file(t, f.o.Programs.Go, "#!/bin/sh\nprintf 'scripted build failure\\n' >&2\nexit 1\n", 0700)
			calls := 0
			f.o.Lookup = func(key string) string {
				if key != "SUSHISOUP_SLACK_WEBHOOK_URL" {
					t.Fatal(key)
				}
				if delivery == "unset" {
					return ""
				}
				if delivery == "blank" {
					return "  "
				}
				return "http://unused.invalid"
			}
			f.o.Post = func(url, text string) *slack.DeliveryError {
				calls++
				if url != "http://unused.invalid" || !strings.Contains(text, "Go build failed for "+f.next+": scripted build failure") {
					t.Errorf("post differs")
				}
				if delivery == "failure" {
					return &slack.DeliveryError{}
				}
				return nil
			}
			Update(f.o)
			Update(f.o)
			want := 1
			if delivery == "failure" {
				want = 2
			}
			if delivery == "unset" || delivery == "blank" {
				want = 0
			}
			if calls != want {
				t.Errorf("post count=%d want=%d", calls, want)
			}
			_, e := os.Stat(filepath.Join(f.o.Checkout, "app/state/self-update-build-failures", f.next))
			if (e == nil) == (delivery == "failure") {
				t.Errorf("marker: %v", e)
			}
			if strings.Count(f.stderr.String(), "Go build failed for") != 2 {
				t.Error("marker suppressed retry")
			}
			f.clean(t)
		})
	}
}
func TestEveryTimedProgramReturnsWithChildPipe(t *testing.T) {
	for _, program := range []string{"git", "archive", "tar", "go", "version"} {
		t.Run(program, func(t *testing.T) {
			root := t.TempDir()
			tool := filepath.Join(root, "tool")
			file(t, tool, "#!/bin/sh\n(/bin/sleep 60) & /bin/sleep 60\n", 0700)
			o := Options{Environment: []string{"HOME=" + root, "PATH=/usr/bin:/bin"}, WaitDelay: 40 * time.Millisecond}
			start := time.Now()
			r := o.run(tool, []string{program}, root, nil, 40*time.Millisecond, "")
			elapsed := time.Since(start)
			if r.Code != 124 || elapsed > 20*time.Second || !strings.Contains(r.Err, "timed out after") {
				t.Fatalf("%s: %+v elapsed=%v", program, r, elapsed)
			}
		})
	}
}

func TestExitedProgramWithChildPipeKeepsExitStatus(t *testing.T) {
	for _, code := range []string{"0", "3"} {
		t.Run(code, func(t *testing.T) {
			root := t.TempDir()
			tool := filepath.Join(root, "tool")
			file(t, tool, "#!/bin/sh\nprintf ok\n(/bin/sleep 60) &\nexit "+code+"\n", 0700)
			o := Options{Environment: []string{"HOME=" + root, "PATH=/usr/bin:/bin"}, WaitDelay: 40 * time.Millisecond}
			start := time.Now()
			r := o.run(tool, nil, root, nil, 30*time.Second, "")
			if fmt.Sprint(r.Code) != code || r.Out != "ok" || strings.Contains(r.Err, "could not run") || time.Since(start) > 20*time.Second {
				t.Fatalf("exit=%s result=%+v elapsed=%v", code, r, time.Since(start))
			}
		})
	}
}

func TestUnusableTempDirFallsBackWithoutBuildFailure(t *testing.T) {
	for _, candidate := range []string{"missing", "file"} {
		t.Run(candidate, func(t *testing.T) {
			f := newFixture(t)
			f.o.TempDir = filepath.Join(f.root, candidate)
			if candidate == "file" {
				file(t, f.o.TempDir, "not a directory", 0600)
			}
			f.o.Lookup = func(key string) string {
				if key == "TEMP" {
					return f.root
				}
				return ""
			}
			if !Update(f.o) || f.installed(t) != f.next || strings.Contains(f.stderr.String(), "WARN:") {
				t.Fatalf("fallback failed: %s", f.stderr.String())
			}
			f.clean(t)
		})
	}
}

func TestBuildPanicCleansBinary(t *testing.T) {
	f := newFixture(t)
	f.o.TempDir = filepath.Join(f.root, "missing")
	f.o.Lookup = func(string) string { panic("temp lookup failed") }
	if Update(f.o) || !strings.Contains(f.stderr.String(), "unexpected error:") || f.head(t) != f.old || f.installed(t) != f.old {
		t.Fatalf("panic changed deployment or escaped: %s", f.stderr.String())
	}
	f.clean(t)
}

func TestLauncherUpdate(t *testing.T) {
	for _, name := range []string{"launcher-already-current", "launcher-update-missing-binary", "launcher-update-stale-binary", "launcher-update-ahead", "launcher-update-ignored-runtime", "launcher-update-dirty", "launcher-update-untracked", "launcher-update-other-branch", "launcher-update-not-work-tree", "launcher-update-unreachable", "launcher-update-diverged", "launcher-dry-ahead", "launcher-dry-stale-binary"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			wantHead, wantVersion := f.old, f.old
			updated := false
			warning := ""
			switch name {
			case "launcher-already-current", "launcher-update-missing-binary", "launcher-update-stale-binary", "launcher-dry-stale-binary":
				f.git(t, f.root, "--git-dir", f.origin, "update-ref", "refs/heads/main", f.old)
				if name == "launcher-update-missing-binary" {
					os.Remove(filepath.Join(f.o.InstallDir, "sushisoup"))
				}
				if strings.Contains(name, "stale") {
					file(t, filepath.Join(f.o.InstallDir, "sushisoup"), "#!/bin/sh\nprintf stale\n", 0700)
				}
			case "launcher-update-ahead":
				updated = true
				wantHead = f.next
				wantVersion = f.next
			case "launcher-update-ignored-runtime":
				file(t, filepath.Join(f.o.Checkout, ".git/info/exclude"), "app/config/repositories.yml\n", 0600)
				file(t, filepath.Join(f.o.Checkout, "app/config/repositories.yml"), "ignored configuration", 0600)
				file(t, filepath.Join(f.o.Checkout, "app/state/runtime"), "ignored state", 0600)
				updated = true
				wantHead = f.next
				wantVersion = f.next
			case "launcher-update-dirty":
				file(t, filepath.Join(f.o.Checkout, "content"), "dirty", 0600)
				warning = "not clean"
			case "launcher-update-untracked":
				file(t, filepath.Join(f.o.Checkout, "untracked"), "keep", 0600)
				warning = "not clean"
			case "launcher-update-other-branch":
				f.git(t, f.o.Checkout, "checkout", "-b", "another")
				warning = "not 'main'"
			case "launcher-update-not-work-tree":
				os.Rename(filepath.Join(f.o.Checkout, ".git"), filepath.Join(f.root, "saved-git"))
				warning = "not a usable git work tree"
			case "launcher-update-unreachable":
				f.git(t, f.o.Checkout, "remote", "set-url", "origin", filepath.Join(f.root, "absent"))
				warning = "git fetch origin main failed"
			case "launcher-update-diverged":
				file(t, filepath.Join(f.o.Checkout, "local"), "keep", 0600)
				f.git(t, f.o.Checkout, "add", "local")
				f.git(t, f.o.Checkout, "commit", "-qm", "local")
				wantHead = f.head(t)
				warning = "diverged or ahead"
			case "launcher-dry-ahead":
				updated = true
			}
			f.o.DryRun = strings.HasPrefix(name, "launcher-dry-")
			if name == "launcher-dry-stale-binary" {
				wantVersion = "stale"
			}
			if got := Update(f.o); got != updated {
				t.Fatalf("updated=%t want %t: %s", got, updated, f.stderr.String())
			}
			if warning != "" && !strings.Contains(f.stderr.String(), warning) {
				t.Fatalf("missing %q: %s", warning, f.stderr.String())
			}
			if name != "launcher-update-not-work-tree" && f.head(t) != wantHead {
				t.Fatal("HEAD changed unexpectedly")
			}
			if f.installed(t) != wantVersion {
				t.Fatal("installed version differs")
			}
			if f.o.DryRun && !strings.Contains(f.stderr.String(), "DRY: self-update would build") {
				t.Fatal(f.stderr.String())
			}
			if name == "launcher-update-ignored-runtime" {
				for path, want := range map[string]string{"app/config/repositories.yml": "ignored configuration", "app/state/runtime": "ignored state"} {
					b, e := os.ReadFile(filepath.Join(f.o.Checkout, path))
					if e != nil || string(b) != want {
						t.Fatalf("runtime file changed: %s %v", path, e)
					}
				}
			}
			f.clean(t)
		})
	}
}
func TestLauncherBuildRepairCurrent(t *testing.T) {
	f := newFixture(t)
	f.git(t, f.root, "--git-dir", f.origin, "update-ref", "refs/heads/main", f.old)
	file(t, filepath.Join(f.o.InstallDir, "sushisoup"), "#!/bin/sh\nprintf stale\n", 0700)
	original, err := os.ReadFile(f.o.Programs.Go)
	if err != nil {
		t.Fatal(err)
	}
	file(t, f.o.Programs.Go, "#!/bin/sh\nprintf 'scripted build failure\\n' >&2\nexit 1\n", 0700)
	for i := 0; i < 2; i++ {
		if Update(f.o) || f.head(t) != f.old || f.installed(t) != "stale" {
			t.Fatal("failed repair changed deployment")
		}
	}
	if strings.Count(f.stderr.String(), "Go build failed for "+f.old) != 2 {
		t.Fatal("marker suppressed build retry")
	}
	if _, e := os.Stat(filepath.Join(f.o.Checkout, "app/state/self-update-build-failures", f.old)); e != nil {
		t.Fatal(e)
	}
	file(t, f.o.Programs.Go, string(original), 0700)
	if Update(f.o) || f.head(t) != f.old || f.installed(t) != f.old {
		t.Fatal("current binary repair failed")
	}
	f.clean(t)
}
