package agentrun

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestCancelArguments(t *testing.T) {
	d := Dependencies{
		setup: func() (Dependencies, bool) { t.Fatal("unexpected setup"); return Dependencies{}, false },
		Open:  func(bool) (Store, error) { t.Fatal("unexpected database open"); return nil, nil },
		GH:    NewMockGitHub(t),
	}
	code, out, stderr := runOwner(t, "cancel", []string{"--help"}, d)
	require.Zero(t, code)
	require.Equal(t, "usage: sushisoup cancel --run <id> --reason '<text>'\n", out)
	require.Empty(t, stderr)
	valid := []string{"--run", testRunID, "--reason", "inspected"}
	for _, args := range [][]string{
		{"--reason", "inspected"}, {"--run", "bad", "--reason", "inspected"},
		{"--run", testRunID}, {"--run", testRunID, "--reason="}, {"--run", testRunID, "--reason=\u3000"},
		append(append([]string{}, valid...), "o/r#1"),
		append(append([]string{}, valid...), "--repo=o/r"),
		append(append([]string{}, valid...), "--issue=1"),
	} {
		code, out, stderr := runOwner(t, "cancel", args, d)
		require.Equal(t, 2, code, "%v", args)
		require.Empty(t, out)
		require.Contains(t, stderr, "usage: sushisoup cancel")
	}
}

func TestCancelCommand(t *testing.T) {
	for _, tc := range []struct {
		name, diagnostic string
		code             int
		pr               *gh.Result
	}{
		{name: "no PR"},
		{name: "closed PR", pr: &gh.Result{Out: `{"state":"closed"}`}},
		{name: "open PR", pr: &gh.Result{Out: `{"state":"open"}`}, code: 2, diagnostic: "work/fork#17 is open"},
		{name: "failed PR read", pr: &gh.Result{Code: 1, Out: `{"state":"closed"}`}, code: 1, diagnostic: "could not verify PR work/fork#17 state"},
		{name: "unrecognized PR state", pr: &gh.Result{Out: `{"state":"merged"}`}, code: 1, diagnostic: "could not verify PR work/fork#17 state"},
		{name: "malformed PR state", pr: &gh.Result{Out: `{"state":[]}`}, code: 1, diagnostic: "could not verify PR work/fork#17 state"},
		{name: "failed actor lookup", code: 1, diagnostic: "could not identify the authenticated GitHub user"},
		{name: "malformed actor", code: 1, diagnostic: "could not identify the authenticated GitHub user"},
		{name: "unknown run", code: 1, diagnostic: "agent run must already be claimed"},
		{name: "commit failure", code: 1, diagnostic: "fixture commit failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := NewMockStore(t)
			db.EXPECT().Close().Once()
			github := NewMockGitHub(t)
			d := Dependencies{GH: github, Open: func(owner bool) (Store, error) {
				require.True(t, owner)
				return db, nil
			}}
			actor := gh.Result{Out: "operator\n"}
			switch tc.name {
			case "failed actor lookup":
				actor.Code = 1
			case "malformed actor":
				actor.Out = `{"login":"operator"}`
			}
			identity := github.EXPECT().Run([]string{"api", "user", "--hostname", gh.ResidualHost, "--jq", ".login"}).Return(actor).Once()
			if tc.pr != nil {
				github.EXPECT().Run([]string{"api", "repos/work/fork/pulls/17", "--hostname", gh.ResidualHost}).Return(*tc.pr).Once().NotBefore(identity)
			}
			if actor.Code == 0 && actor.Out == "operator\n" {
				db.EXPECT().CommandCancel(testRunID, "operator", "Work is no longer needed", mock.Anything).
					RunAndReturn(func(_, _, _ string, checkPR func(string, int) error) error {
						switch {
						case tc.pr != nil:
							return checkPR("work/fork", 17)
						case tc.name == "unknown run":
							return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "agent run must already be claimed by the launcher")
						case tc.name == "commit failure":
							return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "fixture commit failed")
						default:
							return nil
						}
					}).Once().NotBefore(identity)
			}
			code, out, stderr := runOwner(t, "cancel", []string{"--run", testRunID, "--reason", "Work is no longer needed"}, d)
			require.Equal(t, tc.code, code, stderr)
			if tc.code == 0 {
				require.Equal(t, fmt.Sprintf("run %s cancelled by operator; its worktree and branch stay on disk\n", testRunID), out)
				require.Empty(t, stderr)
			} else {
				require.Empty(t, out)
				require.Contains(t, stderr, tc.diagnostic)
			}
		})
	}
}
