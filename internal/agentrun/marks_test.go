package agentrun

import (
	"github.com/uuta/sushisoup/internal/store"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func markArguments(name string) []string {
	args := []string{"--repo", "o/r", "--issue", "1"}
	if name == "mark-blocked" {
		return append(args, "--reason", "Fixture blocker")
	}
	return append(args, "--pr", "7")
}
func markRun(status string, pr any, meta *pyjson.Object) *pyjson.Object {
	return pyjson.O("run_id", "selected-run", "repository_full_name", "o/r", "github_issue_number", 1, "status", status, "pr_number", pr, "branch_name", "feat/1", "runner_id", "runner", "machine_id", "machine", "block_reason", "Fixture blocker", "metadata", meta)
}

// app.blocked.blocked_comment_body: fixed recovery text replaces the Python oracle.
const blockedRecovery = "Recovery: investigate the cause and confirm the state of any uncertain external effects before retrying. Once safe, run the command below; it requires a resumable run and records who resumed it, when and why. Add --reset-fix-rounds only to reset the PR review repair allowance (pr_review_fix_rounds) to zero. Changing GitHub labels cannot retry an existing run. A row with pr_number resumes at pr_open through the existing PR watcher; a row without a PR resumes pre-PR planning and engineering."

func blockedBody(reason, fence string) string {
	return "Agent run blocked:\n- reason (quoted data):\n\n" + fence + "\n" + reason + "\n" + fence + "\n\n" + blockedRecovery + "\n\n```sh\nsushisoup resume --run selected-run --reason 'Block investigated; safe to retry'\n```\n"
}
func TestMarkBlockedNotifications(t *testing.T) {
	for _, kind := range []string{"success", "gh-failure", "gh-undecodable", "no-webhook"} {
		t.Run("commands-mark-blocked-notify-"+kind, func(t *testing.T) {
			db := newSelectedStore(t)
			github := NewMockGitHub(t)
			slackMock := NewMockSlack(t)
			reason := "  Specific owner's ~~~ prerequisite " + strings.Repeat("界", 1300) + "  "
			meta := pyjson.O()
			run := markRun("blocked", nil, meta)
			run.Set("block_reason", reason)
			transition := db.EXPECT().CommandMarkBlocked("selected-run", reason).Return(fixtureRow[store.PMRun](t, run), nil).Once()
			var previous *mock.Call = transition
			warning := ""
			closeBefore := db.EXPECT().Close().Once().NotBefore(previous)
			result := gh.Result{}
			if kind == "gh-failure" {
				result = gh.Result{Code: 1, Err: " fixture comment failed\n"}
				warning = "WARN: blocked comment failed for o/r#1: fixture comment failed\n"
			}
			if kind == "gh-undecodable" {
				result.Err = string([]byte{255})
				warning = "WARN: blocked GitHub notification raised for o/r#1: UnicodeDecodeError: output is not valid UTF-8\n"
			}
			comment := github.EXPECT().Run([]string{"issue", "comment", "1", "--repo", "o/r", "--body", blockedBody(reason, "~~~~")}).Return(result).Once().NotBefore(closeBefore)
			db.EXPECT().Close().Once().NotBefore(comment)
			d := Dependencies{Open: func(owner bool) (Store, error) { require.False(t, owner); return db, nil }, GH: github, Slack: slackMock, Get: func(string) string {
				if kind == "no-webhook" {
					return " \u3000"
				}
				return " webhook "
			}}
			args := markArguments("mark-blocked")
			args[len(args)-1] = reason
			code, out, errout := runOwner(t, "mark-blocked", args, d)
			require.Zero(t, code)
			require.Empty(t, out)
			// app.mark_blocked.main / Python repr chooses double quotes for this apostrophe.
			require.Equal(t, warning+"o/r#1: status=blocked block_reason=\""+reason+"\"\n", errout)
		})
	}
}
func TestMarkBlockedArguments(t *testing.T) {
	for _, variant := range []string{"equals", "repeated", "blank", "reason-option"} {
		scenario := "commands-mark-blocked-arguments-" + variant
		if variant == "blank" {
			scenario = "commands-mark-blocked-blank"
		}
		t.Run(scenario, func(t *testing.T) {
			db := newSelectedStore(t)
			github := NewMockGitHub(t)
			slackMock := NewMockSlack(t)
			args := markArguments("mark-blocked")
			reason := "Fixture blocker"
			switch variant {
			case "equals":
				reason = "-x"
				args = []string{"--repo=o/r", "--issue=1", "--reason=-x"}
			case "repeated":
				args = append([]string{"--repo", "wrong/repo", "--issue", "2", "--reason", "old"}, args...)
			case "blank":
				args[len(args)-1] = "\u3000\x1c"
			case "reason-option":
				args[len(args)-1] = "-x"
			}
			d := Dependencies{Open: func(bool) (Store, error) {
				if variant == "blank" || variant == "reason-option" {
					t.Fatal("invalid arguments opened store")
				}
				return db, nil
			}, Get: func(string) string { return "" }, GH: github, Slack: slackMock}
			if variant == "equals" || variant == "repeated" {
				run := markRun("blocked", nil, pyjson.O())
				run.Set("block_reason", reason)
				db.EXPECT().CommandMarkBlocked("selected-run", reason).Return(fixtureRow[store.PMRun](t, run), nil).Once()
				db.EXPECT().Close().Twice()
				github.EXPECT().Run([]string{"issue", "comment", "1", "--repo", "o/r", "--body", blockedBody(reason, "~~~")}).Return(gh.Result{}).Once()
			}
			code, out, errout := runOwner(t, "mark-blocked", args, d)
			require.Empty(t, out)
			if variant == "blank" {
				require.Equal(t, 2, code)
				require.Equal(t, "ERROR: --reason must be a non-empty, specific blocker\n", errout)
			} else if variant == "reason-option" {
				require.Equal(t, 2, code)
				require.Contains(t, errout, "expected one argument")
			} else {
				require.Zero(t, code)
				require.Equal(t, "o/r#1: status=blocked block_reason='"+reason+"'\n", errout)
			}
		})
	}
}
func TestMarkPRDoesNotNotifySlack(t *testing.T) {
	for _, webhook := range []string{"", "webhook"} {
		for _, previousPR := range []any{nil, 6, 7} {
			t.Run(webhook+"/previous="+str(previousPR), func(t *testing.T) {
				db, d := ownerDB(t, false)
				slackMock := NewMockSlack(t)
				d.GH = NewMockGitHub(t)
				d.Slack = slackMock
				d.Get = func(string) string { return webhook }
				meta := pyjson.O()
				if previousPR != nil {
					meta.Set("slack_pr_open_notified", pyjson.O("pr_number", previousPR))
				}
				read := db.EXPECT().ReadPMRun("selected-run").Return(fixtureRow[store.PMRun](t, markRun("pr_watching", 7, meta)), nil).Once()
				db.EXPECT().CommandMarkPROpen("selected-run", 7, (*string)(nil)).Return(fixtureRow[store.PMRun](t, markRun("pr_open", 7, meta)), nil).Once().NotBefore(read)
				code, out, errout := runOwner(t, "mark-pr-open", []string{"--repo=o/r", "--issue=1", "--pr=7"}, d)
				require.Zero(t, code)
				require.Empty(t, out)
				require.Equal(t, "o/r#1: status=pr_open pr=7\n", errout)
				slackMock.AssertNotCalled(t, "Post", mock.Anything, mock.Anything)
			})
		}
	}
}

// app.mark_pr_open.main: fixed gate diagnostics replace command oracles.
func TestMarkPRGate(t *testing.T) {
	for _, kind := range []string{"clean", "head-mismatch", "dirty", "dirty-undecodable", "clean-undecodable", "not-clean", "no-worktree", "not-directory", "no-result", "incomplete-result", "result-error", "read-error", "missing-run", "write-error"} {
		scenario := "commands-pr-open-gate-" + kind
		if kind == "no-worktree" || kind == "not-directory" || kind == "no-result" || kind == "missing-run" {
			scenario = "commands-pr-open-refuse-" + kind
		}
		if kind == "result-error" {
			scenario = "commands-supervisor-pr-gate-result-error"
		}
		t.Run(scenario, func(t *testing.T) {
			db, d := ownerDB(t, false)
			d.GH = NewMockGitHub(t)
			d.Slack = NewMockSlack(t)
			d.Get = func(string) string { return "" }
			current := markRun("reviewing", nil, pyjson.O("review_backend", "noninteractive", "review_execution_id", "execution"))
			var readErr error
			if kind == "read-error" {
				readErr = reviewprotocol.NewError(reviewprotocol.ClassDatabaseError, "read failed")
			}
			if kind == "missing-run" {
				current = nil
			}
			db.EXPECT().ReadPMRun("selected-run").Return(fixtureRow[store.PMRun](t, current), readErr).Once()
			tree := t.TempDir()
			args := append(markArguments("mark-pr-open"), "--worktree", tree)
			expected := 0
			message := "pre-PR gate satisfied: DB-authoritative review status 'clean'\no/r#1: status=pr_open pr=7\n"
			if kind == "no-worktree" {
				args = markArguments("mark-pr-open")
				expected = 2
				message = "--worktree is required to verify the current Git HEAD"
			} else if kind == "not-directory" {
				args[len(args)-1] = "./missing//dir/"
				expected = 2
				message = "--worktree is not a directory: missing/dir"
			} else if kind == "read-error" {
				expected = 1
				message = "DatabaseError: read failed\n"
			} else if kind == "missing-run" {
				expected = 1
				message = "AgentRunNotFound: agent_runs row was not found\n"
			} else {
				durable := pyjson.O("state", "completed", "head_sha", strings.Repeat("a", 40), "execution_id", "execution")
				if kind == "no-result" {
					durable = nil
				}
				if kind == "incomplete-result" {
					durable.Set("state", "running")
				}
				db.EXPECT().CommandCurrentResult("selected-run").Return(fixtureRow[store.CurrentReviewResult](t, durable), nil).Once()
				if durable == nil || kind == "incomplete-result" {
					expected = 2
					message = "current review has no completed durable result"
				} else {
					script := "#!/bin/sh\ncase \"$3\" in\ndiff) exit 0;;\nrev-parse) printf '" + strings.Repeat("a", 40) + "\\n';;\nesac\n"
					switch kind {
					case "dirty":
						script = "#!/bin/sh\nexit 1\n"
						expected = 1
						message = "CalledProcessError:"
					case "dirty-undecodable", "clean-undecodable":
						exit := "0"
						if kind == "dirty-undecodable" {
							exit = "1"
						}
						script = "#!/bin/sh\nprintf '\\377' >&2\nexit " + exit + "\n"
						expected = 2
						message = "git output is not UTF-8"
					case "head-mismatch":
						script = strings.ReplaceAll(script, strings.Repeat("a", 40), strings.Repeat("b", 40))
						expected = 2
						message = "current Git HEAD differs from the durable review HEAD"
					}
					d.Git = filepath.Join(tree, "git")
					require.NoError(t, os.WriteFile(d.Git, []byte(script), 0700))
					d.Environment = []string{"PATH=" + tree}
					if kind == "clean" || kind == "not-clean" || kind == "result-error" || kind == "write-error" {
						applied := pyjson.O("status", "clean", "next_step", "open_pr")
						var applyErr error
						if kind == "not-clean" {
							applied.Set("status", "fix_required")
							applied.Set("next_step", "fix")
							expected = 2
							message = "current durable review result does not authorize PR creation"
						}
						if kind == "result-error" {
							applyErr = reviewprotocol.NewError(reviewprotocol.ClassReviewResultError, "invalid persisted result")
							expected = 2
							message = "invalid persisted result"
						}
						db.EXPECT().ApplyCurrentResult("selected-run", "execution", strings.Repeat("a", 40), mock.Anything).Return(fixtureRow[store.AppliedReviewResult](t, applied), applyErr).Once()
						if kind == "clean" || kind == "write-error" {
							var writeErr error
							if kind == "write-error" {
								writeErr = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "stale execution")
								expected = 1
								message = "RuntimeError: stale execution\n"
							}
							db.EXPECT().CommandMarkPROpen("selected-run", 7, new("execution")).Return(fixtureRow[store.PMRun](t, markRun("pr_open", 7, pyjson.O())), writeErr).Once()
						}
					}
				}
			}
			code, out, errout := runOwner(t, "mark-pr-open", args, d)
			require.Equal(t, expected, code)
			require.Empty(t, out)
			if expected == 2 {
				require.Equal(t, "ERROR: refusing to record pr_open: "+message+"\nNothing was recorded. Satisfy the pre-PR review gate (a clean review or a final review with all residual issues filed) and re-run.\n", errout)
			} else if kind == "dirty" {
				require.Contains(t, errout, message)
			} else if kind == "write-error" {
				require.Equal(t, "pre-PR gate satisfied: DB-authoritative review status 'clean'\n"+message, errout)
			} else {
				require.Equal(t, message, errout)
			}
		})
	}
}
func TestMarkPROpenRevalidatesResidualProof(t *testing.T) {
	for _, scenario := range []string{"current", "closed", "head-moved", "links-removed", "links-commented-out", "invisible-link-label"} {
		t.Run(scenario, func(t *testing.T) {
			db, d := ownerDB(t, false)
			github := NewMockGitHub(t)
			d.GH = github
			d.Get = func(string) string { return "" }
			tree := t.TempDir()
			head := strings.Repeat("a", 40)
			d.Git = filepath.Join(tree, "git")
			require.NoError(t, os.WriteFile(d.Git, []byte("#!/bin/sh\ncase \"$3\" in\ndiff) exit 0;;\nrev-parse) echo "+head+";;\nesac\n"), 0700))
			current := markRun("reviewing", nil, pyjson.O("review_backend", "noninteractive", "review_execution_id", "execution"))
			durable := pyjson.O("state", "completed", "head_sha", head, "execution_id", "execution")
			applied := pyjson.O("status", "fix_required", "next_step", "open_pr")
			db.EXPECT().ReadPMRun("selected-run").Return(fixtureRow[store.PMRun](t, current), nil).Once()
			db.EXPECT().CommandCurrentResult("selected-run").Return(fixtureRow[store.CurrentReviewResult](t, durable), nil).Once()
			db.EXPECT().ApplyCurrentResult("selected-run", "execution", head, mock.Anything).Return(fixtureRow[store.AppliedReviewResult](t, applied), nil).Once()
			proof := gh.ResidualPR{Repository: "o/r", Number: 7, HeadSHA: head, HeadBranch: "feat/1", BaseBranch: "main",
				Section: "Residual review findings filed for pre-release triage:\n- #44: Remaining defect"}
			state, remoteHead, body := "open", head, proof.Section
			rendered := `<a href="https://github.com/o/r/issues/44">#44</a>`
			switch scenario {
			case "closed":
				state = "closed"
			case "head-moved":
				remoteHead = strings.Repeat("b", 40)
			case "links-removed":
				body, rendered = "Closing #1", "<p>Closing #1</p>"
			case "links-commented-out":
				body, rendered = "<!--\n"+proof.Section+"\n-->", ""
			case "invisible-link-label":
				rendered = `<a href="https://github.com/o/r/issues/44">&#x200B;</a>`
			}
			response, err := pyjson.EncodeEvidence(pyjson.O("number", 7, "state", state, "body", body, "body_html", rendered,
				"head", pyjson.O("sha", remoteHead, "ref", "feat/1", "repo", pyjson.O("full_name", "o/r")),
				"base", pyjson.O("ref", "main", "repo", pyjson.O("full_name", "o/r"))), pyjson.Unicode)
			require.NoError(t, err)
			github.EXPECT().Run([]string{"api", "repos/o/r/pulls/7", "--hostname", "github.com", "-H", "Accept: application/vnd.github.html+json"}).Return(gh.Result{Out: string(response)}).Once()
			db.EXPECT().CommandMarkPROpen("selected-run", 7, new("execution"), mock.Anything).
				RunAndReturn(func(_ string, _ int, _ *string, verify ...func(gh.ResidualPR) error) (*store.PMRun, error) {
					require.Len(t, verify, 1)
					if err := verify[0](proof); err != nil {
						return nil, err
					}
					return fixtureRow[store.PMRun](t, markRun("pr_open", 7, pyjson.O())), nil
				}).Once()
			code, _, errout := runOwner(t, "mark-pr-open", append(markArguments("mark-pr-open"), "--worktree", tree), d)
			if scenario == "current" {
				require.Zero(t, code)
				require.Contains(t, errout, "status=pr_open pr=7")
			} else {
				require.NotZero(t, code)
				require.Contains(t, errout, "residual PR #7")
				require.NotContains(t, errout, "status=pr_open")
			}
		})
	}
}

