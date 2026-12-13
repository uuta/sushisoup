// Package selfupdate builds an immutable archive before fast-forwarding, then
// installs by rename. All dependencies are explicit to keep tests off live state.
package selfupdate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/pytemp"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/slack"
)

type Programs struct{ Git, Tar, Go string }
type Options struct {
	Context                       context.Context
	Checkout, InstallDir, TempDir string
	DryRun                        bool
	Lookup                        func(string) string
	Environment                   []string
	Post                          func(url, text string) *slack.DeliveryError
	Programs                      Programs
	Stderr                        io.Writer
	// Zero selects production bounds; tests use short, isolated fault injections.
	GitTimeout, BuildTimeout, WaitDelay time.Duration
}
type result struct {
	Out, Err string
	Code     int
}

func (o Options) run(program string, args []string, dir string, input []byte, timeout time.Duration, extra string) result {
	parent := o.Context
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := runtimeenv.Command(ctx, o.Environment, program, args...)
	cmd.Dir = dir
	cmd.Env = append([]string{}, o.Environment...)
	if extra != "" {
		key, _, _ := strings.Cut(extra, "=")
		for i := len(cmd.Env) - 1; i >= 0; i-- {
			if strings.HasPrefix(cmd.Env[i], key+"=") {
				cmd.Env = append(cmd.Env[:i], cmd.Env[i+1:]...)
			}
		}
		cmd.Env = append(cmd.Env, extra)
	}
	cmd.WaitDelay = o.WaitDelay
	cmd.Stdin = bytes.NewReader(input)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	e := cmd.Run()
	r := result{Out: out.String(), Err: stderr.String()}
	if e != nil {
		r.Code = 1
		if ctx.Err() != nil {
			r.Code = 124
			r.Out = ""
			r.Err = fmt.Sprintf("timed out after %gs: %s %s", timeout.Seconds(), program, strings.Join(args, " "))
		} else if errors.Is(e, exec.ErrWaitDelay) && cmd.ProcessState != nil {
			r.Code = cmd.ProcessState.ExitCode()
		} else if exit, ok := e.(*exec.ExitError); ok {
			r.Code = exit.ExitCode()
		} else {
			r.Code = 127
			r.Err = fmt.Sprintf("could not run %s: %v", program, e)
		}
	}
	return r
}
func (o Options) git(args ...string) result {
	return o.run(o.Programs.Git, append([]string{"-C", o.Checkout}, args...), "", nil, o.GitTimeout, "GIT_TERMINAL_PROMPT=0")
}
func (o Options) warn(reason string) bool {
	fmt.Fprintln(o.Stderr, "WARN: self-update skipped: "+reason)
	return false
}

