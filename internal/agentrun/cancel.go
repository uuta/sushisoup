package agentrun

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
	"github.com/uuta/sushisoup/internal/worktree"
)

func cancelRun(db Store, o options, issue int, dir string, d Dependencies, out, errout io.Writer, fail func(error) int) int {
	login := authenticatedOwner(d.GH)
	if login == "" {
		return fail(reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "could not identify the authenticated GitHub user; nothing was cancelled"))
	}
	id := o.values["run"]
	ctx := context.Background()
	issueKey := store.Run{Repo: o.values["repo"], Issue: issue}
	if err := db.Lock(ctx, issueKey); err != nil {
		return fail(err)
	}
	defer db.Unlock(ctx, issueKey)

	var checkout string
	var pr *int
	err := db.CommandCancel(id, login, o.values["reason"], func(run *store.PMRun, recordedPath string) (*int, error) {
		var err error
		pr, err = cancellablePR(d.GH, run)
		if err != nil {
			return nil, err
		}
		if run.MachineID == "" || run.MachineID != d.Get("SUSHISOUP_MACHINE_ID") {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError,
				fmt.Sprintf("cannot verify the checkout on this machine; run cancel on the assigned machine %q", run.MachineID))
		}
		if recordedPath == "" {
			checkout = "worktree location unverified (no checkout path was recorded)"
			return pr, nil
		}
		repos, err := ownerRepositories(o, dir, d)
		if err != nil {
			return nil, err
		}
		for _, repo := range repos {
			if gh.SameRepository(repo.FullName, run.Repository) {
				path, err := worktree.CancellationPath(repo, run.WorktreeBasename, run.Branch, recordedPath, d.Environment)
				if err != nil {
					return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, err.Error())
				}
				checkout = "worktree absent"
				if path != "" {
					checkout = fmt.Sprintf("worktree retained at %q", path)
				}
				return pr, nil
			}
		}
		return nil, reviewprotocol.NewError(reviewprotocol.ClassConfigError, fmt.Sprintf("%s is missing from the repositories config; use --config with the run's configuration", run.Repository))
	})
	if reviewprotocol.IsClass(err, reviewprotocol.ClassValueError) {
		fmt.Fprintln(errout, err)
		return 2
	}
	if err != nil {
		return fail(err)
	}
	resume := "can resume after workspace cleanup"
	if pr != nil {
		resume = fmt.Sprintf("cannot resume with recorded PR #%d (continuing requires reopening the PR and resuming before cancellation)", *pr)
	}
	fmt.Fprintf(out, "run %s cancelled by %s; %s; %s\n", id, login, checkout, resume)
	return 0
}

func cancellablePR(github GitHub, run *store.PMRun) (*int, error) {
	type pull struct {
		Number int    `json:"number"`
		State  string `json:"state"`
		Head   struct {
			Ref  string `json:"ref"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	unreadable := reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "could not verify the work PR on GitHub; nothing was cancelled")
	open := func(pr int) error {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, fmt.Sprintf("work PR #%d is open; close it before cancelling", pr))
	}
	endpoint := "repos/" + run.Repository + "/pulls"
	if run.PRNumber != nil {
		result := github.Run([]string{"api", fmt.Sprintf("%s/%d", endpoint, *run.PRNumber), "--hostname", gh.ResidualHost})
		var stored pull
		if result.Code != 0 || json.Unmarshal([]byte(result.Out), &stored) != nil || stored.Number != *run.PRNumber {
			return nil, unreadable
		}
		switch stored.State {
		case "open":
			return nil, open(stored.Number)
		case "closed":
		default:
			return nil, unreadable
		}
	}
	owner, _, _ := strings.Cut(run.Repository, "/")
	result := github.Run([]string{"api", "-X", "GET", endpoint, "--hostname", gh.ResidualHost, "--paginate", "--slurp",
		"-f", "state=all", "-f", "head=" + owner + ":" + run.Branch, "-f", "per_page=100"})
	var pages [][]pull
	if result.Code != 0 || json.Unmarshal([]byte(result.Out), &pages) != nil || len(pages) == 0 {
		return nil, unreadable
	}
	var latestClosed int
	for _, page := range pages {
		if page == nil {
			return nil, unreadable
		}
		for _, pr := range page {
			if pr.Number <= 0 || pr.Base.Ref == "" || pr.Head.Ref == "" ||
				!includes(pr.State, "open", "closed") || (pr.State == "open" && pr.Head.Repo.FullName == "") {
				return nil, unreadable
			}
			if pr.Head.Ref != run.Branch || !gh.SameRepository(pr.Head.Repo.FullName, run.Repository) {
				continue
			}
			if pr.State == "open" {
				return nil, open(pr.Number)
			}
			if pr.Base.Ref == run.ParentBranch {
				latestClosed = max(latestClosed, pr.Number)
			}
		}
	}
	if run.PRNumber != nil {
		return run.PRNumber, nil
	}
	if latestClosed != 0 {
		return &latestClosed, nil
	}
	return nil, nil
}
