package worktree

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func Prepare(repo config.Repository, number int, dry bool, w io.Writer, environment []string) (string, error) {
	prepared, err := PrepareContext(context.Background(), repo, number, repo.DefaultBranch, false, dry, w, environment)
	return prepared.Path, err
}

type Preparation struct {
	Path, BaseSHA string
}

func PrepareContext(ctx context.Context, repo config.Repository, number int, parent string, createOnly, dry bool, w io.Writer, environment []string) (Preparation, error) {
	main, wt, branch := repo.MainCheckout(), repo.Worktree(number), fmt.Sprintf("feat/%d", number)
	ref := fmt.Sprintf("%s#%d", repo.FullName, number)
	if dry && createOnly {
		fmt.Fprintf(w, "DRY: would create worktree %s on %s for %s from origin/%s\n", wt, branch, ref, parent)
		return Preparation{Path: wt}, nil
	}
	if dry {
		fmt.Fprintf(w, "DRY: would prepare worktree %s on branch %s for %s (fetch origin %s into %s; cut %s from origin/%s if absent, else reuse existing work without reset)\n", wt, branch, ref, parent, main, branch, parent)
		return Preparation{Path: wt}, nil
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
	if createOnly {
		leftover, err := LocalLeftover(ctx, repo, number, environment)
		if err != nil {
			return Preparation{}, err
		}
		if leftover != "" {
			return Preparation{}, fmt.Errorf("feature work appeared after the claim: %s", leftover)
		}
	} else {
		current, registered, e := registeredWorktree(ctx, environment, main, wt)
		if e != nil {
			return Preparation{}, e
		}
		if registered {
			if current == "refs/heads/"+branch {
				fmt.Fprintf(w, "OK: reusing existing worktree %s on %s for %s\n", wt, branch, ref)
				return Preparation{Path: wt}, nil
			}
			if current == "" {
				current = "a detached HEAD"
			}
			return Preparation{}, fmt.Errorf("worktree %s is registered on %s, not %s; refusing to reset or switch it. Resolve it manually and re-run.", wt, current, branch)
		}
		if _, e := os.Stat(wt); e == nil {
			return Preparation{}, fmt.Errorf("path %s already exists but is not a git worktree registered for %s; refusing to overwrite. Remove or relocate it and re-run.", wt, branch)
		}
		if git(main, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).Code == 0 {
			if e := add([]string{"worktree", "add", wt, branch}, "attaching existing local branch "+branch); e != nil {
				return Preparation{}, e
			}
			fmt.Fprintf(w, "OK: attached worktree %s to existing branch %s for %s\n", wt, branch, ref)
			return Preparation{Path: wt}, nil
		}
		if git(main, "show-ref", "--verify", "--quiet", "refs/remotes/origin/"+branch).Code == 0 {
			if e := add([]string{"worktree", "add", "--track", "-b", branch, wt, "origin/" + branch}, "attaching remote branch origin/"+branch); e != nil {
				return Preparation{}, e
			}
			fmt.Fprintf(w, "OK: attached worktree %s tracking origin/%s for %s\n", wt, branch, ref)
			return Preparation{Path: wt}, nil
		}
	}
	trackingRef := "refs/remotes/origin/" + parent
	fetchArgs := []string{"fetch"}
	if parent != repo.DefaultBranch {
		refs := git(main, "for-each-ref", "--format=%(refname)%09%(symref)", "refs/remotes/origin")
		if refs.Code != 0 || refs.Err != "" {
			return Preparation{}, fmt.Errorf("could not check the base tracking namespace: %s", strings.TrimSpace(refs.Err))
		}
		if gittext.TrackingRefConflict(trackingRef, refs.Out) {
			// Hold the fetched objects until worktree add pins the commit.
			// Skip origin's ref mappings so the existing cache stays intact.
			trackingRef = "refs/sushisoup-fetch/" + rand.Text()
			defer func() {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				result := RunGitContext(cleanupCtx, environment, main, "update-ref", "-d", trackingRef)
				if result.Code != 0 {
					fmt.Fprintf(w, "WARN: could not remove temporary fetch ref %s for %s\n", trackingRef, ref)
				}
			}()
			fetchArgs = append(fetchArgs, "--refmap=", "--no-write-fetch-head", "--no-tags")
		}
	}
	fetched := git(main, append(fetchArgs, "origin", "+refs/heads/"+parent+":"+trackingRef)...)
	if fetched.Code != 0 {
		return Preparation{}, fmt.Errorf("git fetch origin %s failed in %s: %s", parent, main, strings.TrimSpace(fetched.Err))
	}
	prepared := Preparation{Path: wt}
	start := trackingRef
	if createOnly {
		tip := git(main, "rev-parse", "--verify", trackingRef+"^{commit}")
		if tip.Code != 0 {
			return Preparation{}, fmt.Errorf("could not resolve fetched base %s: %s", parent, strings.TrimSpace(tip.Err))
		}
		start = strings.TrimSpace(tip.Out)
		prepared.BaseSHA = start
	}
	if e := add([]string{"worktree", "add", "-b", branch, wt, start}, "creating "+branch+" from origin/"+parent); e != nil {
		return Preparation{}, e
	}
	fmt.Fprintf(w, "OK: created worktree %s on %s from origin/%s for %s\n", wt, branch, parent, ref)
	return prepared, nil
}

func registeredWorktree(ctx context.Context, environment []string, main, wt string) (string, bool, error) {
	expected, err := pathutil.RealPath(wt)
	if err != nil {
		return "", false, err
	}
	listed := RunGitContext(ctx, environment, main, "worktree", "list", "--porcelain", "-z")
	if listed.Code != 0 || !strings.HasPrefix(listed.Out, "worktree ") || !strings.HasSuffix(listed.Out, "\x00\x00") {
		return "", false, fmt.Errorf("could not read registered worktrees in %s: %s", main, strings.TrimSpace(listed.Err))
	}
	for _, entry := range strings.Split(strings.TrimSuffix(listed.Out, "\x00\x00"), "\x00\x00") {
		path, fields, ok := strings.Cut(entry, "\x00")
		path, validPath := strings.CutPrefix(path, "worktree ")
		if !ok || !validPath || path == "" {
			return "", false, fmt.Errorf("invalid registered worktree entry in %s", main)
		}
		resolved, err := pathutil.RealPath(path)
		if err != nil {
			return "", false, err
		}
		if resolved != expected {
			continue
		}
		for _, field := range strings.Split(fields, "\x00") {
			if branch, ok := strings.CutPrefix(field, "branch "); ok {
				return branch, true, nil
			}
		}
		return "", true, nil
	}
	return "", false, nil
}

// LocalLeftover reports the worktree or feature ref that preparation could reuse.
func LocalLeftover(ctx context.Context, repo config.Repository, number int, environment []string) (string, error) {
	main, wt := repo.MainCheckout(), repo.Worktree(number)
	_, pathErr := os.Lstat(wt)
	if pathErr == nil {
		return "an existing path at the issue worktree location", nil
	}
	if errors.Is(pathErr, os.ErrNotExist) {
		pathErr = nil
	}
	_, registered, worktreeErr := registeredWorktree(ctx, environment, main, wt)
	if registered {
		return "a registered issue worktree", nil
	}
	branch := fmt.Sprintf("feat/%d", number)
	local, tracking := "refs/heads/"+branch, "refs/remotes/origin/"+branch
	refs := RunGitContext(ctx, environment, main, "for-each-ref", "--format=%(refname)", local, tracking)
	for _, ref := range strings.Split(refs.Out, "\n") {
		if ref == local || ref == tracking {
			return "an existing feature ref " + ref, nil
		}
	}
	var refErr error
	if refs.Code != 0 || refs.Err != "" {
		refErr = fmt.Errorf("could not check local feature refs: %s", strings.TrimSpace(refs.Err))
	}
	return "", errors.Join(pathErr, worktreeErr, refErr)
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
