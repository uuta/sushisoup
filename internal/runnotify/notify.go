// Package runnotify owns the shared durable-run notification protocol.
package runnotify

import (
	"fmt"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"io"
	"unicode/utf8"
)

type Notifier struct {
	Get  func(string) string
	GH   func([]string) gh.Result
	Post func(string, string) error
	Err  io.Writer
}

func integer(v any) int { var n int; fmt.Sscan(pyjson.Str(v), &n); return n }
func DecodeGH(r gh.Result) error {
	if r.HasTextStreams() && (!utf8.ValidString(r.Out) || !utf8.ValidString(r.Err)) {
		return &reviewprotocol.Error{Class: "UnicodeDecodeError", Message: "output is not valid UTF-8"}
	}
	return nil
}

func (n Notifier) Comment(run *pyjson.Object) error {
	var reason *string
	if text, ok := run.Get("block_reason").(string); ok {
		reason = &text
	}
	repo := pyjson.Str(run.Get("repository_full_name"))
	return n.CommentBlocked(repo, integer(run.Get("github_issue_number")), pyjson.Str(run.Get("run_id")), reason)
}

func (n Notifier) CommentBlocked(repo string, issue int, runID string, reason *string) error {
	if reason == nil {
		return &reviewprotocol.Error{Class: "TypeError", Message: "blocked comment reason must be a string"}
	}
	r := n.GH([]string{"issue", "comment", fmt.Sprint(issue), "--repo", repo, "--body", BlockedCommentBody(*reason, runID)})
	if err := DecodeGH(r); err != nil {
		return err
	}
	if r.Code != 0 {
		fmt.Fprintf(n.Err, "WARN: blocked comment failed for %s#%d: %s\n", repo, issue, pytext.Strip(r.Err))
	}
	return nil
}

func (n Notifier) CloseIssue(repo string, issue int) (bool, error) {
	r := n.GH([]string{"issue", "close", fmt.Sprint(issue), "--repo", repo})
	if err := DecodeGH(r); err != nil {
		return false, err
	}
	if r.Code != 0 {
		fmt.Fprintf(n.Err, "WARN: done issue close failed for %s#%d: %s\n", repo, issue, pytext.Strip(r.Err))
		return false, nil
	}
	return true, nil
}
