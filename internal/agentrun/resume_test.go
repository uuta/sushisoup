package agentrun

import (
	"fmt"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/store"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestResumeArguments(t *testing.T) {
	for _, args := range [][]string{{}, {"o/r"}, {"o/r#0"}, {"o/r#-1"}, {"o/r#bad"}, {"o/r#1", "extra"}, {"-o/r#1"}, {"o/r#1", "--reset-fix-rounds=true"}, {"o/r#1", "--reason"}, {"o/r#1", "--reason=\u3000"}, {"o/r#1", "--unknown"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			code, _, errout := runOwner(t, "resume", args, Dependencies{Open: func(bool) (Store, error) { t.Fatal("invalid arguments opened DB"); return nil, nil }})
			require.Equal(t, 2, code)
			require.Contains(t, errout, "usage: sushisoup resume")
		})
	}
}

func TestResumeCommand(t *testing.T) {
	for _, kind := range []string{"success", "residual-preview", "cancelled", "reset", "default-reason", "auth-failure", "empty-actor", "invalid-actor", "store-failure", "comment-failure"} {
		t.Run(kind, func(t *testing.T) {
			db, d := ownerDB(t, true)
			github := NewMockGitHub(t)
			d.GH = github
			actor := gh.Result{Out: "operator\n"}
			switch kind {
			case "auth-failure":
				actor = gh.Result{Code: 1}
			case "empty-actor":
				actor = gh.Result{}
			case "invalid-actor":
				actor.Out = "operator\ninvalid"
			}
			identity := github.EXPECT().Run([]string{"api", "user", "--hostname", gh.ResidualHost, "--jq", ".login"}).Return(actor).Once()
			args := []string{"o/r#1", "--reason", "Inspected owner's block\n~~~"}
			reason := args[2]
			if kind == "reset" {
				args = append(args, "--reset-fix-rounds")
			}
			if kind == "default-reason" {
				args = args[:1]
				reason = "Owner requested resumption after investigating the stop."
			}
			want := 1
			next := "ready"
			if kind == "residual-preview" {
				next = "reviewing"
			}
			if !strings.Contains(kind, "actor") && kind != "auth-failure" {
				status := "blocked"
				if kind == "cancelled" {
					status = "cancelled"
				}
				read := db.EXPECT().ReadPMRun(testRunID).Return(fixtureRow[store.PMRun](t, pyjson.O("status", status)), nil).Once().NotBefore(identity)
				checked := github.EXPECT().Run([]string{"issue", "view", "1", "--repo", "github.com/o/r", "--json", "state"}).Return(gh.Result{Out: `{"state":"OPEN"}`}).Once().NotBefore(read)
				event := pyjson.O("previous_status", status, "actor", "operator", "resumed_at", "2026-11-08T00:00:00Z", "reason", reason, "reset_fix_rounds", kind == "reset")
				var storeErr error
				if kind == "store-failure" {
					storeErr = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "expected exactly one blocked run")
				}
				resumed := fixtureResume(t, event)
				resumed.Status = next
				transition := db.EXPECT().CommandResume(testRunID, kind == "reset", "operator", reason).Return(resumed, storeErr).Once().NotBefore(checked)
				if storeErr == nil {
					raw, err := pyjson.Encode(event, pyjson.Unicode)
					require.NoError(t, err)
					result := gh.Result{}
					if kind == "comment-failure" {
						result.Code = 1
					} else {
						want = 0
					}
					github.EXPECT().Run(mock.MatchedBy(func(a []string) bool {
						return len(a) == 7 && strings.Join(a[:6], " ") == "issue comment 1 --repo github.com/o/r --body" && strings.Contains(a[6], string(raw)) && strings.Contains(a[6], status+" → "+next)
					})).Return(result).Once().NotBefore(transition)
				}
			}
			code, out, errout := runOwner(t, "resume", args, d)
			require.Equal(t, want, code)
			switch kind {
			case "auth-failure", "empty-actor", "invalid-actor":
				require.Contains(t, errout, "nothing was resumed")
			case "store-failure":
				require.Contains(t, errout, "expected exactly one blocked run")
			case "comment-failure":
				require.Contains(t, errout, "resumed and audit saved")
				require.Contains(t, errout, "do not repeat resume")
				require.Contains(t, errout, `"resumed_at": "2026-11-08T00:00:00Z"`)
			default:
				require.Contains(t, out, "status="+next+"; resumed by operator at 2026-11-08T00:00:00Z")
				require.Empty(t, errout)
			}
		})
	}
}

