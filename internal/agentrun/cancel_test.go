package agentrun

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

var (
	cancelArgs = []string{"--run", testRunID, "--reason", "Work is no longer needed\nOwner reviewed"}
	cancelKey  = store.Run{Repo: "o/work", Issue: 1}
	cancelUser = []string{"api", "user", "--hostname", "github.com", "--jq", ".login"}
	cancelPR7  = []string{"api", "-X", "GET", "repos/o/work/pulls/7", "--hostname", "github.com"}
	cancelHead = []string{"api", "-X", "GET", "repos/o/work/pulls", "-f", "state=open", "-f", "head=o:feat/1", "-f", "per_page=100", "--hostname", "github.com"}
)

func cancelOwner(t *testing.T) (*MockStore, *MockGitHub, Dependencies) {
	t.Helper()
	db, github := NewMockStore(t), NewMockGitHub(t)
	db.EXPECT().Close().Once()
	return db, github, Dependencies{GH: github, Open: func(owner bool) (Store, error) {
		require.True(t, owner)
		return db, nil
	}}
}

func TestCancelOwnerAuthorization(t *testing.T) {
	t.Run("owner DB denied", func(t *testing.T) {
		d := Dependencies{GH: NewMockGitHub(t), Open: func(owner bool) (Store, error) {
			require.True(t, owner)
			return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "permission denied")
		}}
		code, out, diag := runOwner(t, "cancel", cancelArgs, d)
		require.Equal(t, 1, code)
		require.Empty(t, out)
		require.Contains(t, diag, "permission denied")
	})
	t.Run("unknown run", func(t *testing.T) {
		db, _, d := cancelOwner(t)
		db.EXPECT().ResolveRun(mock.Anything, testRunID, "", 0).Return(store.LauncherRun{},
			reviewprotocol.NewError(reviewprotocol.ClassAgentRunNotFound, "agent_runs row was not found")).Once()
		code, out, diag := runOwner(t, "cancel", cancelArgs, d)
		require.Equal(t, 1, code)
		require.Empty(t, out)
		require.Contains(t, diag, "row was not found")
	})
	for _, result := range []gh.Result{{Code: 1}, {Out: "operator\ninvalid"}, {}} {
		t.Run(fmt.Sprint(result), func(t *testing.T) {
			db, github, d := cancelOwner(t)
			db.EXPECT().ResolveRun(mock.Anything, testRunID, "", 0).Return(store.LauncherRun{ID: testRunID, Run: cancelKey}, nil).Once()
			github.EXPECT().Run(cancelUser).Return(result).Once()
			code, out, diag := runOwner(t, "cancel", cancelArgs, d)
			require.Equal(t, 1, code)
			require.Empty(t, out)
			require.Contains(t, diag, "could not identify the authenticated GitHub user")
		})
	}
}

func cancelFixture(t *testing.T, run *store.PMRun) (*MockStore, *MockGitHub, Dependencies) {
	t.Helper()
	db, github, d := cancelOwner(t)
	resolved := db.EXPECT().ResolveRun(mock.Anything, testRunID, "", 0).Return(store.LauncherRun{ID: testRunID, Run: cancelKey}, nil).Once()
	actor := github.EXPECT().Run(cancelUser).Return(gh.Result{Out: "operator\n"}).Once().NotBefore(resolved)
	lock := db.EXPECT().Lock(mock.Anything, cancelKey).Return(nil).Once().NotBefore(actor)
	read := db.EXPECT().ReadPMRun(testRunID).Return(run, nil).Once().NotBefore(lock)
	db.EXPECT().Unlock(mock.Anything, cancelKey).Return(nil).Once().NotBefore(read)
	run.RunID, run.Repository, run.Issue, run.Branch = testRunID, cancelKey.Repo, cancelKey.Issue, "feat/1"
	run.Metadata.Mode = "finite_steps"
	return db, github, d
}

