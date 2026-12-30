package agentrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/gittext"
	"github.com/uuta/sushisoup/internal/launcher"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func cancelRun(db Store, o options, issue int, dir string, d Dependencies, out, errout io.Writer, fail func(error) int) int {
	login, err := ownerLogin(d.GH, "cancelled")
	if err != nil {
		return fail(err)
	}
	ctx := context.Background()
	key := store.Run{Repo: o.values["repo"], Issue: issue}
	if err = db.Lock(ctx, key); err != nil {
		return fail(err)
	}
	defer db.Unlock(ctx, key)

	refuse := func(err error) int {
		var status *store.CancelStatusError
		if errors.As(err, &status) {
			fmt.Fprintln(errout, err)
			return 2
		}
		return fail(err)
	}
	run, err := db.ReadPMRun(o.values["run"])
	if err != nil {
		return fail(err)
	}
	if err = run.CheckCancelEligibility(); err != nil {
		return refuse(err)
	}
	if run.Repository != key.Repo || run.Issue != issue {
		return fail(reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "run issue coordinates changed; retry cancel"))
	}
	pr, err := openCancelPR(d.GH, run)
	if err != nil {
		return fail(err)
	}
	if pr != 0 {
		fmt.Fprintf(errout, "cancel refused: %s PR #%d is open\n", run.Repository, pr)
		return 2
	}
	tree, err := cancelWorktree(d, o, dir, run)
	if err != nil {
		return fail(err)
	}
	plan, err := db.EngineerPlanning(run.RunID, run.Metadata.Generation, false)
	if err != nil {
		return fail(err)
	}
	if plan != nil && plan.Input.Worktree != nil {
		assigned, assignedErr := filepath.EvalSymlinks(*plan.Input.Worktree)
		actual, treeErr := filepath.EvalSymlinks(tree)
		if assignedErr != nil || treeErr != nil || assigned != actual {
			return fail(reviewprotocol.NewError(reviewprotocol.ClassRuntimeError,
				"the configured worktree differs from the recorded planning worktree; check the supervising --config"))
		}
	}
	if err = db.CommandCancel(run, login, o.values["reason"]); err != nil {
		return refuse(err)
	}
	guidance := "Resume with sushisoup resume --run " + run.RunID + " after workspace cleanup."
	if run.PRNumber != nil {
		guidance = fmt.Sprintf("Cannot resume after cancelling with recorded PR #%d. To continue such work, reopen the PR and resume while the run is still blocked.", *run.PRNumber)
	}
	fmt.Fprintf(out, "run %s: status=cancelled by %s, worktree=%q. %s\n", run.RunID, login, tree, guidance)
	return 0
}

func openCancelPR(github GitHub, run *store.PMRun) (int, error) {
	type pull struct {
		Number int    `json:"number"`
		State  string `json:"state"`
	}
	owner, _, _ := strings.Cut(run.Repository, "/")
	endpoint := "repos/" + run.Repository + "/pulls"
	if run.PRNumber != nil {
		number := *run.PRNumber
		var pr pull
		r := github.Run([]string{"api", "-X", "GET", endpoint + "/" + strconv.Itoa(number), "--hostname", gh.ResidualHost})
		if r.Code != 0 || json.Unmarshal([]byte(r.Out), &pr) != nil || number <= 0 || pr.Number != number || !includes(pr.State, "open", "closed") {
			return 0, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("could not verify PR #%d in %s", number, run.Repository))
		}
		if pr.State == "open" {
			return number, nil
		}
	}
	var prs []pull
	r := github.Run([]string{"api", "-X", "GET", endpoint, "-f", "state=open", "-f", "head=" + owner + ":" + run.Branch, "-f", "per_page=100", "--hostname", gh.ResidualHost})
	readError := reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "could not verify open PRs for "+run.Repository+":"+run.Branch)
	if r.Code != 0 || json.Unmarshal([]byte(r.Out), &prs) != nil || prs == nil {
		return 0, readError
	}
	for _, pr := range prs {
		if pr.Number <= 0 || pr.State != "open" {
			return 0, readError
		}
	}
	if len(prs) > 0 {
		return prs[0].Number, nil
	}
	return 0, nil
}

func cancelWorktree(d Dependencies, o options, dir string, run *store.PMRun) (string, error) {
	explicit, given := o.values["config"]
	var checkout string
	if !given {
		local, err := launcher.OptionalCheckout(dir, d.Environment)
		if err != nil {
			return "", reviewprotocol.NewError(reviewprotocol.ClassConfigError, err.Error())
		}
		checkout = local
		if checkout == "" {
			checkout = d.Get("SUSHISOUP_SOURCE_CHECKOUT")
			if checkout != "" && !filepath.IsAbs(checkout) {
				return "", reviewprotocol.NewError(reviewprotocol.ClassConfigError, "SUSHISOUP_SOURCE_CHECKOUT must be an absolute path")
			}
		}
	}
	repos, err := loadOwnerRepositories(d, checkout, explicit, given)
	if err != nil {
		return "", err
	}
	name := run.WorktreeBasename
	if name == "" || name == "." || name == ".." || name != filepath.Base(name) {
		return "", reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "invalid stored worktree basename")
	}
	for _, repo := range repos {
		if gh.SameRepository(repo.FullName, run.Repository) && filepath.IsAbs(repo.WorkspaceRoot) {
			return verifyCancelWorktree(d, repo.MainCheckout(), filepath.Join(repo.WorkspaceRoot, ".worktrees"), run)
		}
	}
	return "", reviewprotocol.NewError(reviewprotocol.ClassConfigError, "no absolute workspace root configured for "+run.Repository)
}

// Verify the linked checkout on disk as well as its registration in the
// configured clone. All Git reads are local and allow uncommitted work.
func verifyCancelWorktree(d Dependencies, main, root string, run *store.PMRun) (string, error) {
	tree := filepath.Join(root, run.WorktreeBasename)
	invalid := reviewprotocol.NewError(reviewprotocol.ClassRuntimeError,
		fmt.Sprintf("could not verify %q as the worktree for %s branch %s; check the supervising --config", tree, run.Repository, run.Branch))
	realRoot, rootErr := filepath.EvalSymlinks(root)
	realTree, treeErr := filepath.EvalSymlinks(tree)
	if rootErr != nil || treeErr != nil || realTree != filepath.Join(realRoot, run.WorktreeBasename) {
		return "", invalid
	}
	git := func(dir string, args ...string) (string, error) {
		return gittext.Text(d.Git, d.Environment, dir, args...)
	}
	remote, err := git(main, "remote", "get-url", "--push", "origin")
	if err != nil || !gh.SameRepository(gh.RemoteRepository(strip(remote)), run.Repository) {
		return "", invalid
	}
	registered, err := git(main, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", invalid
	}
	branch := "refs/heads/" + run.Branch
	entries := strings.Split(registered, "\x00\x00")
	for _, entry := range entries[1:] {
		path, fields, _ := strings.Cut(entry, "\x00")
		if path != "worktree "+realTree || !slices.Contains(strings.Split(fields, "\x00"), "branch "+branch) {
			continue
		}
		// A stale registration can survive replacement of the directory.
		mainGit, mainErr := git(main, "rev-parse", "--path-format=absolute", "--git-common-dir")
		treeGit, treeErr := git(tree, "rev-parse", "--path-format=absolute", "--git-common-dir")
		actual, branchErr := git(tree, "symbolic-ref", "--quiet", "HEAD")
		if mainErr == nil && treeErr == nil && branchErr == nil && mainGit == treeGit && strip(actual) == branch {
			return tree, nil
		}
		break
	}
	return "", invalid
}
