package prwatcher

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/store"
)

// lastEditedAt tracks edits, unlike updatedAt which also changes on comments.
// Return an eligible edit timestamp only after verifying the editor can grant
// execution allowance: the repository owner or a write/maintain/admin collaborator.
func (c *Client) FetchIssueContract(repo string, issue int) (string, string, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return "", "", fmt.Errorf("invalid repository %q", repo)
	}
	data, err := c.APIJSON([]string{"gh", "api", "graphql", "-f", `query=query($owner:String!,$name:String!,$issue:Int!){repository(owner:$owner,name:$name){issue(number:$issue){body lastEditedAt editor{login}}}}`, "-f", "owner=" + owner, "-f", "name=" + name, "-F", "issue=" + strconv.Itoa(issue)}, "issue contract")
	if err != nil {
		return "", "", err
	}
	if err = raiseOnGraphQLErrors(data, "issue contract"); err != nil {
		return "", "", err
	}
	v, err := jsonGetPath(data, "data", "repository", "issue")
	if err != nil {
		return "", "", err
	}
	o := objectOrEmpty(v)
	body, ok := o.Get("body").(string)
	if !ok {
		return "", "", fmt.Errorf("issue contract returned no body")
	}
	edited := ""
	if o.Get("lastEditedAt") != nil {
		edited, ok = o.Get("lastEditedAt").(string)
		if !ok {
			return "", "", fmt.Errorf("issue contract returned invalid lastEditedAt")
		}
		if _, err = time.Parse(time.RFC3339Nano, edited); err != nil {
			return "", "", err
		}
	}
	if edited == "" {
		return body, "", nil
	}
	editor := text(objectOrEmpty(o.Get("editor")).Get("login"))
	if editor == "" {
		return body, "", nil
	}
	if strings.EqualFold(editor, owner) {
		return body, edited, nil
	}
	permission, err := c.APIJSON([]string{"gh", "api", "repos/" + repo + "/collaborators/" + url.PathEscape(editor) + "/permission"}, "issue editor permission")
	if err != nil {
		return "", "", err
	}
	switch text(objectOrEmpty(permission).Get("permission")) {
	case "admin", "maintain", "write":
		return body, edited, nil
	default:
		return body, "", nil
	}
}

const contractResetMessage = "Issue body changed after the run started; reset pr_review_fix_rounds to 0 before handling PR review fixes."

func (d PassDependencies) observeIssueContract(run *store.WatcherRun, repo string, issue int, canRead bool) (*store.WatcherRun, error) {
	if !run.HasWritableTaskIssue() {
		return run, nil
	}
	contract := run.Metadata.ReviewContract
	if contract == nil || !contract.CommentPending {
		if !canRead || d.FetchIssueContract == nil {
			return run, nil
		}
		body, edited, err := d.FetchIssueContract(repo, issue)
		if err != nil {
			return nil, err
		}
		reset, err := d.DB.ResetPRReviewContract(run, body, edited)
		if err != nil {
			return nil, err
		}
		if reset == nil {
			return run, nil
		}
		run = reset
	}
	// Retry a pending obligation before observing a newer contract, so it cannot
	// be overwritten; notification also recovers while GitHub Issue reads fail.
	if err := safeNotify(func() error { return d.Notifier.ContractReset(run, contractResetMessage) }); err != nil {
		return nil, err
	}
	return d.DB.AcknowledgePRReviewContractComment(run)
}
