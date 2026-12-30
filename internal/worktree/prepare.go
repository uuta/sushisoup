package worktree

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func Prepare(repo config.Repository, number int, dry bool, w io.Writer, environment []string) (string, error) {
	return PrepareContext(context.Background(), repo, number, repo.DefaultBranch, true, dry, w, environment)
}

type gitCommand func(string, ...string) gh.Result

func registeredWorktrees(git gitCommand, main string) (map[string]string, error) {
	listed := git(main, "worktree", "list", "--porcelain")
	if listed.Code != 0 {
		return nil, fmt.Errorf("git worktree list failed in %s: %s", main, strings.TrimSpace(listed.Err))
	}
	registered := map[string]string{}
	path, registeredBranch := "", ""
	save := func() error {
		if path != "" {
			resolved, e := pathutil.RealPath(path)
			if e != nil {
				return e
			}
			registered[resolved] = registeredBranch
		}
		return nil
	}
	for _, line := range strings.Split(listed.Out, "\n") {
		if strings.HasPrefix(line, "worktree ") {
			path = strings.TrimPrefix(line, "worktree ")
			registeredBranch = ""
		} else if strings.HasPrefix(line, "branch ") {
			registeredBranch = strings.TrimPrefix(line, "branch ")
		} else if line == "" {
			if e := save(); e != nil {
				return nil, e
			}
			path = ""
		}
	}
	if e := save(); e != nil {
		return nil, e
	}
	return registered, nil
}

// OriginBranch checks the advertised branch ref, including branches not fetched
// into the managed clone.
func OriginBranch(ctx context.Context, environment []string, main, branch string) (bool, error) {
	ref := "refs/heads/" + branch
	result := RunGitContext(ctx, environment, main, "ls-remote", "--exit-code", "--heads", "--", "origin", ref)
	if result.Code == 2 && result.Out == "" {
		return false, nil
	}
	if result.Code == 0 && result.Out != "" {
		found := false
		for line := range strings.SplitSeq(strings.TrimSuffix(result.Out, "\n"), "\n") {
			sha, gotRef, ok := strings.Cut(line, "\t")
			_, err := hex.DecodeString(sha)
			if !ok || (len(sha) != 40 && len(sha) != 64) || err != nil || !strings.HasPrefix(gotRef, "refs/") ||
				RunGitContext(ctx, environment, main, "check-ref-format", gotRef).Code != 0 {
				return false, fmt.Errorf("could not confirm origin branch %q: malformed git ls-remote response", branch)
			}
			found = found || gotRef == ref
		}
		return found, nil
	}
	return false, fmt.Errorf("could not confirm origin branch %q (git ls-remote exit %d): %s", branch, result.Code, strings.TrimSpace(result.Err))
}

// UnusedFeature reports the kind of existing work and any local path separately.
func UnusedFeature(ctx context.Context, repo config.Repository, number int, environment []string) (kind, path string, err error) {
	main, wt, branch := repo.MainCheckout(), repo.Worktree(number), fmt.Sprintf("feat/%d", number)
	return unusedFeature(ctx, main, wt, branch, environment)
}

func unusedFeature(ctx context.Context, main, wt, branch string, environment []string) (kind, path string, err error) {
	git := func(dir string, args ...string) gh.Result { return RunGitContext(ctx, environment, dir, args...) }
	registered, err := registeredWorktrees(git, main)
	if err != nil {
		return "", "", err
	}
	expected, err := pathutil.RealPath(wt)
	if err != nil {
		return "", "", err
	}
	for path, ref := range registered {
		if path == expected || ref == "refs/heads/"+branch {
			return "a registered worktree", path, nil
		}
	}
	if _, err := os.Lstat(wt); err == nil {
		return "an occupied worktree path", wt, nil
	} else if !os.IsNotExist(err) {
		return "", "", err
	}
	for _, existing := range []struct{ ref, kind string }{
		{"refs/heads/" + branch, "a local branch"},
		{"refs/remotes/origin/" + branch, "a cached tracking ref"},
	} {
		result := git(main, "show-ref", "--verify", "--quiet", existing.ref)
		switch result.Code {
		case 0:
			return existing.kind, "", nil
		case 1:
		default:
			return "", "", fmt.Errorf("could not check %s: %s", existing.ref, strings.TrimSpace(result.Err))
		}
	}
	exists, err := OriginBranch(ctx, environment, main, branch)
	if exists {
		return "a remote branch", "", nil
	}
	return "", "", err
}

func PrepareContext(ctx context.Context, repo config.Repository, number int, base string, reuse, dry bool, w io.Writer, environment []string) (string, error) {
	return prepareContext(ctx, repo, number, repo.Worktree(number), fmt.Sprintf("feat/%d", number), base, reuse, dry, w, environment)
}

// PrepareRecordedContext uses the workspace coordinates of a durable run.
func PrepareRecordedContext(ctx context.Context, repo config.Repository, number int, basename, branch, base string, reuse, dry bool, w io.Writer, environment []string) (string, error) {
	if basename == "" || basename == "." || basename == ".." || filepath.Base(basename) != basename {
		return "", fmt.Errorf("invalid recorded worktree basename %q", basename)
	}
	root, _ := filepath.Split(repo.Worktree(number))
	return prepareContext(ctx, repo, number, root+basename, branch, base, reuse, dry, w, environment)
}

