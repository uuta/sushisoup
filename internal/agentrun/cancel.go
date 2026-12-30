package agentrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func cancelRun(db Store, o options, issue int, d Dependencies, out, errout io.Writer, fail func(error) int) int {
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
	tree, err := cancelWorktree(d, run)
	if err != nil {
		return fail(err)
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

func cancelWorktree(d Dependencies, run *store.PMRun) (string, error) {
	checkout := d.Get("SUSHISOUP_SOURCE_CHECKOUT")
	if checkout != "" && !filepath.IsAbs(checkout) {
		return "", reviewprotocol.NewError(reviewprotocol.ClassConfigError, "SUSHISOUP_SOURCE_CHECKOUT must be an absolute path")
	}
	repos, err := loadOwnerRepositories(d, checkout, "", false)
	if reviewprotocol.IsClass(err, reviewprotocol.ClassFileNotFoundError) {
		return "", reviewprotocol.NewError(reviewprotocol.ClassFileNotFoundError, "No config found. Configure repositories under SUSHISOUP_SOURCE_CHECKOUT or ~/.config/sushisoup.")
	}
	if err != nil {
		return "", err
	}
	name := run.WorktreeBasename
	if name == "" || name == "." || name == ".." || name != filepath.Base(name) {
		return "", reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "invalid stored worktree basename")
	}
	for _, repo := range repos {
		if gh.SameRepository(repo.FullName, run.Repository) && filepath.IsAbs(repo.WorkspaceRoot) {
			return filepath.Join(repo.WorkspaceRoot, ".worktrees", name), nil
		}
	}
	return "", reviewprotocol.NewError(reviewprotocol.ClassConfigError, "no absolute workspace root configured for "+run.Repository)
}
