package prwatcher

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/uuta/sushisoup/internal/prwatcher/internal/watcherrors"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/slack"
	"github.com/uuta/sushisoup/internal/store"
)

// Ready runs after the status transition commits. Only a successful send
// followed by a durable run event returns true.
func (n *LiveNotifier) Ready(row *store.WatcherRun, entryCount *big.Int, optionalCount int) (bool, error) {
	shared := n.configured()
	url := pytext.Strip(shared.Get("SUSHISOUP_SLACK_WEBHOOK_URL"))
	pr := row.PRNumber
	if url == "" || pr == nil {
		return false, nil
	}
	repo, issueNumber := row.Repository, row.Issue
	issue := strconv.Itoa(issueNumber)
	payload := &store.ReadyNotification{PRNumber: *pr, EntryCount: entryCount}
	if row.Metadata.ReadyMarker.Matches(*payload) {
		return false, nil
	}
	recorded, err := n.Store.RunEventRecorded(row.RunID, "slack_ready_to_merge_notified", payload)
	if err != nil {
		return false, err
	}
	if recorded {
		return false, nil
	}
	coordinate := fmt.Sprintf("%s#%s (PR #%s)", repo, issue, strconv.Itoa(*pr))
	err = safeNotify(func() error {
		var requirements []string
		if executionID := row.Metadata.ReviewExecutionID; executionID != "" {
			var err error
			requirements, err = n.Store.ReviewExternalRequirements(executionID)
			if err != nil {
				return err
			}
		}
		outstanding := "no unresolved non-blocking comments"
		if optionalCount == 1 {
			outstanding = "1 unresolved non-blocking comment"
		} else if optionalCount != 0 {
			outstanding = fmt.Sprintf("%d unresolved non-blocking comments", optionalCount)
		}
		lines := []string{"sushisoup PR ready to merge", fmt.Sprintf("%s#%s -> PR #%s", repo, issue, strconv.Itoa(*pr)), fmt.Sprintf("https://github.com/%s/pull/%s", repo, strconv.Itoa(*pr)), "ready to merge — " + outstanding}
		if !row.HasWritableTaskIssue() {
			lines[1] = fmt.Sprintf("run: %s\nsource: %s\nbase: %s\nstatus: %s", row.RunID, store.TaskIssueURL(row.SourceRepository, row.Issue), row.ParentBranch, row.Status)
		}
		if len(requirements) > 0 {
			lines = append(lines, "Supervisor/human verifies these items before merge.")
			for _, item := range requirements {
				lines = append(lines, "- "+item)
			}
		}
		post := shared.Post
		if post == nil {
			post = func(url, message string) error {
				if err := slack.Post(url, message); err != nil {
					return err
				}
				return nil
			}
		}
		return post(url, strings.Join(lines, "\n"))
	})
	if err != nil {
		fmt.Fprintf(shared.Err, "WARN: Slack ready_to_merge notification failed for %s: %s: %s\n", coordinate, watcherrors.Class(err), err)
		return false, nil
	}
	err = safeNotify(func() error {
		_, err := n.Store.RecordRunNotification(row.RunID, "slack_ready_to_merge_notified", payload)
		return err
	})
	if err != nil {
		fmt.Fprintf(shared.Err, "WARN: Slack ready_to_merge notify marker persist failed for %s; message sent but may re-send next pass: %s: %s\n", coordinate, watcherrors.Class(err), err)
		return false, nil
	}
	return true, nil
}