func TestResumeExternalEligibility(t *testing.T) {
	for _, status := range []string{"blocked", "cancelled"} {
		for _, kind := range []string{"closed-issue", "issue-read-failed", "issue-malformed"} {
			t.Run(status+"/"+kind, func(t *testing.T) {
				db, d := ownerDB(t, true)
				github := NewMockGitHub(t)
				d.GH = github
				github.EXPECT().Run([]string{"api", "user", "--hostname", gh.ResidualHost, "--jq", ".login"}).Return(gh.Result{Out: "owner"}).Once()
				db.EXPECT().ReadPMRun(testRunID).Return(fixtureRow[store.PMRun](t, pyjson.O("status", status)), nil).Once()
				issue := gh.Result{Out: `{"state":"CLOSED"}`}
				switch kind {
				case "issue-read-failed":
					issue.Code = 1
				case "issue-malformed":
					issue.Out = `{}`
				}
				github.EXPECT().Run([]string{"issue", "view", "1", "--repo", "github.com/o/r", "--json", "state"}).Return(issue).Once()
				code, _, errout := runOwner(t, "resume", []string{"o/r#1", "--reason", "inspected"}, d)
				require.Equal(t, 1, code)
				require.Contains(t, errout, "nothing was resumed")
				if kind == "closed-issue" {
					require.Contains(t, errout, "reopen")
				}
			})
		}
	}
}

func TestResumePRPolicy(t *testing.T) {
	for _, status := range []string{"blocked", "cancelled"} {
		for _, reset := range []bool{false, true} {
			t.Run(status+"/reset="+fmt.Sprint(reset), func(t *testing.T) {
				db, d := ownerDB(t, true)
				github := NewMockGitHub(t)
				d.GH = github
				github.EXPECT().Run([]string{"api", "user", "--hostname", gh.ResidualHost, "--jq", ".login"}).Return(gh.Result{Out: "owner"}).Once()
				db.EXPECT().ReadPMRun(testRunID).Return(fixtureRow[store.PMRun](t, pyjson.O("status", status, "pr_number", 7)), nil).Once()
				if status == "blocked" {
					github.EXPECT().Run([]string{"issue", "view", "1", "--repo", "github.com/o/r", "--json", "state"}).Return(gh.Result{Out: `{"state":"OPEN"}`}).Once()
					db.EXPECT().CommandResume(testRunID, reset, "owner", "inspected").Return(fixtureResume(t, pyjson.O("previous_status", status)), nil).Once()
					github.EXPECT().Run(mock.MatchedBy(func(a []string) bool { return a[0] == "issue" && a[1] == "comment" })).Return(gh.Result{}).Once()
				}
				args := []string{"o/r#1", "--reason", "inspected"}
				if reset {
					args = append(args, "--reset-fix-rounds")
				}
				code, _, errout := runOwner(t, "resume", args, d)
				if status == "blocked" {
					require.Zero(t, code, errout)
				} else {
					require.Equal(t, 1, code)
					require.Contains(t, errout, "create a new Issue")
					require.Contains(t, errout, "nothing was resumed")
				}
			})
		}
	}
}

func TestExternalBlockedAndResumeKeepBothIssuesUntouched(t *testing.T) {
	db, d := ownerDB(t, true)
	g := NewMockGitHub(t)
	d.GH = g
	row := fixtureRow[store.PMRun](t, pyjson.O("run_id", testRunID, "status", "blocked", "source_repository", "upstream/tool", "block_reason", "waiting for owner"))
	n := runnotify.Notifier{GH: g.Run}
	require.NoError(t, n.CommentBlocked("o/r", 1, testRunID, row.BlockReason, row.TaskSource))
	g.EXPECT().Run([]string{"api", "user", "--hostname", gh.ResidualHost, "--jq", ".login"}).Return(gh.Result{Out: "operator"}).Once()
	db.EXPECT().ReadPMRun(testRunID).Return(row, nil).Once()
	db.EXPECT().CommandResume(testRunID, false, "operator", "inspected").Return(&store.ResumeResult{Status: "ready"}, nil).Once()
	code, out, stderr := runOwner(t, "resume", []string{"--run", testRunID, "--reason", "inspected"}, d)
	require.Zero(t, code, stderr)
	require.Contains(t, out, testRunID)
	require.Contains(t, out, "status=ready")
	require.Len(t, g.Calls, 1, "the only GitHub call is actor identification")
}