func Update(o Options) (updated bool) {
	if o.Stderr == nil {
		o.Stderr = io.Discard
	}
	defer func() {
		if e := recover(); e != nil {
			o.warn(fmt.Sprintf("unexpected error: %T: %v", e, e))
			updated = false
		}
	}()
	if o.GitTimeout == 0 {
		o.GitTimeout = 60 * time.Second
	}
	if o.BuildTimeout == 0 {
		o.BuildTimeout = 180 * time.Second
	}
	if o.WaitDelay == 0 {
		o.WaitDelay = 2 * time.Second
	}
	if o.Programs.Git == "" {
		o.Programs.Git = "git"
	}
	if o.Programs.Tar == "" {
		o.Programs.Tar = "tar"
	}
	if o.Programs.Go == "" {
		o.Programs.Go = "go"
	}
	r := o.git("rev-parse", "--is-inside-work-tree")
	if r.Code != 0 || strings.TrimSpace(r.Out) != "true" {
		detail := strings.TrimSpace(r.Err)
		if detail != "" {
			detail = " (" + detail + ")"
		}
		return o.warn(o.Checkout + " is not a usable git work tree" + detail)
	}
	r = o.git("status", "--porcelain")
	if r.Code != 0 {
		return o.warn(fmt.Sprintf("git status failed in %s: %s", o.Checkout, strings.TrimSpace(r.Err)))
	}
	if strings.TrimSpace(r.Out) != "" {
		return o.warn(fmt.Sprintf("working tree %s is not clean; refusing to touch it", o.Checkout))
	}
	r = o.git("rev-parse", "--abbrev-ref", "HEAD")
	if r.Code != 0 {
		return o.warn(fmt.Sprintf("could not resolve HEAD in %s: %s", o.Checkout, strings.TrimSpace(r.Err)))
	}
	branch := strings.TrimSpace(r.Out)
	if branch != "main" {
		return o.warn(fmt.Sprintf("%s is on '%s', not 'main'", o.Checkout, branch))
	}
	r = o.git("fetch", "origin", "main")
	if r.Code != 0 {
		return o.warn(fmt.Sprintf("git fetch origin main failed in %s: %s", o.Checkout, strings.TrimSpace(r.Err)))
	}
	const remote = "refs/remotes/origin/main"
	r = o.git("rev-parse", "HEAD", remote)
	if r.Code != 0 {
		return o.warn(fmt.Sprintf("could not resolve HEAD and %s in %s: %s", remote, o.Checkout, strings.TrimSpace(r.Err)))
	}
	hashes := strings.Fields(r.Out)
	if len(hashes) != 2 {
		return o.warn(fmt.Sprintf("unexpected rev-parse output resolving HEAD and %s in %s: %s", remote, o.Checkout, pythonRepr(strings.TrimSpace(r.Out))))
	}
	old, next := hashes[0], hashes[1]
	if old == next {
		fmt.Fprintf(o.Stderr, "self-update: %s already at origin/main (%s)\n", o.Checkout, old[:min(12, len(old))])
		installed := o.run(filepath.Join(o.InstallDir, "sushisoup"), []string{"version"}, "", nil, o.GitTimeout, "")
		if installed.Code == 0 && strings.TrimSpace(installed.Out) == old {
			return false
		}
		if o.DryRun {
			fmt.Fprintf(o.Stderr, "DRY: self-update would build sushisoup %s\n", old)
			return false
		}
		binary := o.buildOrWarn(old)
		if binary != "" {
			defer os.Remove(binary)
			if e := os.Rename(binary, filepath.Join(o.InstallDir, "sushisoup")); e != nil {
				o.warn("unexpected error: " + e.Error())
			}
		}
		return false
	}
	r = o.git("merge-base", "--is-ancestor", "HEAD", remote)
	if r.Code == 1 {
		return o.warn(fmt.Sprintf("local main in %s has commits not on origin/main (diverged or ahead); refusing to reset or rebase", o.Checkout))
	}
	if r.Code != 0 {
		return o.warn(fmt.Sprintf("git merge-base --is-ancestor failed in %s (rc %d): %s", o.Checkout, r.Code, strings.TrimSpace(r.Err)))
	}
	if o.DryRun {
		fmt.Fprintf(o.Stderr, "DRY: self-update would fast-forward %s %s -> %s\nDRY: self-update would build sushisoup %s\n", o.Checkout, old, next, next)
		return true
	}
	binary := o.buildOrWarn(next)
	if binary == "" {
		return false
	}
	defer os.Remove(binary)
	r = o.git("merge", "--ff-only", next)
	if r.Code != 0 {
		detail := r.Err
		if detail == "" {
			detail = r.Out
		}
		return o.warn(fmt.Sprintf("git merge --ff-only failed in %s: %s", o.Checkout, strings.TrimSpace(detail)))
	}
	if e := os.Rename(binary, filepath.Join(o.InstallDir, "sushisoup")); e != nil {
		return o.warn("unexpected error: " + e.Error())
	}
	fmt.Fprintf(o.Stderr, "OK: self-update fast-forwarded %s %s -> %s; the new code takes effect on the next invocation (this cycle keeps running the already-imported modules)\n", o.Checkout, old, next)
	return true
}
func (o Options) build(sha string) (binary string, err error) {
	if e := os.MkdirAll(o.InstallDir, 0755); e != nil {
		return "", e
	}
	fd, e := os.CreateTemp(o.InstallDir, ".sushisoup-")
	if e != nil {
		return "", e
	}
	binary = fd.Name()
	fd.Close()
	succeeded := false
	defer func() {
		if !succeeded {
			os.Remove(binary)
			binary = ""
		}
	}()
	source, e := o.sourceDir()
	if e != nil {
		return binary, e
	}
	defer os.RemoveAll(source)
	archive := o.run(o.Programs.Git, []string{"-C", o.Checkout, "archive", sha}, "", nil, o.GitTimeout, "")
	if archive.Code != 0 {
		return binary, fmt.Errorf("%s", strings.TrimSpace(archive.Err))
	}
	untar := o.run(o.Programs.Tar, []string{"-x", "-C", source}, "", []byte(archive.Out), o.GitTimeout, "")
	if untar.Code != 0 {
		return binary, fmt.Errorf("%s", strings.TrimSpace(untar.Err))
	}
	build := o.run(o.Programs.Go, []string{"build", "-trimpath", "-ldflags", "-X github.com/uuta/sushisoup/internal/version.Commit=" + sha, "-o", binary, "./cmd/sushisoup"}, source, nil, o.BuildTimeout, "GOTOOLCHAIN=local")
	if build.Code != 0 {
		detail := strings.TrimSpace(build.Err)
		if detail == "" {
			detail = fmt.Sprintf("build exited %d", build.Code)
		}
		return binary, fmt.Errorf("%s", detail)
	}
	succeeded = true
	return binary, nil
}

// Like tempfile.gettempdir, skip unusable candidates instead of treating an
// invalid TMPDIR as a build failure. Creating the directory proves usability.
func (o Options) sourceDir() (string, error) {
	return pytemp.New(o.TempDir, o.Lookup, o.Checkout, "sushisoup-build-")
}
func (o Options) buildOrWarn(sha string) string {
	binary, e := o.build(sha)
	if e == nil {
		return binary
	}
	detail := strings.TrimSpace(e.Error())
	first, _, _ := strings.Cut(detail, "\n")
	message := "Go build failed for " + sha + ": " + first
	o.warn(message)
	// A failed delivery leaves no marker; builds retry even with a marker.
	func() {
		defer func() { recover() }()
		marker := filepath.Join(o.Checkout, "app/state/self-update-build-failures", sha)
		if _, e := os.Stat(marker); e == nil {
			return
		}
		webhook := ""
		if o.Lookup != nil {
			webhook = strings.TrimSpace(o.Lookup("SUSHISOUP_SLACK_WEBHOOK_URL"))
		}
		if webhook != "" {
			if o.Post == nil {
				return
			}
			if failure := o.Post(webhook, "self-update skipped: "+message+"\nManual recovery: fix forward, or have the Supervisor run git -C ~/sushisoup/main merge --ff-only origin/main; then build and rename the sushisoup binary by hand (see docs/sushisoup.md)."); failure != nil {
				return
			}
		}
		if os.MkdirAll(filepath.Dir(marker), 0755) != nil {
			return
		}
		file, e := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY, 0644)
		if e == nil {
			file.Close()
		}
	}()
	return ""
}

func pythonRepr(s string) string {
	quote := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, "\"") {
		quote = "\""
	}
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "\n", "\\n")
	s = strings.ReplaceAll(s, "\r", "\\r")
	s = strings.ReplaceAll(s, "\t", "\\t")
	s = strings.ReplaceAll(s, quote, "\\"+quote)
	return quote + s + quote
}
