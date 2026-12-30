package basesync

import (
	"fmt"
	"regexp"
	"strings"
)

var issueClosingKeyword = regexp.MustCompile(`(?i)\b(?:clos(?:e|es|ed)|fix(?:es|ed)?|resolv(?:e|es|ed))(:?[[:space:]]+)((?:[a-z0-9_.-]+/[a-z0-9_.-]+)?#[0-9]+|https://github\.com/[a-z0-9_.-]+/[a-z0-9_.-]+/issues/[0-9]+)\b`)

// NonClosingIssueReferences keeps links to the shared issue without giving
// GitHub permission to close it when any individual branch lands.
func NonClosingIssueReferences(text, repo string, issue int) string {
	short := fmt.Sprintf("#%d", issue)
	qualified := strings.ToLower(repo) + short
	url := fmt.Sprintf("https://github.com/%s/issues/%d", strings.ToLower(repo), issue)
	return issueClosingKeyword.ReplaceAllStringFunc(text, func(match string) string {
		parts := issueClosingKeyword.FindStringSubmatch(match)
		switch strings.ToLower(parts[2]) {
		case short, qualified, url:
			return "Refs " + parts[2]
		default:
			return match
		}
	})
}

// CheckIssueCommits scans the exact head that will be pushed or adopted.
// Fetching the PR's own base works with a single-branch checkout.
func (w *Runner) CheckIssueCommits(wt, base, remote, head, repo string, issue int) error {
	if !commitID.MatchString(head) {
		return baseError("checking issue-closing references requires an exact commit SHA")
	}
	ref, err := w.fetchBase(wt, base, remote, true)
	if err != nil {
		return err
	}
	messages, err := w.ok(wt, "checking commit messages for issue-closing references", "log", "--format=%B%x00", head, "^"+ref.FetchedSHA, "--")
	if err != nil {
		return err
	}
	if NonClosingIssueReferences(messages, repo, issue) != messages {
		return baseError(fmt.Sprintf("commits for %s#%d contain an issue-closing reference; use a non-closing reference before publishing", repo, issue))
	}
	return nil
}
