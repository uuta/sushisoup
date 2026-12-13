package worktree

import (
	"bytes"
	"context"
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
	return PrepareContext(context.Background(), repo, number, dry, w, environment)
}

func PrepareContext(ctx context.Context, repo config.Repository, number int, dry bool, w io.Writer, environment []string) (string, error) {
	main, wt, branch := repo.MainCheckout(), repo.Worktree(number), fmt.Sprintf("feat/%d", number)
	ref := fmt.Sprintf("%s#%d", repo.FullName, number)
	if dry {
		fmt.Fprintf(w, "DRY: would prepare worktree %s on branch %s for %s (fetch origin %s into %s; cut %s from origin/%s if absent, else reuse existing work without reset)\n", wt, branch, ref, repo.DefaultBranch, main, branch, repo.DefaultBranch)
		return wt, nil
	}
	git := func(dir string, args ...string) gh.Result { return RunGitContext(ctx, environment, dir, args...) }
	listed := git(main, "worktree", "list", "--porcelain")
	if listed.Code != 0 {
		return "", fmt.Errorf("git worktree list failed in %s: %s", main, strings.TrimSpace(listed.Err))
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
				return "", e
			}
			path = ""
		}
	}
	if e := save(); e != nil {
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
	fetched := git(main, "fetch", "origin", repo.DefaultBranch)
	if fetched.Code != 0 {
		return "", fmt.Errorf("git fetch origin %s failed in %s: %s", repo.DefaultBranch, main, strings.TrimSpace(fetched.Err))
	}
	if e := add([]string{"worktree", "add", "-b", branch, wt, "origin/" + repo.DefaultBranch}, "creating "+branch+" from origin/"+repo.DefaultBranch); e != nil {
		return "", e
	}
	fmt.Fprintf(w, "OK: created worktree %s on %s from origin/%s for %s\n", wt, branch, repo.DefaultBranch, ref)
	return wt, nil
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
