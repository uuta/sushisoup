package escape

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/store"
)

type Store interface {
	EscapeRecords(context.Context, []string) ([]store.EscapeRecord, error)
	SaveEscapePass(context.Context, string, time.Time, []store.EscapeObservation) error
	Close()
}
type GitHub interface{ Run([]string) gh.Result }

func readResponse(g GitHub, endpoint string, pages bool) ([]byte, error) {
	args := []string{"api", "--method", "GET", endpoint}
	if pages {
		args = append(args, "--paginate", "--slurp")
	}
	result := g.Run(args)
	if result.Code != 0 {
		// Do not expose command stderr (which may contain sensitive data).
		if strings.Contains(result.Err, "HTTP 404") {
			return nil, fmt.Errorf("GitHub read returned 404")
		}
		return nil, fmt.Errorf("GitHub read failed (exit %d)", result.Code)
	}
	return []byte(result.Out), nil
}

func read(g GitHub, endpoint string, pages bool, into any) error {
	raw, err := readResponse(g, endpoint, pages)
	if err != nil {
		return err
	}
	if pages {
		var chunks []json.RawMessage
		if err := json.Unmarshal(raw, &chunks); err != nil || chunks == nil {
			return fmt.Errorf("invalid GitHub pages")
		}
		var all []json.RawMessage
		for _, chunk := range chunks {
			var items []json.RawMessage
			if err := json.Unmarshal(chunk, &items); err != nil || items == nil {
				return fmt.Errorf("invalid GitHub page")
			}
			all = append(all, items...)
		}
		if all == nil {
			all = []json.RawMessage{}
		}
		raw, _ = json.Marshal(all)
	}
	return json.Unmarshal(raw, into)
}

func observe(g GitHub, r store.EscapeRecord) ([]store.EscapeObservation, error) {
	root := "repos/" + r.Repo
	comparison := r.MergeCommitSHA + "..." + url.PathEscape(r.BaseBranch)
	raw, err := readResponse(g, root+"/compare/"+comparison+"?per_page=100", true)
	if err != nil {
		return nil, err
	}
	var pages []struct {
		Commits []Commit `json:"commits"`
	}
	if err := json.Unmarshal(raw, &pages); err != nil || pages == nil {
		return nil, fmt.Errorf("invalid GitHub comparison pages")
	}
	var commits []Commit
	for _, page := range pages {
		if page.Commits == nil {
			return nil, fmt.Errorf("incomplete GitHub comparison page")
		}
		commits = append(commits, page.Commits...)
	}
	for _, c := range commits {
		if c.SHA == "" || c.URL == "" || c.Commit.Committer.Date.IsZero() {
			return nil, fmt.Errorf("incomplete GitHub commit")
		}
	}
	var events []Event
	if store.HasWritableTaskIssue(r.SourceRepository) {
		if err := read(g, fmt.Sprintf("%s/issues/%d/events?per_page=100", root, r.Issue), true, &events); err != nil {
			return nil, err
		}
		for _, e := range events {
			if e.Event == "" || e.CreatedAt.IsZero() || e.URL == "" {
				return nil, fmt.Errorf("incomplete GitHub issue event")
			}
		}
	}
	reverts, err := linkedReverts(g, r)
	if err != nil {
		return nil, err
	}
	observations := Detect(r, commits, events, reverts...)
	for _, sha := range r.LandingSHAs {
		comparison := sha + "..." + url.PathEscape(r.BaseBranch)
		var result struct {
			Status string `json:"status"`
			URL    string `json:"html_url"`
		}
		if err := read(g, root+"/compare/"+comparison, false, &result); err != nil {
			return nil, err
		}
		switch result.Status {
		case "ahead", "identical", "behind", "diverged":
		default:
			return nil, fmt.Errorf("invalid GitHub comparison status")
		}
		if Dropped(result.Status) {
			if result.URL == "" {
				return nil, fmt.Errorf("incomplete GitHub comparison")
			}
			landing := sha
			observations = append(observations, store.EscapeObservation{Kind: "dropped_merge", EvidenceURL: result.URL, EvidenceCommitSHA: &landing})
		}
	}
	return observations, nil
}

func Once(ctx context.Context, s Store, g GitHub, repos []string, now func() time.Time, log io.Writer) error {
	records, err := s.EscapeRecords(ctx, repos)
	if err != nil {
		return err
	}
	for _, r := range records {
		at := now()
		observations, err := observe(g, r)
		if err != nil {
			fmt.Fprintf(log, "WARN: escape observer %s#%d: %v; window remains open for retry\n", r.Repo, r.Issue, err)
			continue
		}
		if err = s.SaveEscapePass(ctx, r.WorkRecordID, at, observations); err != nil {
			return err
		}
	}
	fmt.Fprintf(log, "escape observer: records=%d\n", len(records))
	return nil
}

// linkedReverts follows only same-repository PR cross-references with the exact
// reversal marker. It never calls URLs supplied by timeline data.
func linkedReverts(g GitHub, r store.EscapeRecord) ([]RevertPR, error) {
	var timeline []struct {
		Event  string `json:"event"`
		Source struct {
			Issue struct {
				Number        int       `json:"number"`
				Body          string    `json:"body"`
				RepositoryURL string    `json:"repository_url"`
				PullRequest   *struct{} `json:"pull_request"`
			} `json:"issue"`
		} `json:"source"`
	}
	root := "repos/" + r.Repo
	if err := read(g, fmt.Sprintf("%s/issues/%d/timeline?per_page=100", root, r.PR), true, &timeline); err != nil {
		return nil, err
	}
	var out []RevertPR
	seen := map[int]bool{}
	for _, event := range timeline {
		if event.Event == "" {
			return nil, fmt.Errorf("incomplete GitHub timeline event")
		}
		issue := event.Source.Issue
		if event.Event != "cross-referenced" || issue.PullRequest == nil || issue.Number <= 0 || !strings.EqualFold(issue.RepositoryURL, "https://api.github.com/"+root) || !referencesRecord(issue.Body, r) || seen[issue.Number] {
			continue
		}
		seen[issue.Number] = true
		var response struct {
			RevertPR
			MergedFlag *bool `json:"merged"`
		}
		if err := read(g, fmt.Sprintf("%s/pulls/%d", root, issue.Number), false, &response); err != nil {
			return nil, err
		}
		if response.MergedFlag == nil {
			return nil, fmt.Errorf("incomplete GitHub revert PR")
		}
		pr := response.RevertPR
		pr.Merged = *response.MergedFlag
		if pr.Merged && (pr.MergedAt.IsZero() || pr.MergeCommitSHA == "" || pr.Base.Ref == "" || pr.Base.Repo.FullName == "") {
			return nil, fmt.Errorf("incomplete GitHub revert PR")
		}
		if !pr.linkedTo(r) {
			continue
		}
		var commits []struct {
			SHA string `json:"sha"`
		}
		if err := read(g, fmt.Sprintf("%s/pulls/%d/commits?per_page=100", root, issue.Number), true, &commits); err != nil {
			return nil, err
		}
		for _, c := range commits {
			if c.SHA == "" {
				return nil, fmt.Errorf("incomplete GitHub revert PR commit")
			}
			pr.CommitSHAs = append(pr.CommitSHAs, c.SHA)
		}
		out = append(out, pr)
	}
	return out, nil
}
