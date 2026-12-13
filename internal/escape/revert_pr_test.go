package escape

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/store"
)

type replay struct {
	Original struct {
		Number   int       `json:"number"`
		MergedAt time.Time `json:"merged_at"`
		SHA      string    `json:"merge_commit_sha"`
	} `json:"original"`
	Timeline []json.RawMessage `json:"timeline"`
	Revert   RevertPR          `json:"revert"`
	Commits  []Commit          `json:"commits"`
}

func replays(t *testing.T) []replay {
	t.Helper()
	raw, err := os.ReadFile("testdata/github_reverts.json")
	require.NoError(t, err)
	var cases []replay
	require.NoError(t, json.Unmarshal(raw, &cases))
	return cases
}
func (f replay) record() store.EscapeRecord {
	return store.EscapeRecord{WorkRecordID: "work", Repo: "uuta/uuter-sandbox", PR: f.Original.Number, Issue: 8, BaseBranch: "main", MergeCommitSHA: f.Original.SHA, LandingSHAs: []string{f.Original.SHA}, MergedAt: f.Original.MergedAt, WindowEndsAt: f.Original.MergedAt.Add(7 * 24 * time.Hour)}
}

// Captured from sandbox PRs #10 (merge) and #13 (squash). Their actual
// GitHub Revert commit messages have no reversal marker; only the PR body does.
func TestGitHubRevertReplay(t *testing.T) {
	for _, f := range replays(t) {
		t.Run(fmt.Sprint(f.Original.Number), func(t *testing.T) {
			r := f.record()
			// Simulate a runner six seconds behind GitHub and an original title
			// containing #N, so the merge revert's branch commit looks like a follow-up.
			at := f.Revert.MergedAt.Add(-6 * time.Second)
			for i := range f.Commits {
				f.Commits[i].Commit.Message += fmt.Sprintf(" #%d", r.PR)
				f.Revert.CommitSHAs = append(f.Revert.CommitSHAs, f.Commits[i].SHA)
			}
			expected := []store.EscapeObservation{{Kind: "revert", EvidenceURL: "https://github.com/" + r.Repo + "/commit/" + f.Revert.MergeCommitSHA, EvidenceCommitSHA: &f.Revert.MergeCommitSHA}}
			require.Equal(t, expected, Detect(r, f.Commits, nil, f.Revert))
			s := NewMockStore(t)
			g := NewMockGitHub(t)
			s.EXPECT().EscapeRecords(mock.Anything, []string{r.Repo}).Return([]store.EscapeRecord{r}, nil).Twice()
			s.EXPECT().SaveEscapePass(mock.Anything, r.WorkRecordID, at, expected).Return(nil).Twice()
			g.EXPECT().Run(mock.MatchedBy(func(a []string) bool {
				return strings.Contains(a[3], "?per_page=100") && strings.Contains(a[3], "/compare/")
			})).Return(comparisonPages(f.Commits)).Twice()
			g.EXPECT().Run(mock.MatchedBy(func(a []string) bool { return strings.Contains(a[3], "/issues/8/events?") })).Return(result([][]Event{{}})).Twice()
			// The same cross-reference on two pages must only fetch/classify once.
			g.EXPECT().Run(mock.MatchedBy(func(a []string) bool { return strings.Contains(a[3], "/timeline?") })).Return(result([][]json.RawMessage{f.Timeline, f.Timeline})).Twice()
			prNumber := 10
			if r.PR == 12 {
				prNumber = 13
			}
			g.EXPECT().Run([]string{"api", "--method", "GET", fmt.Sprintf("repos/%s/pulls/%d", r.Repo, prNumber)}).Return(result(f.Revert)).Twice()
			g.EXPECT().Run([]string{"api", "--method", "GET", fmt.Sprintf("repos/%s/pulls/%d/commits?per_page=100", r.Repo, prNumber), "--paginate", "--slurp"}).Return(result([][]Commit{f.Commits[:1], f.Commits[1:]})).Twice()
			g.EXPECT().Run(mock.MatchedBy(func(a []string) bool { return strings.Contains(a[3], "/compare/") && len(a) == 4 })).Return(result(map[string]string{"status": "ahead"})).Twice()
			for range 2 {
				require.NoError(t, Once(context.Background(), s, g, []string{r.Repo}, func() time.Time { return at }, io.Discard))
			}
		})
	}
}
func TestLinkedRevertBoundariesAndExclusivity(t *testing.T) {
	f := replays(t)[0]
	r := f.record()
	for _, tc := range []struct {
		name   string
		modify func(*RevertPR)
	}{
		{"unmerged", func(p *RevertPR) { p.Merged = false }},
		{"before", func(p *RevertPR) { p.MergedAt = r.MergedAt.Add(-time.Second) }},
		{"at original merge", func(p *RevertPR) { p.MergedAt = r.MergedAt }},
		{"after window", func(p *RevertPR) { p.MergedAt = r.WindowEndsAt.Add(time.Second) }},
		{"other branch", func(p *RevertPR) { p.Base.Ref = "other" }},
		{"other repo", func(p *RevertPR) { p.Base.Repo.FullName = "other/repo" }},
		{"other PR", func(p *RevertPR) { p.Body = "Reverts uuta/uuter-sandbox#99" }},
		{"word only", func(p *RevertPR) { p.Body = "revert" }},
		{"no merge evidence", func(p *RevertPR) { p.MergeCommitSHA = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) { p := f.Revert; tc.modify(&p); require.Empty(t, Detect(r, nil, nil, p)) })
	}
	pr := f.Revert
	pr.MergedAt = r.WindowEndsAt
	require.Len(t, Detect(r, nil, nil, pr), 1)
	c := f.Commits[0]
	c.Commit.Message = fmt.Sprintf("Revert fix #%d", r.PR)
	// A linked revert merge commit mentioning the original PR is never follow_up.
	out := Detect(r, []Commit{c}, nil, f.Revert, f.Revert)
	require.Len(t, out, 1)
	require.Equal(t, "revert", out[0].Kind)
	c.Commit.Message = "Reverts " + r.Repo + fmt.Sprintf("#%d", r.PR)
	require.Len(t, Detect(r, []Commit{c}, nil, f.Revert), 1, "message and linked evidence for the same SHA deduplicate")
}
func ptrResult(r gh.Result) *gh.Result { return &r }

