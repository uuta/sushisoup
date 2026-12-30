package agentrun

import (
	"fmt"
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
				github.EXPECT().Run([]string{"issue", "view", "1", "--repo", "github.com/o/r", "--json", "state"}).Return(gh.Result{Out: `{"state":"OPEN"}`}).Once()
				event := pyjson.O("previous_status", status, "actor", "operator", "resumed_at", "2026-11-08T00:00:00Z", "reason", reason, "reset_fix_rounds", kind == "reset")
				var storeErr error
				if kind == "store-failure" {
					storeErr = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "expected exactly one blocked run")
				}
				resumed := fixtureResume(t, event)
				resumed.Status = next
				transition := db.EXPECT().CommandResume("selected-run", kind == "reset", "operator", reason, mock.Anything).RunAndReturn(func(_ string, _ bool, _, _ string, verify func(*store.PMRun) error) (*store.ResumeResult, error) {
					require.NoError(t, verify(&store.PMRun{Status: status}))
					return resumed, storeErr
				}).Once().NotBefore(identity)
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
				db.EXPECT().CommandResume("selected-run", false, "owner", "inspected", mock.Anything).RunAndReturn(func(_ string, _ bool, _, _ string, verify func(*store.PMRun) error) (*store.ResumeResult, error) {
					return nil, verify(&store.PMRun{Status: status})
				}).Once()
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
				db.EXPECT().CommandResume("selected-run", reset, "owner", "inspected", mock.Anything).
					RunAndReturn(func(_ string, _ bool, _, _ string, verify func(*store.PMRun) error) (*store.ResumeResult, error) {
						if err := verify(&store.PMRun{Status: status, PRNumber: new(7)}); err != nil {
							return nil, err
						}
						return fixtureResume(t, pyjson.O("previous_status", status)), nil
					}).Once()
				if status == "blocked" {
					github.EXPECT().Run([]string{"issue", "view", "1", "--repo", "github.com/o/r", "--json", "state"}).Return(gh.Result{Out: `{"state":"OPEN"}`}).Once()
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

func TestResumeRunSelector(t *testing.T) {
	a := store.LauncherRun{ID: "11111111-1111-4111-8111-111111111111", Run: store.Run{Repo: "o/r", Issue: 1, Status: "blocked"}, Parent: "main", Branch: "feat/1"}
	b := store.LauncherRun{ID: "22222222-2222-4222-8222-222222222222", Run: store.Run{Repo: "o/r", Issue: 1, Status: "done"}, Parent: "develop", Branch: "feat/1-22222222"}
	for _, tc := range []struct {
		name, selector, repo string
		issue                int
		args                 []string
		err                  error
	}{
		{"ambiguous before eligibility", "", "o/r", 1, []string{"o/r#1"}, store.AmbiguousRuns("o/r", 1, []store.LauncherRun{a, b})},
		{"foreign issue", a.ID, "o/r", 2, []string{"o/r#2", "--run", a.ID}, fmt.Errorf("the supplied run does not belong to the supplied issue")},
		{"resume hint", a.ID, "", 0, []string{"--run", a.ID, "--reason", "Block investigated; safe to retry"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, github := NewMockStore(t), NewMockGitHub(t)
			db.EXPECT().ResolveRun(mock.Anything, tc.selector, tc.repo, tc.issue).Return(a, tc.err).Once()
			db.EXPECT().Close().Once()
			if tc.err == nil {
				github.EXPECT().Run([]string{"api", "user", "--hostname", gh.ResidualHost, "--jq", ".login"}).Return(gh.Result{Out: "owner"}).Once()
				github.EXPECT().Run([]string{"issue", "view", "1", "--repo", "github.com/o/r", "--json", "state"}).Return(gh.Result{Out: `{"state":"OPEN"}`}).Once()
				db.EXPECT().CommandResume(a.ID, false, "owner", "Block investigated; safe to retry", mock.Anything).
					RunAndReturn(func(_ string, _ bool, _, _ string, verify func(*store.PMRun) error) (*store.ResumeResult, error) {
						require.NoError(t, verify(&store.PMRun{Status: "blocked"}))
						return &store.ResumeResult{Status: "ready"}, nil
					}).Once()
				github.EXPECT().Run(mock.MatchedBy(func(args []string) bool { return args[0] == "issue" && args[1] == "comment" })).Return(gh.Result{}).Once()
			}
			code, _, errout := runOwner(t, "resume", tc.args, Dependencies{Open: func(bool) (Store, error) { return db, nil }, GH: github})
			if tc.err == nil {
				require.Zero(t, code, errout)
			} else {
				require.Equal(t, 2, code, errout)
				require.Contains(t, errout, tc.err.Error())
			}
		})
	}
}