func TestCancelStatusAndPRRefusals(t *testing.T) {
	open := &gh.Result{Out: `{"number":7,"state":"open"}`}
	closed := &gh.Result{Out: `{"number":7,"state":"closed"}`}
	openHead := &gh.Result{Out: `[{"number":8,"state":"open"}]`}
	failed := &gh.Result{Code: 1}
	for _, tc := range []struct {
		name, status   string
		recorded, head *gh.Result
		code           int
		message        string
	}{
		{"open recorded PR", "blocked", open, nil, 2, "PR #7 is open"},
		{"open branch PR", "blocked", nil, openHead, 2, "PR #8 is open"},
		{"different open branch PR", "blocked", closed, openHead, 2, "PR #8 is open"},
		{"recorded read fails", "blocked", failed, nil, 1, "could not verify PR #7"},
		{"wrong PR number", "blocked", &gh.Result{Out: `{"number":8,"state":"closed"}`}, nil, 1, "could not verify PR #7"},
		{"invalid recorded state", "blocked", &gh.Result{Out: `{"number":7,"state":"unknown"}`}, nil, 1, "could not verify PR #7"},
		{"branch read fails", "blocked", closed, failed, 1, "could not verify open PRs"},
		{"null branch list", "blocked", nil, &gh.Result{Out: "null"}, 1, "could not verify open PRs"},
		{"branch response is an object", "blocked", nil, &gh.Result{Out: "{}"}, 1, "could not verify open PRs"},
		{"invalid branch PR number", "blocked", nil, &gh.Result{Out: `[{"number":0,"state":"open"}]`}, 1, "could not verify open PRs"},
		{"invalid branch PR state", "blocked", nil, &gh.Result{Out: `[{"number":8,"state":"closed"}]`}, 1, "could not verify open PRs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &store.PMRun{Status: tc.status}
			_, github, d := cancelFixture(t, run)
			if tc.recorded != nil {
				number := 7
				run.PRNumber = &number
				github.EXPECT().Run(cancelPR7).Return(*tc.recorded).Once()
			}
			if tc.head != nil {
				github.EXPECT().Run(cancelHead).Return(*tc.head).Once()
			}
			code, out, diag := runOwner(t, "cancel", cancelArgs, d)
			require.Equal(t, tc.code, code)
			require.Empty(t, out)
			require.Contains(t, diag, tc.message)
		})
	}
	for _, status := range []string{"ready", "claimed", "pm_started", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge", "done", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			_, _, d := cancelFixture(t, &store.PMRun{Status: status})
			code, out, diag := runOwner(t, "cancel", cancelArgs, d)
			require.Equal(t, 2, code)
			require.Empty(t, out)
			require.Contains(t, diag, "current status: "+status)
			require.Contains(t, diag, "mark-blocked")
		})
	}
}

