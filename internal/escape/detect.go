// Package escape observes post-merge evidence without changing run state.
package escape

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/store"
)

type Commit struct {
	SHA    string `json:"sha"`
	URL    string `json:"html_url"`
	Commit struct {
		Message   string `json:"message"`
		Committer struct {
			Date time.Time `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
}
type Event struct {
	Event     string    `json:"event"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"created_at"`
}

// RevertPR is read from the pull endpoint after a timeline cross-reference.
// The explicit body marker supplies the reversal link; merged/base fields only
// establish that this named reversal landed on the observed branch in time.
type RevertPR struct {
	Body           string    `json:"body"`
	Merged         bool      `json:"merged"`
	MergedAt       time.Time `json:"merged_at"`
	MergeCommitSHA string    `json:"merge_commit_sha"`
	CommitSHAs     []string  `json:"-"`
	Base           struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

var revertSHA = regexp.MustCompile(`This reverts commit ([0-9a-f]{40})(?:[^0-9a-f]|$)`)
var revertPR = regexp.MustCompile(`(?m)^Reverts ([^/\s]+/[^#\s]+)#([0-9]+)\s*$`)
var mention = regexp.MustCompile(`#([0-9]+)\b`)

func inWindow(at time.Time, r store.EscapeRecord) bool {
	return at.After(r.MergedAt) && !at.After(r.WindowEndsAt)
}

func (pr RevertPR) linkedTo(r store.EscapeRecord) bool {
	return pr.Merged && inWindow(pr.MergedAt, r) && pr.Base.Ref == r.BaseBranch && strings.EqualFold(pr.Base.Repo.FullName, r.Repo) && referencesRecord(pr.Body, r) && pr.MergeCommitSHA != ""
}

// Detect classifies explicit commit or linked PR reversal markers. Follow-ups
// are unclassified evidence. Commits must come from the ancestry comparison;
// their committer dates only bound the window end. PRs use merged_at.
func Detect(r store.EscapeRecord, commits []Commit, events []Event, reverts ...RevertPR) []store.EscapeObservation {
	var out []store.EscapeObservation
	linked := map[string]bool{}
	for _, pr := range reverts {
		if !pr.linkedTo(r) || linked[pr.MergeCommitSHA] {
			continue
		}
		sha := pr.MergeCommitSHA
		linked[sha] = true
		for _, commitSHA := range pr.CommitSHAs {
			linked[commitSHA] = true
		}
		out = append(out, store.EscapeObservation{Kind: "revert", EvidenceURL: "https://github.com/" + r.Repo + "/commit/" + sha, EvidenceCommitSHA: &sha})
	}
	for _, c := range commits {
		if linked[c.SHA] || slices.Contains(r.LandingSHAs, c.SHA) || c.Commit.Committer.Date.After(r.WindowEndsAt) {
			continue
		}
		matches := referencesRecord(c.Commit.Message, r)
		for _, m := range revertSHA.FindAllStringSubmatch(c.Commit.Message, -1) {
			if slices.Contains(r.LandingSHAs, m[1]) {
				matches = true
			}
		}
		kind := ""
		if matches {
			kind = "revert"
		} else {
			for _, m := range mention.FindAllStringSubmatch(c.Commit.Message, -1) {
				if m[1] == fmt.Sprint(r.PR) || (store.HasWritableTaskIssue(r.SourceRepository) && m[1] == fmt.Sprint(r.Issue)) {
					kind = "follow_up"
				}
			}
		}
		if kind != "" {
			sha := c.SHA
			out = append(out, store.EscapeObservation{Kind: kind, EvidenceURL: c.URL, EvidenceCommitSHA: &sha})
		}
	}
	for _, e := range events {
		if e.Event == "reopened" && inWindow(e.CreatedAt, r) {
			out = append(out, store.EscapeObservation{Kind: "issue_reopened", EvidenceURL: e.URL})
		}
	}
	return out
}

func Dropped(status string) bool { return status == "behind" || status == "diverged" }

func referencesRecord(message string, r store.EscapeRecord) bool {
	for _, m := range revertPR.FindAllStringSubmatch(message, -1) {
		if strings.EqualFold(m[1], r.Repo) && m[2] == fmt.Sprint(r.PR) {
			return true
		}
	}
	return false
}