func prepareContext(ctx context.Context, repo config.Repository, number int, wt, branch, base string, reuse, dry bool, w io.Writer, environment []string) (string, error) {
	main := repo.MainCheckout()
	ref := fmt.Sprintf("%s#%d", repo.FullName, number)
	if dry {
		fmt.Fprintf(w, "DRY: would prepare worktree %s on branch %s for %s (base origin/%s)\n", wt, branch, ref, base)
		return wt, nil
	}
	git := func(dir string, args ...string) gh.Result { return RunGitContext(ctx, environment, dir, args...) }
	add := func(args []string, action string) error {
		if e := os.MkdirAll(filepath.Dir(wt), 0755); e != nil {
			return e
		}
		r := git(main, args...)
		if r.Code != 0 {
			detail := r.Err
			if detail == "" {
				detail = r.Out
			}
			return fmt.Errorf("%s failed (git %s): %s", action, strings.Join(args, " "), strings.TrimSpace(detail))
		}
		return nil
	}
	if reuse {
		attached, err := reuseWorktree(git, add, main, wt, branch, ref, w)
		if err != nil || attached != "" {
			return attached, err
		}
	}
	tracking := "refs/remotes/origin/" + base
	baseRef := "refs/heads/" + base
	refspec := "+" + baseRef + ":" + tracking
	fetched := git(main, "fetch", "origin", refspec)
	if fetched.Code != 0 {
		return "", fmt.Errorf("git fetch origin %s failed in %s: %s", refspec, main, strings.TrimSpace(fetched.Err))
	}
	if !reuse {
		// A worktree add can attach an existing empty directory. Check for late
		// arrivals before adding, and use -b to refuse a racing branch creation.
		kind, path, err := unusedFeature(ctx, main, wt, branch, environment)
		if err != nil {
			return "", err
		}
		if kind != "" {
			if path != "" {
				kind += " at " + path
			}
			return "", fmt.Errorf("cannot create %s from origin/%s: %s appeared during fetch; relocate existing work and resume", branch, base, kind)
		}
	}
	if e := add([]string{"worktree", "add", "-b", branch, wt, tracking}, "creating "+branch+" from origin/"+base); e != nil {
		return "", e
	}
	fmt.Fprintf(w, "OK: created worktree %s on %s from origin/%s for %s\n", wt, branch, base, ref)
	return wt, nil
}

func reuseWorktree(git gitCommand, add func([]string, string) error, main, wt, branch, ref string, w io.Writer) (string, error) {
	registered, e := registeredWorktrees(git, main)
	if e != nil {
		return "", e
	}
	expected, e := pathutil.RealPath(wt)
	if e != nil {
		return "", e
	}
	if current, ok := registered[expected]; ok {
		if current == "refs/heads/"+branch {
			fmt.Fprintf(w, "OK: reusing existing worktree %s on %s for %s\n", wt, branch, ref)
			return wt, nil
		}
		if current == "" {
			current = "a detached HEAD"
		}
		return "", fmt.Errorf("worktree %s is registered on %s, not %s; refusing to reset or switch it. Resolve it manually and re-run.", wt, current, branch)
	}
	if _, e := os.Stat(wt); e == nil {
		return "", fmt.Errorf("path %s already exists but is not a git worktree registered for %s; refusing to overwrite. Remove or relocate it and re-run.", wt, branch)
	}
	if git(main, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).Code == 0 {
		if e := add([]string{"worktree", "add", wt, branch}, "attaching existing local branch "+branch); e != nil {
			return "", e
		}
		fmt.Fprintf(w, "OK: attached worktree %s to existing branch %s for %s\n", wt, branch, ref)
		return wt, nil
	}
	if git(main, "show-ref", "--verify", "--quiet", "refs/remotes/origin/"+branch).Code == 0 {
		if e := add([]string{"worktree", "add", "--track", "-b", branch, wt, "origin/" + branch}, "attaching remote branch origin/"+branch); e != nil {
			return "", e
		}
		fmt.Fprintf(w, "OK: attached worktree %s tracking origin/%s for %s\n", wt, branch, ref)
		return wt, nil
	}
	return "", nil
}

// RunGit preserves the launcher and worktree commands' unbounded execution.
func RunGit(environment []string, dir string, args ...string) gh.Result {
	return RunGitContext(context.Background(), environment, dir, args...)
}

func RunGitContext(ctx context.Context, environment []string, dir string, args ...string) gh.Result {
	cmd := runtimeenv.Command(ctx, environment, "git", append([]string{"-C", dir}, args...)...)
	if ctx.Done() != nil {
		cmd.WaitDelay = time.Second
	}
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	e := cmd.Run()
	r := gh.Result{Out: out.String(), Err: stderr.String()}
	if e != nil {
		r.Code = 1
		if exit, ok := e.(*exec.ExitError); ok {
			r.Code = exit.ExitCode()
		} else {
			r.Code = 127
			r.Err = e.Error()
		}
	}
	return r
}
