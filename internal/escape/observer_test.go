package escape

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/store"
)

func result(v any) gh.Result { raw, _ := json.Marshal(v); return gh.Result{Out: string(raw)} }
func comparisonPages(pages ...[]Commit) gh.Result {
	var out []map[string]any
	for _, commits := range pages {
		out = append(out, map[string]any{"commits": commits})
	}
	return result(out)
}
func expectReads(g *MockGitHub, r store.EscapeRecord, at time.Time, status string) {
	g.EXPECT().Run([]string{"api", "--method", "GET", "repos/o/r/compare/" + r.MergeCommitSHA + "...release%2Fv1?per_page=100", "--paginate", "--slurp"}).Return(comparisonPages(
		[]Commit{fixtureCommit("fix #34", r.WindowEndsAt.Add(time.Hour))},
		[]Commit{fixtureCommit("Reverts o/r#34", r.MergedAt.Add(-2*time.Second))},
	)).Once()
	if store.HasWritableTaskIssue(r.SourceRepository) {
		g.EXPECT().Run([]string{"api", "--method", "GET", "repos/o/r/issues/12/events?per_page=100", "--paginate", "--slurp"}).Return(result([][]Event{{}, {{Event: "reopened", URL: "event-url", CreatedAt: r.MergedAt.Add(time.Hour)}}})).Once()
	}
	g.EXPECT().Run([]string{"api", "--method", "GET", "repos/o/r/issues/34/timeline?per_page=100", "--paginate", "--slurp"}).Return(result([][]any{{}})).Once()
	for _, sha := range r.LandingSHAs {
		g.EXPECT().Run([]string{"api", "--method", "GET", "repos/o/r/compare/" + sha + "...release%2Fv1"}).Return(result(map[string]string{"status": status, "html_url": "compare/" + sha})).Once()
	}
}
func TestFinalPass(t *testing.T) {
	r := fixtureRecord()
	at := r.WindowEndsAt.Add(time.Hour)
	for _, status := range []string{"behind", "diverged", "ahead", "identical"} {
		t.Run(status, func(t *testing.T) {
			s := NewMockStore(t)
			g := NewMockGitHub(t)
			expectReads(g, r, at, status)
			s.EXPECT().EscapeRecords(mock.Anything, []string{"o/r"}).Return([]store.EscapeRecord{r}, nil).Once()
			s.EXPECT().SaveEscapePass(mock.Anything, r.WorkRecordID, at, mock.MatchedBy(func(o []store.EscapeObservation) bool {
				n := 2
				if Dropped(status) {
					n = 4
				}
				return len(o) == n && o[0].Kind == "revert" && o[1].Kind == "issue_reopened"
			})).Return(nil).Once()
			require.NoError(t, Once(context.Background(), s, g, []string{"o/r"}, func() time.Time { return at }, io.Discard))
		})
	}
}
func TestFailedReadKeepsFinalWindowOpenAndContinues(t *testing.T) {
	for _, response := range []gh.Result{{Code: 1, Err: "HTTP 404"}, {Code: 1, Err: "secret"}, {Out: "null"}, {Out: "[null]"}, {Out: "[[{}]]"}, {Out: "[{}]"}, {Out: `[{"commits":null}]`}, {Out: `[{"commits":[{}]}]`}} {
		t.Run(response.Out+response.Err, func(t *testing.T) {
			s := NewMockStore(t)
			g := NewMockGitHub(t)
			r := fixtureRecord()
			s.EXPECT().EscapeRecords(mock.Anything, mock.Anything).Return([]store.EscapeRecord{r, r}, nil).Once()
			g.EXPECT().Run(mock.Anything).Return(response).Twice()
			var log bytes.Buffer
			require.NoError(t, Once(context.Background(), s, g, nil, func() time.Time { return r.WindowEndsAt }, &log))
			require.Contains(t, log.String(), "WARN:")
			require.NotContains(t, log.String(), "secret")
			s.AssertNotCalled(t, "SaveEscapePass", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}
}
func TestComparisonFailureDiscardsPartialEvidence(t *testing.T) {
	r := fixtureRecord()
	g := NewMockGitHub(t)
	g.EXPECT().Run(mock.Anything).Return(comparisonPages([]Commit{fixtureCommit("fix #34", r.MergedAt.Add(time.Hour))})).Once()
	g.EXPECT().Run(mock.Anything).Return(result([][]Event{{}})).Once()
	g.EXPECT().Run(mock.Anything).Return(result([][]any{{}})).Once()
	g.EXPECT().Run(mock.Anything).Return(gh.Result{Code: 1, Err: "HTTP 404"}).Once()
	out, err := observe(g, r)
	require.ErrorContains(t, err, "404")
	require.Nil(t, out)
}
func TestCommand(t *testing.T) {
	for _, args := range [][]string{nil, {"--once"}, {"--config", "x"}, {"--unknown"}} {
		require.Equal(t, 2, Run(args, Dependencies{}, io.Discard, io.Discard))
	}
	require.Equal(t, 0, Run([]string{"--help"}, Dependencies{}, io.Discard, io.Discard))
	path := filepath.Join(t.TempDir(), "repos.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"repositories":[{"full_name":"o/r","workspace_root":"/w","default_branch":"main","enabled":true}]}`), 0600))
	s := NewMockStore(t)
	s.EXPECT().EscapeRecords(mock.Anything, []string{"o/r"}).Return(nil, nil).Once()
	s.EXPECT().Close().Once()
	d := Dependencies{Open: func(context.Context) (Store, error) { return s, nil }}
	require.Equal(t, 0, Run([]string{"--config", path, "--once"}, d, io.Discard, io.Discard))
	d.Open = func(context.Context) (Store, error) { return nil, errors.New("secret") }
	var log bytes.Buffer
	require.Equal(t, 1, Run([]string{"--config", path, "--once"}, d, io.Discard, &log))
	require.NotContains(t, log.String(), "secret")
}

func TestFailedFinalPassRetriesNextCycle(t *testing.T) {
	r := fixtureRecord()
	at := r.WindowEndsAt.Add(time.Hour)
	s := NewMockStore(t)
	g := NewMockGitHub(t)
	s.EXPECT().EscapeRecords(mock.Anything, []string{"o/r"}).Return([]store.EscapeRecord{r}, nil).Twice()
	g.EXPECT().Run(mock.Anything).Return(gh.Result{Code: 1}).Once()
	require.NoError(t, Once(context.Background(), s, g, []string{"o/r"}, func() time.Time { return at }, io.Discard))
	s.AssertNotCalled(t, "SaveEscapePass", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	expectReads(g, r, at, "ahead")
	s.EXPECT().SaveEscapePass(mock.Anything, r.WorkRecordID, at, mock.Anything).Return(nil).Once()
	require.NoError(t, Once(context.Background(), s, g, []string{"o/r"}, func() time.Time { return at }, io.Discard))
}

// Comparison metadata includes ancestors, but only its commits array contains
// commits reachable from the base branch and not reachable from the merge SHA.
func TestComparisonDoesNotExamineAncestors(t *testing.T) {
	r := fixtureRecord()
	for _, date := range []time.Time{r.MergedAt.Add(-time.Hour), r.MergedAt.Add(time.Hour), r.WindowEndsAt.Add(time.Hour)} {
		t.Run(date.String(), func(t *testing.T) {
			g := NewMockGitHub(t)
			ancestor := fixtureCommit("Reverts o/r#34", date)
			g.EXPECT().Run([]string{"api", "--method", "GET", "repos/o/r/compare/" + r.MergeCommitSHA + "...release%2Fv1?per_page=100", "--paginate", "--slurp"}).Return(result([]map[string]any{{
				"base_commit": ancestor, "merge_base_commit": ancestor, "commits": []Commit{},
			}})).Once()
			g.EXPECT().Run([]string{"api", "--method", "GET", "repos/o/r/issues/12/events?per_page=100", "--paginate", "--slurp"}).Return(result([][]Event{{}})).Once()
			g.EXPECT().Run([]string{"api", "--method", "GET", "repos/o/r/issues/34/timeline?per_page=100", "--paginate", "--slurp"}).Return(result([][]any{{}})).Once()
			for _, sha := range r.LandingSHAs {
				g.EXPECT().Run([]string{"api", "--method", "GET", "repos/o/r/compare/" + sha + "...release%2Fv1"}).Return(result(map[string]string{"status": "ahead"})).Once()
			}
			out, err := observe(g, r)
			require.NoError(t, err)
			require.Empty(t, out)
		})
	}
}

func TestExternalEscapeObservationReadsWorkPRWithoutTaskIssue(t *testing.T) {
	r := fixtureRecord()
	r.SourceRepository = "upstream/project"
	g := NewMockGitHub(t)
	at := r.WindowEndsAt.Add(time.Hour)
	expectReads(g, r, at, "ahead")
	observations, err := observe(g, r)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	require.Equal(t, "revert", observations[0].Kind)
}
