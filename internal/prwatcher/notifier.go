package prwatcher

import (
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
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
	return n.configured().CommentBlocked(row.Repository, row.Issue, row.RunID, &reason)
}

// Blocked is observed by workflow monitor from committed transition history.
func (n *LiveNotifier) Blocked(_ *store.WatcherRun, _ bool) error { return nil }
func (n *LiveNotifier) Done(row *store.WatcherRun) (bool, error) {
	return n.Store.CloseMergedIssue(row, func() (bool, error) {
		return n.closeIssue(row)
	})
}

func (n *LiveNotifier) closeIssue(row *store.WatcherRun) (bool, error) {
	shared := n.configured()
	repo := row.Repository
	issue := strconv.Itoa(row.Issue)
	r := shared.GH([]string{"issue", "view", issue, "--repo", repo, "--json", "state,labels"})
	if e := runnotify.DecodeGH(r); e != nil {
		return false, e
	}
	closed := false
	if r.Code != 0 {
		fmt.Fprintf(shared.Err, "WARN: done cleanup could not read %s#%s: %s\n      Attempting to close the issue anyway.\n", repo, issue, pytext.Strip(r.Err))
	} else {
		v, e := decode(r.Out, "null")
		if reviewprotocol.IsClass(e, reviewprotocol.ClassJSONDecodeError) {
			fmt.Fprintf(shared.Err, "WARN: done cleanup got unparseable issue JSON for %s#%s: %s\n", repo, issue, e)
		} else if e != nil {
			return false, e
		} else if o, ok := v.(*pyjson.Object); ok {
			closed = upper(text(o.Get("state"))) == "CLOSED"
		} else {
			fmt.Fprintf(shared.Err, "WARN: done cleanup got %s instead of an issue object for %s#%s\n", pythonType(v), repo, issue)
		}
	}
	if closed {
		return true, nil
	}
	return closeDoneIssue(shared.GH, shared.Err, repo, issue)
}
func closeDoneIssue(run func([]string) gh.Result, stderr io.Writer, repo, issue string) (bool, error) {
	r := run([]string{"issue", "close", issue, "--repo", repo})
	if e := runnotify.DecodeGH(r); e != nil {
		return false, e
	}
	if r.Code != 0 {
		fmt.Fprintf(stderr, "WARN: done issue close failed for %s#%s: %s\n", repo, issue, pytext.Strip(r.Err))
		return false, nil
	}
	return true, nil
}

func (n *LiveNotifier) ContractReset(row *store.WatcherRun, message string) error {
	result := n.configured().GH([]string{"issue", "comment", strconv.Itoa(row.Issue), "--repo", row.Repository, "--body", message})
	if err := runnotify.DecodeGH(result); err != nil {
		return err
	}
	if result.Code != 0 {
		return fmt.Errorf("issue contract reset comment failed (exit %d): %s", result.Code, result.Err)
	}
	return nil
}
