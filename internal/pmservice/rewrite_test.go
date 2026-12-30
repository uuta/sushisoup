package pmservice

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/basesync"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func TestRewriteClosesBeforeFreshHandoff(t *testing.T) {
	for _, state := range []string{"closed", "external-closed", "absent", "mismatch", "uncertain", "restart-reserved", "restart-delivery-uncertain"} {
		t.Run(state, func(t *testing.T) {
			git, err := exec.LookPath("git")
			require.NoError(t, err)
			root := isolate(t)
			tips := filepath.Join(root, "app", "provider_tips")
			require.NoError(t, os.MkdirAll(tips, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(tips, "codex.txt"), []byte("Fixture provider tips"), 0600))
			branch, basename := "feat/1", "1"
			external := state == "external-closed"
			if external {
				branch, basename = "feat/1-external", "1-external"
			}
			wt, bare := filepath.Join(root, ".worktrees", basename), filepath.Join(root, "origin.git")
			require.NoError(t, os.MkdirAll(wt, 0700))
			env := []string{"HOME=" + root, "PATH=/usr/bin:/bin", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
				"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.test", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.test"}
			g := func(dir string, args ...string) string { return prGit(t, git, env, dir, args...) }
			g(root, "init", "--bare", "--initial-branch=main", bare)
			g(wt, "init", "--initial-branch=main")
			g(wt, "commit", "--allow-empty", "-m", "base")
			base := g(wt, "rev-parse", "HEAD")
			g(wt, "remote", "add", "origin", bare)
			g(wt, "push", "origin", "main")
			g(wt, "switch", "-c", branch)
			require.NoError(t, os.WriteFile(filepath.Join(wt, "discarded_test.go"), []byte("package fixture"), 0600))
			g(wt, "add", ".")
			g(wt, "commit", "-m", "discarded")
			head := g(wt, "rev-parse", "HEAD")
			cfg := config.Repository{WorkspaceRoot: root, DefaultBranch: "main", MainCheckoutPath: root}
			db, old, fresh := NewMockStore(t), NewMockHerdr(t), NewMockHerdr(t)
			row := passRun()
			row.Set("status", "fixing")
			row.Set("parent_branch", "main")
			row.Set("branch_name", branch)
			row.Set("worktree_basename", basename)
			run := fixtureRow[store.PMRun](t, row)
			run.Metadata.EngineerBackend = "herdr"
			run.Metadata.Generation = passID
			run.Binding = herdr.Binding{Session: new("original"), WorkspaceID: new("original-workspace"), PaneID: new("original-pane"), AgentName: new("original-agent"), TerminalID: new("original-terminal")}
			run.EngineerEngine, run.EngineerModel, run.EngineerEffort = "codex", "pinned-engineer", "high"
			job := fixtureRow[store.PMStep](t, passJob("fix_handoff", "pending"))
			job.Generation = passID
			job.Input = fixtureJSON(t, pyjson.O("rewrite", true, "base_sha", head, "must_fix", []any{pyjson.O("location", "stale-location", "evidence", "stale-evidence")}))
			job.Result = fixtureJSON(t, pyjson.O("action", "handoff_engineer", "instructions", "stale PM repair advice"))
			claimed := *job
			claimed.EffectState = "applying"
			plan := &store.RewritePlan{Title: "Claimed title", URL: "https://github.com/o/r/issues/1", Contract: "Claimed contract",
				InitialBase: base, HeadSHA: head, Defects: []store.RewriteDefect{{Title: "Defect title", Description: "Defect description"}}}
			if external {
				run.SourceRepository = "upstream/project"
				plan.Title = "Approved title"
				plan.Contract = "Owner replacement body"
				plan.URL = run.TaskName()
			}
			effect := &claimed
			restarting := strings.HasPrefix(state, "restart-")
			if restarting {
				job.EffectState = "applying"
				effect = job
				gitRunner := basesync.Runner{Git: git, Environment: env}
				restore, err := gitRunner.RestoreBaseTree(wt, "main", "origin", branch, "main", base, head, job.ID, basesync.RestoreOutcome{}, func(reserved basesync.RestoreOutcome) error {
					plan.ReservedRestore = reserved
					return nil
				})
				require.NoError(t, err)
				require.NotEmpty(t, plan.ReservedRestore.RestoreSHA)
				require.Equal(t, restore.RestoreSHA, g(wt, "rev-parse", "HEAD"))
				if state == "restart-delivery-uncertain" {
					plan.RestoreSHA = restore.RestoreSHA
				}
			} else {
				db.EXPECT().PMBeginEffect(job.ID).Return(&claimed, nil).Once()
			}
			db.EXPECT().PMRewritePlan(run, effect).Return(plan, nil).Once()
			if state == "restart-delivery-uncertain" {
				w := worker{db: db}
				db.EXPECT().PMBlock(job.ID, mock.Anything, "local_review_rewrite_incomplete", true, (*store.DeliveryReceipt)(nil)).Return(true, nil).Once()
				applied, err := w.apply(cfg, run, job)
				require.NoError(t, err)
				require.True(t, applied)
				return
			}
			closeState := state
			if restarting {
				closeState = "absent"
			}
			if external {
				closeState = "closed"
			}
			identity, err := run.Binding.Identity()
			require.NoError(t, err)
			snapshot := &herdr.WorkspaceSnapshot{}
			read := old.EXPECT().WorkspaceSnapshot().Return(snapshot, nil).Once()
			var closeErr error
			if state == "uncertain" {
				closeErr = fmt.Errorf("workspace close response lost")
			}
			closeCall := old.EXPECT().CloseBoundWorkspace(identity, wt, snapshot).Return(closeState, "fixture close", closeErr).Once().NotBefore(read)
			policy := run.EngineerPolicy()
			github := NewMockGitHub(t)
			var githubCalls [][]string
			github.EXPECT().Run(mock.Anything).RunAndReturn(func(args []string) gh.Result {
				githubCalls = append(githubCalls, args)
				return gh.Result{Code: 1, Err: "unexpected GitHub call during rewrite"}
			}).Maybe()
			w := worker{db: db, tipsCheckout: root, d: Dependencies{Git: git, Environment: env, GH: github, NewHerdr: func(session, engine, _ string) (Herdr, error) {
				require.Equal(t, "codex", engine)
				if session == identity.Session {
					return old, nil
				}
				return fresh, nil
			}, Binary: func() (string, error) { return "/fixture/sushisoup", nil }}}
			if state == "mismatch" || state == "uncertain" {
				db.EXPECT().PMBlock(job.ID, mock.Anything, "local_review_rewrite_incomplete", true, (*store.DeliveryReceipt)(nil)).Return(true, nil).Once().NotBefore(closeCall)
				applied, err := w.apply(cfg, run, job)
				require.NoError(t, err)
				require.True(t, applied)
				require.Equal(t, head, g(wt, "rev-parse", "HEAD"))
				return
			}
			rotated := *run
			rotated.Binding = herdr.Binding{}
			rotated.Metadata.Assignment = nil
			rotated.Metadata.Delivery = store.DeliveryReceipt{}
			previous := closeCall
			if !restarting {
				previous = db.EXPECT().PMReserveRestore(run, effect, mock.Anything).RunAndReturn(func(_ *store.PMRun, _ *store.PMStep, restore basesync.RestoreOutcome) error {
					require.Equal(t, head, g(wt, "rev-parse", "HEAD"))
					require.Equal(t, base, restore.BaseSHA)
					return nil
				}).Once().NotBefore(closeCall)
			}
			record := db.EXPECT().PMRecordRewrite(run, effect, closeState, mock.Anything).RunAndReturn(func(_ *store.PMRun, _ *store.PMStep, _ string, restore basesync.RestoreOutcome) (*store.PMRun, error) {
				require.Equal(t, base, restore.BaseSHA)
				require.Equal(t, head, g(wt, "rev-parse", "HEAD^"))
				require.Empty(t, g(wt, "diff", base, "HEAD"))
				if external {
					require.Contains(t, g(wt, "log", "-1", "--format=%B"), run.RunID)
				}
				if restarting {
					require.Equal(t, plan.ReservedRestore, restore)
				}

				rotated.Rewrite = &store.ReviewRewrite{StepID: job.ID, RestoreSHA: restore.RestoreSHA}
				return &rotated, nil
			}).Once()
			record.NotBefore(previous)
			newIdentity := herdr.SessionIdentity{Session: "fresh", WorkspaceID: "fresh-ws", PaneID: "fresh-pane", AgentName: "fresh-agent", TerminalID: "fresh-terminal"}
			open := fresh.EXPECT().Open(wt, root).Return(herdr.Opened{Identity: newIdentity, Created: true}, nil).Once().NotBefore(record)
			bind := db.EXPECT().PMRecordTerminal(&rotated, job.ID, &newIdentity, mock.Anything).Return(policy, nil).Once().NotBefore(open)
			fresh.EXPECT().PrepareBoundEnvironment(newIdentity, rotated.RunnerID, rotated.MachineID, "").Return(nil).Once().NotBefore(bind)
			db.EXPECT().PMRecordTerminal(&rotated, job.ID, (*herdr.SessionIdentity)(nil), mock.Anything).Return(policy, nil).Twice()
			fresh.EXPECT().StartBound(newIdentity, mock.MatchedBy(func(argv []string) bool {
				return strings.Contains(strings.Join(argv, " "), "pinned-engineer") && strings.Contains(strings.Join(argv, " "), `model_reasoning_effort="high"`)
			})).Return(nil).Once().NotBefore(bind)
			fresh.EXPECT().DeliverBound(newIdentity, mock.MatchedBy(func(prompt string) bool {
				contract := plan.Title + "\n" + plan.URL + "\n\n" + plan.Contract
				if external {
					for _, forbidden := range []string{"Original upstream body", "github.com/upstream/project/issues/1", "github.com/o/r/issues/1"} {
						if strings.Contains(prompt, forbidden) {
							return false
						}
					}
					if !strings.Contains(prompt, "work PR when available") {
						return false
					}
				}
				return strings.Contains(prompt, contract) &&
					strings.Contains(prompt, "Defect title\n  Defect description") && strings.Contains(prompt, rewriteInstruction) &&
					strings.Contains(prompt, "--base-sha "+rotated.Rewrite.RestoreSHA) &&
					!strings.Contains(prompt, "stale-")
			})).Return(herdr.Delivery{}, nil).Once()
			db.EXPECT().PMFinishEngineer(job.ID, job.Generation, "").Return(true, nil).Once()
			ok, err := w.apply(cfg, run, job)
			require.NoError(t, err)
			require.True(t, ok)
			require.Empty(t, githubCalls)
		})
	}
}
