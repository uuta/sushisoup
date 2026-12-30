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
func (w *Runner) CheckIssueCommits(wt, base, remote, head, repo string, issue int, alreadyPublished ...string) error {
	return w.checkCommits(wt, base, remote, head, issueCommitValidator(repo, issue), alreadyPublished...)
}

func (w *Runner) CheckExternalTaskCommits(wt, base, remote, head, source, repo string, issue int, runID string, alreadyPublished ...string) error {
	attribution := regexp.MustCompile(`(?:^|[^a-zA-Z0-9-])` + regexp.QuoteMeta(runID) + `(?:$|[^a-zA-Z0-9-])`)
	return w.checkCommits(wt, base, remote, head, func(messages string) error {
		if messages == "" {
			return nil
		}
		for _, message := range strings.Split(strings.TrimSuffix(messages, "\x00"), "\x00") {
			if err := ValidateExternalTaskText(source, repo, issue, message); err != nil {
				return err
			}
			if runID == "" || !attribution.MatchString(message) {
				return baseError("every external-task commit must include the assigned run ID " + runID)
			}
		}
		return nil
	}, alreadyPublished...)
}

func (w *Runner) checkCommits(wt, base, remote, head string, validate func(string) error, alreadyPublished ...string) error {
	if !commitID.MatchString(head) {
		return baseError("checking issue-closing references requires an exact commit SHA")
	}
	ref, err := w.fetchBase(wt, base, remote, true)
	if err != nil {
		return err
	}
	return w.checkIssueCommitRange(wt, head, validate, append(alreadyPublished, ref.FetchedSHA)...)
}

// CheckPublishedIssueCommits reads the exact head and base reported by GitHub.
// A managed checkout need not have tracking refs for either branch.
func (w *Runner) CheckPublishedIssueCommits(wt, head, base, repo string, issue int) error {
	if !commitID.MatchString(head) || !commitID.MatchString(base) {
		return baseError("checking published issue-closing references requires exact commit SHAs")
	}
	if _, err := w.ok(wt, "fetching published PR commits", "fetch", "--no-write-fetch-head", "origin", "--", head, base); err != nil {
		return err
	}
	return w.checkIssueCommitRange(wt, head, issueCommitValidator(repo, issue), base)
}

// CheckFollowupIssueCommits checks what a push adds to an existing PR.
func (w *Runner) CheckFollowupIssueCommits(wt, base, remote, branch, head, repo string, issue int) error {
	published, err := w.fetchBase(wt, branch, remote, true)
	if err != nil {
		return err
	}
	return w.CheckIssueCommits(wt, base, remote, head, repo, issue, published.FetchedSHA)
}

func (w *Runner) checkIssueCommitRange(wt, head string, validate func(string) error, exclude ...string) error {
	args := []string{"log", "--format=%B%x00", head}
	for _, sha := range exclude {
		args = append(args, "^"+sha)
	}
	messages, err := w.ok(wt, "checking commit messages for issue-closing references", append(args, "--")...)
	if err != nil {
		return err
	}
	return validate(messages)
}

func issueCommitValidator(repo string, issue int) func(string) error {
	return func(messages string) error {
		if NonClosingIssueReferences(messages, repo, issue) != messages {
			return baseError(fmt.Sprintf("commits for %s#%d contain an issue-closing reference; use a non-closing reference before publishing", repo, issue))
		}
		return nil
	}
}

func ValidateExternalTaskText(source, repo string, issue int, texts ...string) error {
	number := `0*` + fmt.Sprint(issue) + `\b`
	issueReference := func(repository string) *regexp.Regexp {
		name := regexp.QuoteMeta(repository)
		return regexp.MustCompile(`(?i)(?:^|[^a-z0-9_.-])(?:(?:https?://|//)?(?:www\.)?github\.com/` + name + `/issues/|` + name + `#)` + number)
	}
	sourceRef, workRef := issueReference(source), issueReference(repo)
	bareRef := regexp.MustCompile(`(?i)(?:^|[^a-z0-9_./-])#` + number)
	for _, text := range texts {
		switch {
		case sourceRef.MatchString(text):
			return baseError("outgoing text references the source issue; attribute the task by run ID")
		case issueClosingKeyword.MatchString(text):
			return baseError("outgoing text uses a GitHub issue-closing keyword; attribute the task by run ID")
		case workRef.MatchString(text), bareRef.MatchString(text):
			return baseError("outgoing text references the same-number work issue; attribute the task by run ID")
		}
	}
	return nil
}
