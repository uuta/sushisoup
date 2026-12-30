package prwatcher

import (
	"fmt"
	"os"
	"strconv"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/slack"
	"github.com/uuta/sushisoup/internal/store"
)

// LiveNotifier uses the bounded gh runner for comments and done cleanup.
// Workflow monitor owns blocked Slack delivery.
type LiveNotifier struct {
	Notifications runnotify.Notifier
	Store         Store
}

var _ Notifier = (*LiveNotifier)(nil)

func (n *LiveNotifier) configured() runnotify.Notifier {
	shared := n.Notifications
	if shared.GH == nil {
		shared.GH = gh.Run
	}
	if shared.Get == nil {
		shared.Get = os.Getenv
	}
	if shared.Err == nil {
		shared.Err = os.Stderr
	}
	if shared.Post == nil {
		shared.Post = func(url, message string) error {
			if err := slack.Post(url, message); err != nil {
				return err
			}
			return nil
		}
	}
	return shared
}
func (n *LiveNotifier) Comment(row *store.WatcherRun, reason string) error {
	if !row.HasWritableTaskIssue() {
		return nil
	}
	return n.configured().CommentBlocked(row.Repository, row.Issue, row.RunID, &reason)
}

// Blocked is observed by workflow monitor from committed transition history.
func (n *LiveNotifier) Blocked(_ *store.WatcherRun, _ bool) error { return nil }
func (n *LiveNotifier) ContractReset(row *store.WatcherRun, message string) error {
	if !row.HasWritableTaskIssue() {
		return nil
	}
	result := n.configured().GH([]string{"issue", "comment", strconv.Itoa(row.Issue), "--repo", row.Repository, "--body", message})
	if err := runnotify.DecodeGH(result); err != nil {
		return err
	}
	if result.Code != 0 {
		return fmt.Errorf("issue contract reset comment failed (exit %d): %s", result.Code, result.Err)
	}
	return nil
}