func TestCancelConfirmationAndRetention(t *testing.T) {
	for _, name := range []string{"external/no PR", "external/closed PR", "task issue", "source checkout config", "missing config", "wrong config root", "unregistered", "wrong branch", "wrong repository", "wrong assigned path", "concurrent status change"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			checkout := filepath.Join(root, "main")
			basename := "run-1\nfixture"
			tree := filepath.Join(root, ".worktrees", basename)
			require.NoError(t, os.Mkdir(checkout, 0700))
			git := func(args ...string) string {
				t.Helper()
				output, err := exec.Command("git", append([]string{"-C", checkout}, args...)...).CombinedOutput()
				require.NoError(t, err, string(output))
				return string(output)
			}
			git("init", "-q")
			git("remote", "add", "origin", "https://github.com/o/work.git")
			git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.org", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "base")
			git("worktree", "add", "-qb", "feat/1", tree)
			before := git("rev-parse", "refs/heads/feat/1")
			file := filepath.Join(tree, "uncommitted.txt")
			require.NoError(t, os.WriteFile(file, []byte("preserve this work"), 0600))

			run := &store.PMRun{Status: "blocked", WorktreeBasename: basename}
			if strings.HasPrefix(name, "external/") {
				run.SourceRepository = "source/upstream"
			}
			db, github, d := cancelFixture(t, run)
			closed := name == "external/closed PR"
			if closed {
				number := 7
				run.PRNumber = &number
				github.EXPECT().Run(cancelPR7).Return(gh.Result{Out: `{"number":7,"state":"closed"}`}).Once()
			}
			head := github.EXPECT().Run(cancelHead).Return(gh.Result{Out: "[]"}).Once()
			d.Git = "git"
			d.Home = func() (string, error) { return root, nil }
			d.Get = func(key string) string {
				require.Equal(t, "SUSHISOUP_SOURCE_CHECKOUT", key)
				if name == "source checkout config" {
					return checkout
				}
				return ""
			}
			want := 0
			var errMessage string
			path := filepath.Join(root, ".config/sushisoup/repositories.yml")
			configure := func(path, workspace string) {
				t.Helper()
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
				require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf("repositories:\n  - full_name: o/work\n    workspace_root: %q\n    default_branch: main\n", workspace)), 0600))
			}
			args, dir := append([]string(nil), cancelArgs...), t.TempDir()
			var commitErr error
			switch name {
			case "missing config":
				want, errMessage = 1, "No config found"
			case "external/no PR", "external/closed PR":
				// Neither invocation may resolve its worktree through the default.
				if closed {
					configure(path, t.TempDir())
				}
				path = filepath.Join(root, "supervising config.yml")
				configure(path, root)
				args = append(args, "--config", path)
			case "task issue":
				dir = checkout
				require.NoError(t, os.WriteFile(filepath.Join(checkout, "go.mod"), []byte("module github.com/uuta/sushisoup\n"), 0600))
				configure(path, t.TempDir())
				configure(filepath.Join(checkout, "app/config/repositories.yml"), root)
			case "source checkout config":
				configure(filepath.Join(checkout, "app/config/repositories.yml"), root)
			case "wrong config root":
				configure(path, t.TempDir())
				want, errMessage = 1, "could not verify"
			case "unregistered":
				configure(path, root)
				run.WorktreeBasename = "unregistered"
				require.NoError(t, os.Mkdir(filepath.Join(root, ".worktrees", run.WorktreeBasename), 0700))
				want, errMessage = 1, "could not verify"
			case "wrong branch":
				configure(path, root)
				run.WorktreeBasename = "other"
				git("worktree", "add", "-qb", "feat/other", filepath.Join(root, ".worktrees", run.WorktreeBasename))
				want, errMessage = 1, "could not verify"
			case "wrong repository":
				configure(path, root)
				git("remote", "set-url", "origin", "https://github.com/o/other.git")
				want, errMessage = 1, "could not verify"
			case "wrong assigned path":
				configure(path, root)
				db.EXPECT().EngineerPlanning(run.RunID, run.Metadata.Generation, false).Return(
					&store.EngineerPlan{Input: store.EngineerPlanInput{Worktree: new(t.TempDir())}}, nil).Once().NotBefore(head)
				want, errMessage = 1, "differs from the recorded planning worktree"
			case "concurrent status change":
				configure(path, root)
				commitErr = &store.CancelStatusError{Status: "ready"}
				want, errMessage = 2, commitErr.Error()
			}
			if want == 0 || commitErr != nil {
				var plan *store.EngineerPlan
				if closed {
					plan = &store.EngineerPlan{Input: store.EngineerPlanInput{Worktree: &tree}}
				}
				pathChecked := db.EXPECT().EngineerPlanning(run.RunID, run.Metadata.Generation, false).Return(plan, nil).Once().NotBefore(head)
				db.EXPECT().CommandCancel(run, "operator", cancelArgs[3]).Return(commitErr).Once().NotBefore(pathChecked)
			}
			var out, diag bytes.Buffer
			code := Run("cancel", args, dir, d, &out, &diag)
			require.Equal(t, want, code, diag.String())
			if want == 0 {
				require.Empty(t, diag.String())
				require.Equal(t, 1, strings.Count(out.String(), "\n"))
				require.Contains(t, out.String(), fmt.Sprintf("status=cancelled by operator, worktree=%q", tree))
				if closed {
					require.Contains(t, out.String(), "reopen the PR and resume while the run is still blocked")
				} else {
					require.Contains(t, out.String(), "Resume with sushisoup resume --run "+testRunID+" after workspace cleanup")
				}
			} else {
				require.Empty(t, out.String())
				require.Contains(t, diag.String(), errMessage)
			}
			content, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, "preserve this work", string(content))
			require.Equal(t, before, git("rev-parse", "refs/heads/feat/1"))

			if strings.HasPrefix(name, "external/") {
				cancelled := *run
				cancelled.Status = "cancelled"
				resumeDB, resumeGitHub, deps := cancelOwner(t)
				resumeDB.EXPECT().ResolveRun(mock.Anything, testRunID, "", 0).Return(store.LauncherRun{ID: testRunID, Run: cancelKey}, nil).Once()
				resumeGitHub.EXPECT().Run(cancelUser).Return(gh.Result{Out: "operator"}).Once()
				resumeDB.EXPECT().Lock(mock.Anything, cancelKey).Return(nil).Once()
				resumeDB.EXPECT().ReadPMRun(testRunID).Return(&cancelled, nil).Once()
				resumeDB.EXPECT().Unlock(mock.Anything, cancelKey).Return(nil).Once()
				if !closed {
					resumeDB.EXPECT().CommandResume(testRunID, false, "operator", "Continue work").Return(&store.ResumeResult{Status: "ready"}, nil).Once()
				}
				code, out, diag := runOwner(t, "resume", []string{"--run", testRunID, "--reason", "Continue work"}, deps)
				if closed {
					require.Equal(t, 1, code)
					require.Empty(t, out)
					require.Contains(t, diag, "cancelled run already has a PR")
				} else {
					require.Zero(t, code)
					require.Contains(t, out, "status=ready")
					require.Empty(t, diag)
				}
			}
		})
	}
}
