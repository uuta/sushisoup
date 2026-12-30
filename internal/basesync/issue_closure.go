package basesync

import (
	"fmt"
	"html"
	"regexp"
	"strings"

	"github.com/yuin/goldmark/util"
)

const closingKeyword = `\b(?:clos(?:e|es|ed)|fix(?:es|ed)?|resolv(?:e|es|ed))(:?[[:space:]]+)`
const issuePath = `[a-z0-9_.-]+/[a-z0-9_.-]+/issues/[0-9]+`
const issueShorthand = `(?:[a-z0-9_.-]+/[a-z0-9_.-]+)?#[0-9]+`
const issueReference = `(https?://github\.com/` + issuePath + `|/` + issuePath + `|` + issueShorthand + `)\b`

var publicationReference = regexp.MustCompile(`(?i)(?:` + closingKeyword + `)?` + issueReference)

// ValidatePublication checks outgoing external-run text before dispatch.
func (r RunIdentity) ValidatePublication(text string) error {
	if r.HasWritableIssue() {
		return nil
	}
	number := fmt.Sprint(r.Issue)
	source, work := strings.ToLower(r.SourceRepository), strings.ToLower(r.Repo)
	// Match the order used for Markdown destinations: unescape punctuation, then decode entities.
	normalized := html.UnescapeString(string(util.UnescapePunctuations([]byte(text))))
	for _, match := range publicationReference.FindAllStringSubmatch(normalized, -1) {
		ref := strings.ToLower(match[2])
		ref = strings.TrimPrefix(strings.TrimPrefix(ref, "https://github.com"), "http://github.com")
		switch ref {
		case "#" + number, source + "#" + number, work + "#" + number,
			"/" + source + "/issues/" + number, "/" + work + "/issues/" + number:
			return baseError("external task text references a task issue; use run " + r.ID)
		}
		if match[1] != "" {
			return baseError("external task text contains a GitHub closing directive; use run " + r.ID)
		}
	}
	return nil
}

// NonClosingIssueReferences keeps links to the shared issue without giving
// GitHub permission to close it when any individual branch lands.
func NonClosingIssueReferences(text, repo string, issue int) string {
	short := fmt.Sprintf("#%d", issue)
	qualified := strings.ToLower(repo) + short
	url := fmt.Sprintf("https://github.com/%s/issues/%d", strings.ToLower(repo), issue)
	return publicationReference.ReplaceAllStringFunc(text, func(match string) string {
		parts := publicationReference.FindStringSubmatch(match)
		if parts[1] == "" {
			return match
		}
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
func (w *Runner) CheckIssueCommits(wt, base, remote, head string, run RunIdentity, alreadyPublished ...string) error {
	if !commitID.MatchString(head) {
		return baseError("checking issue-closing references requires an exact commit SHA")
	}
	ref, err := w.fetchBase(wt, base, remote, true)
	if err != nil {
		return err
	}
	return w.checkIssueCommitRange(wt, head, run, append(alreadyPublished, ref.FetchedSHA)...)
}

// CheckPublishedIssueCommits reads the exact head and base reported by GitHub.
// A managed checkout need not have tracking refs for either branch.
func (w *Runner) CheckPublishedIssueCommits(wt, head, base string, run RunIdentity) error {
	if !commitID.MatchString(head) || !commitID.MatchString(base) {
		return baseError("checking published issue-closing references requires exact commit SHAs")
	}
	if _, err := w.ok(wt, "fetching published PR commits", "fetch", "--no-write-fetch-head", "origin", "--", head, base); err != nil {
		return err
	}
	return w.checkIssueCommitRange(wt, head, run, base)
}

// CheckFollowupIssueCommits checks what a push adds to an existing PR.
func (w *Runner) CheckFollowupIssueCommits(wt, base, remote, branch, head string, run RunIdentity) error {
	published, err := w.fetchBase(wt, branch, remote, true)
	if err != nil {
		return err
	}
	return w.CheckIssueCommits(wt, base, remote, head, run, published.FetchedSHA)
}

func (w *Runner) checkIssueCommitRange(wt, head string, run RunIdentity, exclude ...string) error {
	args := []string{"log", "--format=%B%x00", head}
	for _, sha := range exclude {
		args = append(args, "^"+sha)
	}
	messages, err := w.ok(wt, "checking commit messages for issue-closing references", append(args, "--")...)
	if err != nil {
		return err
	}
	if !run.HasWritableIssue() {
		if messages == "" {
			return nil
		}
		for message := range strings.SplitSeq(strings.TrimSuffix(strings.TrimSpace(messages), "\x00"), "\x00") {
			if !strings.Contains(message, run.ID) {
				return baseError("every external task commit must include run " + run.ID)
			}
			if err := run.ValidatePublication(message); err != nil {
				return err
			}
		}
		return nil
	}
	if NonClosingIssueReferences(messages, run.Repo, run.Issue) != messages {
		return baseError(fmt.Sprintf("commits for %s#%d contain an issue-closing reference; use a non-closing reference before publishing", run.Repo, run.Issue))
	}
	return nil
}