func TestMarkStoreErrors(t *testing.T) {
	for _, name := range []string{"mark-blocked", "mark-pr-open"} {
		scenario := "commands-mark-blocked-missing-run"
		if name == "mark-pr-open" {
			scenario = "commands-pr-open-refuse-blocked-status"
		}
		t.Run(scenario, func(t *testing.T) {
			db, d := ownerDB(t, false)
			d.GH = NewMockGitHub(t)
			d.Slack = NewMockSlack(t)
			if name == "mark-blocked" {
				db.EXPECT().CommandMarkBlocked("selected-run", "Fixture blocker").Return(nil, reviewprotocol.NewError(reviewprotocol.ClassAgentRunNotFound, "agent_runs row was not found")).Once()
			} else {
				read := db.EXPECT().ReadPMRun("selected-run").Return(fixtureRow[store.PMRun](t, markRun("blocked", 7, pyjson.O())), nil).Once()
				db.EXPECT().CommandMarkPROpen("selected-run", 7, (*string)(nil)).Return(nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "refusing to move o/r#1 to 'pr_open': its status is 'blocked', which is not one of claimed, pm_started, engineering, reviewing, fixing, pr_open, pr_watching, ready_to_merge")).Once().NotBefore(read)
			}
			code, out, errout := runOwner(t, name, markArguments(name), d)
			require.Equal(t, 1, code)
			require.Empty(t, out)
			if name == "mark-blocked" {
				require.Equal(t, "AgentRunNotFound: agent_runs row was not found\n", errout)
			} else {
				require.Equal(t, "RuntimeError: refusing to move o/r#1 to 'pr_open': its status is 'blocked', which is not one of claimed, pm_started, engineering, reviewing, fixing, pr_open, pr_watching, ready_to_merge\n", errout)
			}
		})
	}
}
