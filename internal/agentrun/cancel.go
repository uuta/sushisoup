package agentrun

import (
	"fmt"
	"io"
	"strings"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func cancel(db Store, id, reason string, github GitHub, out, errout io.Writer, fail func(error) int) int {
	login := githubActor(github)
	if login == "" {
		return fail(reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "could not identify the authenticated GitHub user"))
	}
	err := db.CommandCancel(id, login, reason, func(repo string, number int) error {
		result := github.Run([]string{"api", fmt.Sprintf("repos/%s/pulls/%d", repo, number), "--hostname", gh.ResidualHost, "--jq", ".state"})
		state := strings.TrimSpace(result.Out)
		switch {
		case result.Code != 0 || !includes(state, "open", "closed"):
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("could not verify the state of PR %s#%d", repo, number))
		case state == "open":
			return reviewprotocol.NewError(reviewprotocol.ClassValueError, fmt.Sprintf("PR %s#%d is open; close it before cancelling the run", repo, number))
		default:
			return nil
		}
	})
	switch {
	case reviewprotocol.IsClass(err, reviewprotocol.ClassValueError), reviewprotocol.IsClass(err, reviewprotocol.ClassAgentRunNotFound):
		fmt.Fprintln(errout, err)
		return 2
	case err != nil:
		return fail(err)
	}
	fmt.Fprintf(out, "run %s cancelled by %s; its worktree and branch stay on disk\n", id, login)
	return 0
}
