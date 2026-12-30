package pmservice

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"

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

func TestExternalObservationAndResidualPublication(t *testing.T) {
	for _, tc := range []struct {
		name, text, reason string
		enabled            bool
		target             *int
	}{
		{name: "issues disabled", text: "Concrete observation", reason: "issues are disabled"},
		{name: "source URL", text: "https://github.com/upstream/project/issues/1", reason: "references the source"},
		{name: "qualified source", text: "Upstream/Project#1", reason: "references the source"},
		{name: "closing directive", text: "Fixed o/other#9", reason: "issue-closing keyword"},
		{name: "same number", text: "Concrete observation", reason: "targets the task number", target: new(1)},
		{name: "attributed", text: "Concrete observation", enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewMockGitHub(t)
			run := &store.PMRun{RunID: fixtureRunID(1), Repository: "o/r", SourceRepository: "upstream/project", Issue: 1}
			note := store.Observation{Summary: "Candidate", Location: "file:1", Concern: tc.text, Benefit: "Clear behavior", ExistingIssue: tc.target}
			db := NewMockStore(t)
			w := worker{db: db, d: Dependencies{GH: g}}
			capability := []string{"api", "--method", "GET", "repos/o/r", "--hostname", "github.com", "--jq", ".has_issues"}
			if tc.enabled {
				g.EXPECT().Run(capability).Return(gh.Result{Out: "true"}).Once()
				g.EXPECT().Run(mock.MatchedBy(func(args []string) bool {
					return len(args) == 10 && args[0] == "issue" && args[1] == "create" &&
						args[3] == "github.com/o/r" && strings.Contains(args[9], "run "+run.RunID)
				})).Return(gh.Result{}).Once()
				require.NoError(t, w.publishObservation(run, note))
				return
			}
			if tc.name == "issues disabled" {
				g.EXPECT().Run(capability).Return(gh.Result{Out: "false"}).Twice()
				require.NoError(t, w.publishObservation(run, note))
			} else {
				require.ErrorContains(t, w.publishObservation(run, note), tc.reason)
			}
			if tc.target != nil {
				return
			}
			finding := &store.ResidualIssue{Title: "Required residual", Description: tc.text}
			job := &store.PMStep{}
			db.EXPECT().PMResidualIssue(run, job, 0, store.RunEventResidualNotAttempted, "").Return(finding, nil).Once()
			_, err := w.createResidualIssue(run, job, "head", 0, finding)
			require.ErrorContains(t, err, tc.reason)
		})
	}
}

func TestExternalResidualIssueUsesWorkRepositoryAndRunID(t *testing.T) {
	root := t.TempDir()
	trace := filepath.Join(root, "argv")
	script := "#!/bin/sh\nprintf '%s\\0' \"$@\" > \"$ISSUE_TRACE\"\nprintf 'https://github.com/o/r/issues/44\\n'\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "gh"), []byte(script), 0700))
	db, g := NewMockStore(t), NewMockGitHub(t)
	run := &store.PMRun{RunID: fixtureRunID(1), Repository: "o/r", SourceRepository: "upstream/project", Issue: 1}
	job := &store.PMStep{}
	finding := &store.ResidualIssue{Title: "Required fix", Description: "A concrete defect"}
	filed := *finding
	filed.Number, filed.URL = 44, "https://github.com/o/r/issues/44"
	g.EXPECT().Run([]string{"api", "--method", "GET", "repos/o/r", "--hostname", "github.com", "--jq", ".has_issues"}).Return(gh.Result{Out: "true"}).Once()
	db.EXPECT().PMResidualIssue(run, job, 0, store.RunEventResidualFiled, filed.URL).Return(&filed, nil).Once()
	w := worker{db: db, d: Dependencies{GH: g, Environment: []string{"PATH=" + root, "ISSUE_TRACE=" + trace}}}
	result, err := w.createResidualIssue(run, job, "reviewed-head", 0, finding)
	require.NoError(t, err)
	require.Equal(t, &filed, result)
	raw, err := os.ReadFile(trace)
	require.NoError(t, err)
	args := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	require.Len(t, args, 10)
	require.Equal(t, []string{"issue", "create", "--repo", "github.com/o/r", "--label", "release-blocker", "--title", "Required fix", "--body"}, args[:9])
	require.Contains(t, args[9], "Task run "+run.RunID)
	require.NotContains(t, args[9], "Parent issue #1")
}