func TestLinkedRevertReadFailureSkipsFinalPass(t *testing.T) {
	f := replays(t)[0]
	r := f.record()
	for _, tc := range []struct {
		name     string
		timeline gh.Result
		pull     *gh.Result
		commits  *gh.Result
	}{
		{name: "timeline failure", timeline: gh.Result{Code: 1}},
		{name: "malformed timeline", timeline: gh.Result{Out: "[[{}]]"}},
		{name: "PR read failure", timeline: result([][]json.RawMessage{f.Timeline}), pull: &gh.Result{Code: 1}},
		{name: "missing PR merged fact", timeline: result([][]json.RawMessage{f.Timeline}), pull: &gh.Result{Out: "{}"}},
		{name: "missing PR landing fact", timeline: result([][]json.RawMessage{f.Timeline}), pull: &gh.Result{Out: `{"merged":true}`}},
		{name: "PR commits read failure", timeline: result([][]json.RawMessage{f.Timeline}), pull: ptrResult(result(f.Revert)), commits: &gh.Result{Code: 1}},
		{name: "malformed PR commits", timeline: result([][]json.RawMessage{f.Timeline}), pull: ptrResult(result(f.Revert)), commits: &gh.Result{Out: "[null]"}},
		{name: "missing PR commit SHA", timeline: result([][]json.RawMessage{f.Timeline}), pull: ptrResult(result(f.Revert)), commits: &gh.Result{Out: "[[{}]]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewMockStore(t)
			g := NewMockGitHub(t)
			s.EXPECT().EscapeRecords(mock.Anything, mock.Anything).Return([]store.EscapeRecord{r}, nil).Once()
			g.EXPECT().Run(mock.Anything).Return(comparisonPages(f.Commits)).Once()
			g.EXPECT().Run(mock.Anything).Return(result([][]Event{{}})).Once()
			g.EXPECT().Run(mock.Anything).Return(tc.timeline).Once()
			if tc.pull != nil {
				g.EXPECT().Run(mock.Anything).Return(*tc.pull).Once()
			}
			if tc.commits != nil {
				g.EXPECT().Run(mock.Anything).Return(*tc.commits).Once()
			}
			require.NoError(t, Once(context.Background(), s, g, nil, func() time.Time { return r.WindowEndsAt }, io.Discard))
			s.AssertNotCalled(t, "SaveEscapePass", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}
}
func TestTimelineFiltersNonCandidates(t *testing.T) {
	r := replays(t)[0].record()
	g := NewMockGitHub(t)
	// Issue references, foreign repositories and generic mentions are not evidence.
	timeline := []any{
		map[string]any{"event": "commented"},
		map[string]any{"event": "cross-referenced", "source": map[string]any{"issue": map[string]any{"number": 10, "body": "Reverts " + r.Repo + "#9", "repository_url": "https://api.github.com/repos/" + r.Repo}}},
		map[string]any{"event": "cross-referenced", "source": map[string]any{"issue": map[string]any{"number": 10, "body": "Reverts " + r.Repo + "#9", "repository_url": "https://api.github.com/repos/other/repo", "pull_request": map[string]any{}}}},
		map[string]any{"event": "cross-referenced", "source": map[string]any{"issue": map[string]any{"number": 10, "body": "related #9", "repository_url": "https://api.github.com/repos/" + r.Repo, "pull_request": map[string]any{}}}},
	}
	g.EXPECT().Run(mock.Anything).Return(result([][]any{timeline})).Once()
	out, err := linkedReverts(g, r)
	require.NoError(t, err)
	require.Empty(t, out)
}
