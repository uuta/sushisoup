package pmservice

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func TestFileObservation(t *testing.T) {
	note := func(extra ...any) *pyjson.Object {
		return pyjson.O(append([]any{"summary", "Merge duplicate parsers", "location", "internal/a/a.go parse()", "concern", "two copies drift", "benefit", "one owner"}, extra...)...)
	}
	points := "- Location: internal/a/a.go parse()\n- Concern: two copies drift\n- Benefit: one owner"
	create := []string{"issue", "create", "--repo", "o/r", "--title", "Merge duplicate parsers", "--label", "observation", "--body", points + "\n\nNoticed by the sushisoup Engineer while working on #1. Not queued for sushisoup; the owner decides whether to adopt it."}
	view := []string{"issue", "view", "4", "--repo", "o/r", "--json", "state,labels"}
	comment := []string{"issue", "comment", "4", "--repo", "o/r", "--body", "Noticed again by the sushisoup Engineer while working on #1: Merge duplicate parsers\n\n" + points}
	type call struct {
		args   []string
		result gh.Result
	}
	for _, tc := range []struct {
		name     string
		reserved *pyjson.Object
		err      error
		calls    []call
		warn     string
	}{
		{name: "none"},
		{name: "reserve-failed", err: errors.New("db down"), warn: "WARN: observation for o/r#1 not filed"},
		{name: "create", reserved: pyjson.O("submission_id", "s1", "observation", note()), calls: []call{{create, gh.Result{}}}},
		{name: "comment", reserved: pyjson.O("submission_id", "s1", "observation", note("existing_issue", 4)), calls: []call{{view, gh.Result{Out: `{"state":"OPEN","labels":[{"name":"bug"},{"name":"observation"}]}`}}, {comment, gh.Result{}}}},
		{name: "comment-closed-target", reserved: pyjson.O("submission_id", "s1", "observation", note("existing_issue", 4)), calls: []call{{view, gh.Result{Out: `{"state":"CLOSED","labels":[{"name":"observation"}]}`}}}, warn: "not retried: existing_issue #4 is not an open observation Issue"},
		{name: "comment-unlabeled-target", reserved: pyjson.O("submission_id", "s1", "observation", note("existing_issue", 4)), calls: []call{{view, gh.Result{Out: `{"state":"OPEN","labels":[{"name":"status:ready"}]}`}}}, warn: "not retried: existing_issue #4 is not an open observation Issue"},
		{name: "comment-target-unreadable", reserved: pyjson.O("submission_id", "s1", "observation", note("existing_issue", 4)), calls: []call{{view, gh.Result{Code: 1, Err: "not found"}}}, warn: "not retried: gh exited 1"},
		{name: "write-failed", reserved: pyjson.O("submission_id", "s1", "observation", note()), calls: []call{{create, gh.Result{Code: 1, Err: "no label"}}}, warn: "WARN: observation from submission s1 for o/r#1 not filed; not retried: gh exited 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, g := NewMockStore(t), NewMockGitHub(t)
			run := pyjson.O("repository_full_name", "o/r", "github_issue_number", 1, "metadata", pyjson.O("orchestration_generation", "gen"))
			db.EXPECT().ReserveObservation(fixtureRunID(1), "gen").Return(fixtureRow[store.ReservedObservation](t, tc.reserved), tc.err).Once()
			for _, c := range tc.calls {
				g.EXPECT().Run(c.args).Return(c.result).Once()
			}
			var errout bytes.Buffer
			w := worker{db: db, errout: &errout, d: Dependencies{GH: g}}
			w.fileObservation(fixtureRow[store.PMRun](t, run))
			if tc.warn == "" {
				require.Empty(t, errout.String())
			} else {
				require.Contains(t, errout.String(), tc.warn)
			}
		})
	}
}

func TestExternalIssuesDisabledAndSameNumberObservation(t *testing.T) {
	run := fixtureRow[store.PMRun](t, pyjson.O("repository_full_name", "o/r", "github_issue_number", 1, "source_repository", "upstream/tool", "metadata", pyjson.O("orchestration_generation", "gen")))
	db, g := NewMockStore(t), NewMockGitHub(t)
	note := store.Observation{Summary: "Owner decision recorded", ExistingIssue: new(1)}
	w := worker{db: db, d: Dependencies{GH: g}}
	require.ErrorContains(t, w.publishObservation(run, note), "same-number")
	require.Empty(t, g.Calls)
	repoSettings := []string{"api", "repos/o/r", "--hostname", "github.com", "--jq", ".has_issues"}
	g.EXPECT().Run(repoSettings).Return(gh.Result{Out: "false"}).Twice()
	note.ExistingIssue = nil
	db.EXPECT().ReserveObservation(run.RunID, "gen").Return(&store.ReservedObservation{Observation: note}, nil).Once()
	w.fileObservation(run)
	job := &store.PMStep{Input: fixtureJSON(t, pyjson.O("review_status", "residual"))}
	_, err := w.fileResidualIssues(run, job, "head")
	require.Equal(t, "work_repository_issues_disabled", errorCode(err))
	require.Len(t, g.Calls, 2, "both paths read repository settings without touching either issue")
}

func TestExternalObservationFilesWithoutIssueDiscovery(t *testing.T) {
	run := fixtureRow[store.PMRun](t, pyjson.O("repository_full_name", "o/r", "github_issue_number", 1,
		"source_repository", "upstream/tool", "metadata", pyjson.O("orchestration_generation", "gen")))
	db, g := NewMockStore(t), NewMockGitHub(t)
	note := store.Observation{Summary: "Owner decision recorded", Location: "file.go", Concern: "duplicate steps", Benefit: "one owner"}
	db.EXPECT().ReserveObservation(run.RunID, "gen").Return(&store.ReservedObservation{Observation: note}, nil).Once()
	settings := g.EXPECT().Run([]string{"api", "repos/o/r", "--hostname", "github.com", "--jq", ".has_issues"}).
		Return(gh.Result{Out: "true"}).Once()
	body := "- Location: file.go\n- Concern: duplicate steps\n- Benefit: one owner\n\n" +
		"Noticed by the sushisoup Engineer while working on run " + run.RunID + ". Not queued for sushisoup; the owner decides whether to adopt it."
	g.EXPECT().Run([]string{"issue", "create", "--repo", "github.com/o/r", "--title", note.Summary, "--label", "observation", "--body", body}).
		Return(gh.Result{}).Once().NotBefore(settings)
	var errout bytes.Buffer
	w := worker{db: db, errout: &errout, d: Dependencies{GH: g}}
	w.fileObservation(run)
	require.Empty(t, errout.String())
}
