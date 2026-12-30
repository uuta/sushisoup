package agentrun

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyuuid"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func validateCancel(o options) error {
	id, err := pyuuid.Parse(o.values["run"])
	if err != nil {
		return fmt.Errorf("--run must be a UUID")
	}
	if strip(o.values["reason"]) == "" {
		return fmt.Errorf("--reason must be non-empty")
	}
	o.values["run"] = id
	return nil
}

func cancelRun(db Store, o options, github GitHub, out, errout io.Writer, fail func(error) int) int {
	login, ok := authenticatedLogin(github)
	if !ok {
		return fail(reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "could not identify the authenticated GitHub user; nothing was cancelled"))
	}
	id := o.values["run"]
	err := db.CommandCancel(id, login, o.values["reason"], func(repo string, pr int) error {
		return verifyClosedCancelPR(github, repo, pr)
	})
	switch {
	case errors.Is(err, store.ErrCancelRefused):
		fmt.Fprintln(errout, err)
		return 2
	case err != nil:
		return fail(err)
	}
	fmt.Fprintf(out, "run %s cancelled by %s; its worktree and branch stay on disk\n", id, login)
	return 0
}

func verifyClosedCancelPR(github GitHub, repo string, pr int) error {
	result := github.Run([]string{"api", fmt.Sprintf("repos/%s/pulls/%d", repo, pr), "--hostname", gh.ResidualHost})
	var response struct {
		State string `json:"state"`
	}
	if result.Code == 0 && json.Unmarshal([]byte(result.Out), &response) == nil {
		switch response.State {
		case "closed":
			return nil
		case "open":
			return fmt.Errorf("%w: PR %s#%d is open; close it first", store.ErrCancelRefused, repo, pr)
		}
	}
	return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("could not verify PR %s#%d state; nothing was cancelled", repo, pr))
}
