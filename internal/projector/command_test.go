package projector

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/store"
)

func TestRun(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		body    string
		code    int
		repos   []string
		issue   *int
		limit   int
		openErr error
		listErr error
		work    bool
	}{
		{name: "cli-missing-once", args: []string{"--config", "missing"}, code: 2},
		{name: "cli-invalid-issue", args: []string{"--issue", "abc"}, code: 2},
		{name: "cli-config-error", body: `{}`, code: 1},
		{name: "cli-outside-repo", args: []string{"--repo", "o/outside"}, code: 2},
		{name: "cli-disabled-repo", args: []string{"--repo", "o/disabled"}, code: 2},
		{name: "cli-identity-SUSHISOUP_RUNNER_ID-", openErr: &store.IdentityError{Reason: "missing identity"}, code: 1},
		{name: "cli-repo-filter", args: []string{"--repo", "o/r", "--repo", "o/r"}, repos: []string{"o/r"}, limit: 100},
		{name: "cli-issue-filter", args: []string{"--issue", "2"}, repos: []string{"o/r", "o/other"}, issue: new(2), limit: 100},
		{name: "cli-limit", args: []string{"--limit", "1"}, repos: []string{"o/r", "o/other"}, limit: 1},
		{name: "cli-limit-zero", args: []string{"--limit", "0"}, repos: []string{"o/r", "o/other"}, listErr: errors.New("limit must be a positive integer"), code: 1},
		{name: "cli-issue-zero", args: []string{"--issue", "0"}, repos: []string{"o/r", "o/other"}, issue: new(0), limit: 100, listErr: errors.New("github_issue_number must be a positive integer"), code: 1},
		{name: "cli-repo-no-matching-rows", args: []string{"--repo", "o/other"}, repos: []string{"o/other"}, limit: 100},
		{name: "cli-no-enabled-repositories", body: `{"repositories":[]}`, repos: []string{}, limit: 100},
		{name: "success-summary", repos: []string{"o/r", "o/other"}, limit: 100, work: true},
		{name: "failure-summary", repos: []string{"o/r", "o/other"}, limit: 100, work: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.json")
			body := tc.body
			if body == "" {
				body = `{"repositories":[{"full_name":"o/r","workspace_root":"/w","default_branch":"main"},{"full_name":"o/other","workspace_root":"/w","default_branch":"main"},{"full_name":"o/disabled","workspace_root":"/w","default_branch":"main","enabled":false}]}`
			}
			require.NoError(t, os.WriteFile(path, []byte(body), 0600))
			t.Setenv("PATH", dir) // JSON configuration never needs yq.
			s := NewMockStore(t)
			g := NewMockGitHub(t)
			opened := false
			d := Dependencies{Open: func(context.Context) (Store, store.Identity, error) {
				opened = true
				return s, store.Identity{Runner: "r", Machine: "m"}, tc.openErr
			}, GH: g, Now: func() time.Time { return time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC) }}
			if tc.repos != nil {
				s.EXPECT().Close().Once()
				runs := []store.Run{}
				r := store.Run{Repo: "o/r", Issue: 1, Status: "claimed", Runner: "r", Machine: "m"}
				if tc.work {
					runs = append(runs, r)
				}
				s.EXPECT().List(mock.Anything, tc.repos, tc.issue, tc.limit).Return(runs, tc.listErr).Once()
				if tc.work {
					s.EXPECT().Lock(mock.Anything, r).Return(nil).Once()
					s.EXPECT().Get(mock.Anything, r).Return(r, nil).Once()
					s.EXPECT().ProjectorIssueRuns(mock.Anything, r).Return([]store.Run{r}, nil).Once()
					s.EXPECT().Unlock(mock.Anything, r).Return(nil).Once()
					code := 0
					if tc.name == "failure-summary" {
						code = 1
						s.EXPECT().Attempted(mock.Anything, r).Return(nil).Once()
					} else {
						s.EXPECT().Reconciled(mock.Anything, r).Return(nil).Once()
					}
					g.EXPECT().Run([]string{"issue", "view", "1", "--repo", "o/r", "--json", "labels"}).Return(gh.Result{Out: `{"labels":[{"name":"status:in-progress"}]}`, Code: code}).Once()
				}
			}
			args := append([]string{"--config", path, "--once"}, tc.args...)
			if tc.name == "cli-missing-once" {
				args = tc.args
			}
			var out, errout bytes.Buffer
			require.Equal(t, tc.code, Run(args, d, &out, &errout))
			require.Empty(t, out.String())
			if tc.code == 0 {
				summary := "issue-label projector: succeeded=0 failed=0\n"
				if tc.work {
					summary = "issue-label projector: succeeded=1 failed=0\n"
					if tc.name == "failure-summary" {
						summary = "issue-label projector: succeeded=0 failed=1\n"
					}
				}
				require.Contains(t, errout.String(), summary)
			} else {
				require.NotContains(t, errout.String(), "issue-label projector: succeeded=")
				require.NotEmpty(t, errout.String())
			}
			require.Equal(t, tc.repos != nil || tc.openErr != nil, opened)
		})
	}
}
