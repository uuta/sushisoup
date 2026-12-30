package agentrun

import (
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestCancelArguments(t *testing.T) {
	for _, args := range [][]string{
		{"--reason", "inspected"},
		{"--run", testRunID},
		{"--run", testRunID, "--reason", "\u3000"},
		{"--run", "invalid", "--reason", "inspected"},
		{"--repo", "o/r", "--issue", "1", "--reason", "inspected"},
	} {
		code, _, errout := runOwner(t, "cancel", args, Dependencies{Open: func(bool) (Store, error) {
			t.Fatal("invalid arguments opened DB")
			return nil, nil
		}})
		require.Equal(t, 2, code)
		require.Contains(t, errout, "usage: sushisoup cancel")
	}
}

func TestCancelCommand(t *testing.T) {
	for _, tc := range []struct {
		name string
		pr   gh.Result
		code int
		want string
	}{
		{"closed PR", gh.Result{Out: "closed\n"}, 0, "run " + testRunID + " cancelled by operator; its worktree and branch stay on disk\n"},
		{"open PR", gh.Result{Out: "open\n"}, 2, "PR o/r#7 is open"},
		{"unreadable PR", gh.Result{Code: 1, Out: "closed"}, 1, "could not verify the state of PR o/r#7"},
		{"unexpected PR state", gh.Result{Out: "unknown"}, 1, "could not verify the state of PR o/r#7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, d := ownerDB(t, true)
			github := NewMockGitHub(t)
			d.GH = github
			db.EXPECT().CommandCancel(testRunID, "operator", "inspected", mock.Anything).
				RunAndReturn(func(_, _, _ string, verify func(string, int) error) error { return verify("o/r", 7) }).Once()
			github.EXPECT().Run([]string{"api", "repos/o/r/pulls/7", "--hostname", gh.ResidualHost, "--jq", ".state"}).Return(tc.pr).Once()
			github.EXPECT().Run([]string{"api", "user", "--hostname", gh.ResidualHost, "--jq", ".login"}).Return(gh.Result{Out: "operator\n"}).Once()
			code, out, errout := runOwner(t, "cancel", []string{"--run", testRunID, "--reason", "inspected"}, d)
			require.Equal(t, tc.code, code)
			if code == 0 {
				require.Equal(t, tc.want, out)
				require.Empty(t, errout)
			} else {
				require.Empty(t, out)
				require.Contains(t, errout, tc.want)
			}
		})
	}
}

func TestCancelUnidentifiedActor(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		class         reviewprotocol.Class
		code          int
	}{
		{"task issue", "run has a task issue; close its issue instead", reviewprotocol.ClassValueError, 2},
		{"other status", "run is reviewing; use mark-blocked first", reviewprotocol.ClassValueError, 2},
		{"eligible run", "could not identify the authenticated GitHub user", reviewprotocol.ClassRuntimeError, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, d := ownerDB(t, true)
			github := NewMockGitHub(t)
			d.GH = github
			github.EXPECT().Run([]string{"api", "user", "--hostname", gh.ResidualHost, "--jq", ".login"}).
				Return(gh.Result{Code: 1}).Once()
			db.EXPECT().CommandCancel(testRunID, "", "inspected", mock.Anything).
				Return(reviewprotocol.NewError(tc.class, tc.message)).Once()
			code, out, errout := runOwner(t, "cancel", []string{"--run", testRunID, "--reason", "inspected"}, d)
			require.Equal(t, tc.code, code)
			require.Empty(t, out)
			require.Contains(t, errout, tc.message)
		})
	}
}
