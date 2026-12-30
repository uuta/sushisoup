package launcher

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

func enqueueConfig(t *testing.T, path string, repo config.Repository, enabled bool, base string) {
	t.Helper()
	launcherFile(t, path, fmt.Sprintf("repositories:\n- full_name: %s\n  enabled: %t\n  workspace_root: %s\n  default_branch: %s\n", repo.FullName, enabled, repo.WorkspaceRoot, base))
}

func enqueueTestDependencies(home string, db Store, github GitHub) func() (Dependencies, error) {
	return func() (Dependencies, error) {
		return Dependencies{
			commandContext: context.Background(),
			Lookup:         func(string) string { return "" },
			Home:           func() (string, error) { return home, nil },
			GH:             github,
			Open: func(context.Context) (Store, store.Identity, error) {
				return db, store.Identity{Runner: "test", Machine: "test"}, nil
			},
		}, nil
	}
}

func TestEnqueueBaseChoices(t *testing.T) {
	repo := launcherRepo(t)
	publishAlternate(t, repo, "release")
	path := filepath.Join(repo.WorkspaceRoot, "runner.yml")
	enqueueConfig(t, path, repo, true, "main")
	for _, tc := range []struct {
		name, ref     string
		flags, labels []string
		base          string
	}{
		{"default", "o/r#1", nil, nil, "main"},
		{"label", "https://github.com/o/r/issues/1", nil, []string{"base:release"}, "release"},
		{"flag", "o/r#1", []string{"--base", "release"}, nil, "release"},
		{"flag equals", "o/r#1", []string{"--base=release"}, nil, "release"},
		{"flag and same label", "o/r#1", []string{"--base=release"}, []string{"base:release"}, ""},
		{"flag and another label", "o/r#1", []string{"--base=release"}, []string{"base:main"}, ""},
		{"flag and two labels", "o/r#1", []string{"--base=release"}, []string{"base:main", "base:release"}, ""},
		{"repeated flags", "o/r#1", []string{"--base=release", "--base", "release"}, nil, ""},
		{"repeated equals flags", "o/r#1", []string{"--base=release", "--base=release"}, nil, ""},
		{"repeated separate flags", "o/r#1", []string{"--base", "release", "--base", "release"}, nil, ""},
		{"two labels", "o/r#1", nil, []string{"base:main", "base:release"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{tc.ref, "--config", path}, tc.flags...)
			db, github := NewMockStore(t), NewMockGitHub(t)
			repeated := strings.HasPrefix(tc.name, "repeated ")
			if !repeated {
				db.EXPECT().Close().Once()

				github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", tc.labels...)}).Once()
			}
			if tc.base != "" {
				db.EXPECT().EnqueueRun(mock.Anything, mock.MatchedBy(func(r store.LauncherRun) bool {
					return r.Parent == tc.base && r.Branch == "feat/1" && r.Worktree == "1" && r.Generation() != "" && r.ReadyEvent == "" &&
						r.Mode() == "finite_steps" && r.Metadata["review_backend"] == "noninteractive" && r.Metadata["engineer_terminal_backend"] == "herdr"
				}), mock.Anything).Return(store.LauncherRun{ID: "queued-run"}, nil).Once()
			}
			var out, stderr bytes.Buffer
			code := runEnqueue(args, repo.WorkspaceRoot, enqueueTestDependencies(repo.WorkspaceRoot, db, github), &out, &stderr)
			if tc.base != "" {
				require.Zero(t, code, stderr.String())
				require.Equal(t, "queued-run\n", out.String())
				require.Empty(t, stderr.String())
				return
			}
			require.Equal(t, 2, code)
			require.Empty(t, out.String())
			if repeated {
				require.Contains(t, stderr.String(), "only once")
			} else {
				require.Contains(t, stderr.String(), "base:")
			}
		})
	}
}

func TestEnqueueUsesExplicitRepositoryConfig(t *testing.T) {
	repo := launcherRepo(t)
	home := t.TempDir()
	fallback := filepath.Join(home, ".config", "sushisoup", "repositories.yml")
	configPath := filepath.Join(repo.WorkspaceRoot, "runner.yml")
	enqueueConfig(t, fallback, repo, true, "other")
	for _, name := range []string{"enabled", "disabled", "closed", "leftover"} {
		t.Run(name, func(t *testing.T) {
			enqueueConfig(t, configPath, repo, name != "disabled", "main")
			args := []string{"o/r#1", "--config", configPath}
			db, github := NewMockStore(t), NewMockGitHub(t)
			if name != "disabled" {
				db.EXPECT().Close().Once()

				response := issueJSON("OPEN")
				if name == "closed" {
					response = issueJSON("CLOSED")
				}
				if name == "leftover" {
					publishAlternate(t, repo, "release")
					launcherGit(t, repo.MainCheckout(), "branch", "feat/1")
					args = append(args, "--base", "release")
				}
				github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: response}).Twice()
			}
			if name != "disabled" {
				db.EXPECT().EnqueueRun(mock.Anything, mock.Anything, mock.Anything).
					RunAndReturn(func(_ context.Context, run store.LauncherRun, validate func(store.LauncherRun, bool) error) (store.LauncherRun, error) {
						if err := validate(run, false); err != nil {
							return store.LauncherRun{}, err
						}
						require.Equal(t, "main", run.Parent)
						return store.LauncherRun{ID: "ready"}, nil
					}).Once()
			}
			var out, stderr bytes.Buffer
			code := runEnqueue(args, repo.WorkspaceRoot, enqueueTestDependencies(home, db, github), &out, &stderr)
			if name == "enabled" {
				require.Zero(t, code, stderr.String())
				require.Equal(t, "ready\n", out.String())
				require.Empty(t, stderr.String())
				return
			}
			require.Equal(t, 2, code)
			require.Empty(t, out.String())
			want := map[string]string{"disabled": "not enabled", "closed": "must be open", "leftover": "a local branch"}
			require.Contains(t, stderr.String(), want[name])
		})
	}
}

func TestEnqueueRepositoryConfigDiscovery(t *testing.T) {
	repo := launcherRepo(t)
	source, checkout, emptyCheckout := t.TempDir(), t.TempDir(), t.TempDir()
	home, outside := t.TempDir(), t.TempDir()
	for _, dir := range []string{source, checkout, emptyCheckout} {
		launcherGit(t, dir, "init", "-q")
		launcherFile(t, filepath.Join(dir, "go.mod"), "module github.com/uuta/sushisoup\n")
	}
	t.Setenv("SUSHISOUP_SOURCE_CHECKOUT", source)
	enqueueConfig(t, filepath.Join(source, "app/config/repositories.yml"), repo, true, "source-base")
	enqueueConfig(t, filepath.Join(checkout, "app/config/repositories.yml"), repo, true, "checkout-base")
	enqueueConfig(t, filepath.Join(home, ".config/sushisoup/repositories.yml"), repo, true, "home-base")
	explicit := filepath.Join(outside, "runner.yml")
	enqueueConfig(t, explicit, repo, true, "explicit-base")
	missing := filepath.Join(outside, "missing.yml")
	for _, tc := range []struct {
		name, dir, path, base string
	}{
		{name: "explicit over checkout", dir: checkout, path: explicit, base: "explicit-base"},
		{name: "missing explicit file", dir: checkout, path: missing},
		{name: "invocation checkout", dir: checkout, base: "checkout-base"},
		{name: "home outside checkout", dir: outside, base: "home-base"},
		{name: "home when checkout has no config", dir: emptyCheckout, base: "home-base"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, github := NewMockStore(t), NewMockGitHub(t)
			args := []string{"o/r#1"}
			if tc.path != "" {
				args = append(args, "--config", tc.path)
			}
			load := enqueueTestDependencies(home, db, github)
			d, err := load()
			require.NoError(t, err)
			d.Lookup, d.Environment = os.Getenv, os.Environ()
			if tc.base != "" {
				db.EXPECT().Close().Once()

				github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN")}).Once()
				db.EXPECT().EnqueueRun(mock.Anything, mock.MatchedBy(func(run store.LauncherRun) bool {
					return run.Parent == tc.base
				}), mock.Anything).Return(store.LauncherRun{ID: "queued"}, nil).Once()
			}
			var out, stderr bytes.Buffer
			code := runEnqueue(args, tc.dir, func() (Dependencies, error) { return d, nil }, &out, &stderr)
			if tc.base == "" {
				require.Equal(t, 2, code)
				require.Equal(t, "run: Config not found: "+missing+"\n", stderr.String())
				require.Empty(t, out.String())
				return
			}
			require.Zero(t, code, stderr.String())
			require.Equal(t, "queued\n", out.String())
			require.Empty(t, stderr.String())
		})
	}
}

func TestExistingRunReturnsID(t *testing.T) {
	repo := config.Repository{FullName: "o/r", WorkspaceRoot: t.TempDir()}
	path := filepath.Join(repo.WorkspaceRoot, "runner.yml")
	enqueueConfig(t, path, repo, true, "main")
	for _, tc := range []struct {
		status, state   string
		canResume, hint bool
	}{
		{"ready", "OPEN", false, false}, {"claimed", "OPEN", false, false},
		{"pm_started", "OPEN", false, false}, {"engineering", "OPEN", false, false},
		{"reviewing", "OPEN", false, false}, {"fixing", "OPEN", false, false},
		{"pr_open", "OPEN", false, false}, {"pr_watching", "OPEN", false, false},
		{"ready_to_merge", "OPEN", false, false}, {"done", "OPEN", false, false},
		{"blocked", "OPEN", true, true}, {"blocked", "CLOSED", true, false},
		{"blocked", "OPEN", false, false}, {"cancelled", "OPEN", true, true},
		{"cancelled", "OPEN", false, false},
	} {
		t.Run(fmt.Sprint(tc), func(t *testing.T) {
			db, github := NewMockStore(t), NewMockGitHub(t)
			db.EXPECT().Close().Once()
			run := store.LauncherRun{Run: store.Run{Repo: "o/r", Issue: 1, Status: tc.status}, ID: "existing-id"}
			db.EXPECT().EnqueueRun(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, _ store.LauncherRun, validate func(store.LauncherRun, bool) error) (store.LauncherRun, error) {
				if err := validate(run, true); err != nil {
					return store.LauncherRun{}, err
				}
				return store.LauncherRun{}, &store.ExistingRunError{Run: run}
			}).Once()
			if tc.state == "OPEN" && (run.Status == "blocked" || run.Status == "cancelled") {
				db.EXPECT().CanResumeRun(mock.Anything, run.ID).Return(tc.canResume, nil).Once()
			}
			github.EXPECT().Run(viewArgs(run.Repo, run.Issue)).Return(gh.Result{Out: issueJSON("OPEN")}).Once()
			github.EXPECT().Run(viewArgs(run.Repo, run.Issue)).Return(gh.Result{Out: issueJSON(tc.state)}).Once()
			var out, stderr bytes.Buffer
			code := runEnqueue([]string{"o/r#1", "--config", path}, repo.WorkspaceRoot, enqueueTestDependencies(repo.WorkspaceRoot, db, github), &out, &stderr)
			if tc.state == "CLOSED" {
				require.Equal(t, 2, code)
				require.Empty(t, out.String())
				require.Contains(t, stderr.String(), "o/r#1 must be open")
				return
			}
			require.Zero(t, code)
			require.Equal(t, "existing-id\n", out.String())
			require.Equal(t, tc.hint, strings.Contains(stderr.String(), "sushisoup resume"))
		})
	}
}

func TestRunCommandRefusalWritesOnlyStderr(t *testing.T) {
	for _, args := range [][]string{{"o/r#1", "--base", "main", "--base=main"}, {"https://enterprise.example/o/r/issues/1"}, {"o/r#0"}} {
		var out, stderr bytes.Buffer
		code := RunCommand(args, ".", func() (runtimeenv.Environment, error) {
			t.Fatal("loaded environment for invalid arguments")
			return runtimeenv.Environment{}, nil
		}, &out, &stderr)
		require.Equal(t, 2, code)
		require.Empty(t, out.String())
		require.Equal(t, 1, strings.Count(stderr.String(), "\n"))
	}
}

func TestQueuedRunDispatchAfterLabelWithdrawal(t *testing.T) {
	repo := launcherRepo(t)
	launcherFile(t, filepath.Join(repo.MainCheckout(), ".gitignore"), "")
	launcherGit(t, repo.MainCheckout(), "commit", "-am", "leave tmp unignored")
	tip := publishAlternate(t, repo, "release")
	db, github := NewMockStore(t), NewMockGitHub(t)
	var log bytes.Buffer
	c := baseCycle(t, repo, db, github, &log)
	run, err := store.NewClaim(repo.FullName, 1, "release", repo.ShortName(), c.id, time.Now())
	require.NoError(t, err)
	run.ID, run.Status, run.Branch, run.Worktree = "queued-id", "ready", "feature/recorded", "recorded"
	run.CommandQueued = true
	claimed := run
	claimed.Status = "claimed"
	github.EXPECT().Run(listArgs(repo.FullName)).
		Return(gh.Result{Out: "[]"}).Once()
	first := github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "base:main")}).Once()
	claim := db.EXPECT().ClaimReady(mock.Anything, run, mock.Anything).Return(claimed, nil).Once().NotBefore(first)
	response := issueJSON("OPEN")
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: response}).Once().NotBefore(claim)
	db.EXPECT().RecordIssueSnapshot(mock.Anything, claimed, mock.Anything).Return(nil).Once()
	db.EXPECT().RecordTmpIgnoreWarning(mock.Anything, claimed, mock.Anything).Return(true, nil).Once()
	github.EXPECT().Run([]string{"issue", "comment", "1", "--repo", repo.FullName, "--body", TmpIgnoreWarningBody(repo.FullName, 1)}).
		Return(gh.Result{}).Once()
	db.EXPECT().EnqueuePlanning(mock.Anything, claimed, mock.MatchedBy(func(input map[string]any) bool {
		return input["parent_branch"] == "release" && input["branch"] == run.Branch && input["base_sha"] == tip && filepath.Base(input["worktree"].(string)) == run.Worktree
	})).Return(nil).Once()
	code, err := c.once([]config.Repository{repo}, []store.LauncherRun{run}, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())
}

func TestQueuedAlternateBaseResumeAfterFailedSnapshot(t *testing.T) {
	repo := launcherRepo(t)
	tip := publishAlternate(t, repo, "release")
	db, github := NewMockStore(t), NewMockGitHub(t)
	var log bytes.Buffer
	c := baseCycle(t, repo, db, github, &log)
	c.o.repoGiven, c.o.issueGiven, c.o.repo, c.o.issue = true, true, repo.FullName, 1
	run, err := store.NewClaim(repo.FullName, 1, "release", repo.ShortName(), c.id, time.Now())
	require.NoError(t, err)
	run.ID, run.Status, run.Branch, run.Worktree = "queued-id", "ready", "feature/recorded", "recorded"
	run.CommandQueued = true
	claimed := run
	claimed.Status = "claimed"
	open := gh.Result{Out: issueJSON("OPEN")}
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(open).Once()
	db.EXPECT().ClaimReady(mock.Anything, run, mock.Anything).Return(claimed, nil).Once()
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Code: 1}).Once()
	db.EXPECT().CancelClaim(mock.Anything, claimed, "issue_snapshot_read_failed", mock.Anything).Return(nil).Once()
	code, err := c.once([]config.Repository{repo}, []store.LauncherRun{run}, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())

	main := repo.MainCheckout()
	launcherGit(t, main, "fetch", "origin", "refs/heads/release:refs/remotes/origin/release")
	feature := launcherGit(t, main, "commit-tree", tip+"^{tree}", "-p", tip, "-m", "existing feature work")
	launcherGit(t, main, "branch", run.Branch, feature)
	run.PreviouslyClaimed = true
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(open).Twice()
	db.EXPECT().ClaimReady(mock.Anything, run, mock.Anything).Return(claimed, nil).Once()
	db.EXPECT().RecordIssueSnapshot(mock.Anything, claimed, mock.Anything).Return(nil).Once()
	tree := filepath.Join(repo.WorkspaceRoot, ".worktrees", run.Worktree)
	db.EXPECT().EnqueuePlanning(mock.Anything, claimed, mock.MatchedBy(func(input map[string]any) bool {
		return input["parent_branch"] == "release" && input["branch"] == run.Branch && input["worktree"] == tree && input["base_sha"] == tip
	})).Return(nil).Once()
	code, err = c.once([]config.Repository{repo}, []store.LauncherRun{run}, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())
	require.Equal(t, feature, launcherGit(t, tree, "rev-parse", "HEAD"))
}

func TestQueuedFirstClaimWithExistingFeature(t *testing.T) {
	for _, base := range []string{"release", "main"} {
		t.Run(base, func(t *testing.T) {
			repo := launcherRepo(t)
			main := repo.MainCheckout()
			tip := launcherGit(t, main, "rev-parse", "HEAD")
			if base == "release" {
				publishAlternate(t, repo, base)
			}
			db, github := NewMockStore(t), NewMockGitHub(t)
			var log bytes.Buffer
			c := baseCycle(t, repo, db, github, &log)
			c.o.repoGiven, c.o.issueGiven, c.o.repo, c.o.issue = true, true, repo.FullName, 1
			run, err := store.NewClaim(repo.FullName, 1, base, repo.ShortName(), c.id, time.Now())
			require.NoError(t, err)
			run.ID, run.Status, run.Branch, run.Worktree = "queued-id", "ready", "feature/recorded", "recorded"
			run.CommandQueued = true
			feature := launcherGit(t, main, "commit-tree", tip+"^{tree}", "-p", tip, "-m", "feature appeared while queued")
			launcherGit(t, main, "branch", run.Branch, feature)
			tree := filepath.Join(repo.WorkspaceRoot, ".worktrees", run.Worktree)

			claimed := run
			claimed.Status = "claimed"
			github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN")}).Twice()
			db.EXPECT().ClaimReady(mock.Anything, run, mock.Anything).Return(claimed, nil).Once()
			db.EXPECT().RecordIssueSnapshot(mock.Anything, claimed, mock.Anything).Return(nil).Once()
			if base == "release" {
				db.EXPECT().CancelClaim(mock.Anything, claimed, "workspace_preparation_failed", mock.Anything).
					RunAndReturn(func(_ context.Context, _ store.LauncherRun, _ string, closeIssue func() (bool, error)) error {
						closed, err := closeIssue()
						require.True(t, closed)
						return err
					}).Once()
				github.EXPECT().Run([]string{"issue", "close", "1", "--repo", repo.FullName}).Return(gh.Result{}).Once()
			} else {
				db.EXPECT().EnqueuePlanning(mock.Anything, claimed, mock.MatchedBy(func(input map[string]any) bool {
					return input["parent_branch"] == base && input["branch"] == run.Branch && input["worktree"] == tree && input["base_sha"] == tip
				})).Return(nil).Once()
			}

			code, err := c.once([]config.Repository{repo}, []store.LauncherRun{run}, 0)
			require.NoError(t, err)
			if base == "release" {
				require.Equal(t, 2, code, log.String())
				require.NoDirExists(t, tree)
				require.Contains(t, log.String(), "a local branch")
			} else {
				require.Zero(t, code, log.String())
				require.Equal(t, feature, launcherGit(t, tree, "rev-parse", "HEAD"))
			}
		})
	}
}

func TestLabelWithdrawnDuringBaseValidation(t *testing.T) {
	repo := launcherRepo(t)
	publishAlternate(t, repo, "release")
	db, github := NewMockStore(t), NewMockGitHub(t)
	var log bytes.Buffer
	c := baseCycle(t, repo, db, github, &log)
	probe := filepath.Join(t.TempDir(), "remote-checked")
	wrapBaseGit(t, &c, `
if [ "$3" = ls-remote ] && [ "$8" = refs/heads/release ]; then
  touch "$REMOTE_CHECKED"
fi`)
	c.environment = append(c.environment, "REMOTE_CHECKED="+probe)
	github.EXPECT().Run(listArgs(repo.FullName)).
		Return(gh.Result{Out: `[{"number":1}]`}).Once()
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready", "base:release")}).Once()
	github.EXPECT().Run(readyEventArgs(repo.FullName, 1)).Return(gh.Result{Out: "101\n"}).Once()
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Run(func(_ []string) {
		_, err := os.Stat(probe)
		require.NoError(t, err, "reverification must follow the origin check")
	}).Return(gh.Result{Out: issueJSON("OPEN", "base:release")}).Once()
	code, err := c.once([]config.Repository{repo}, nil, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())
	require.Contains(t, log.String(), "no longer eligible before claim")
	require.NoDirExists(t, repo.Worktree(1))
}

func TestCommandLosesInsertRace(t *testing.T) {
	repo := launcherRepo(t)
	db, github := NewMockStore(t), NewMockGitHub(t)
	c := baseCycle(t, repo, db, github, &bytes.Buffer{})

	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN")}).Once()
	conflict := &store.ExistingRunError{Run: store.LauncherRun{Run: store.Run{Repo: repo.FullName, Issue: 1, Status: "claimed"}, ID: "label-winner"}}
	db.EXPECT().EnqueueRun(mock.Anything, mock.Anything, mock.Anything).Return(store.LauncherRun{}, conflict).Once()
	id, err := c.enqueue(repo, 1, nil)
	require.NoError(t, err)
	require.Equal(t, "label-winner", id)
}

func TestDispatchReadySiblingUUIDsAndAdmitNewIssue(t *testing.T) {
	repo := launcherRepo(t)
	main := launcherGit(t, repo.MainCheckout(), "rev-parse", "HEAD")
	develop := publishAlternate(t, repo, "develop")
	db, github := NewMockStore(t), launcherGitHub(t)
	var log bytes.Buffer
	c := baseCycle(t, repo, db, github, &log)
	launcherFile(t, c.o.path, `{"max_active_runs":3}`)
	first, err := store.NewClaim(repo.FullName, 1, "main", repo.ShortName(), c.id, time.Now())
	require.NoError(t, err)
	second, err := store.NewClaim(repo.FullName, 1, "develop", repo.ShortName(), c.id, time.Now())
	require.NoError(t, err)
	first.ID, first.Status, first.CommandQueued = "11111111-1111-4111-8111-111111111111", "ready", true
	second.ID, second.Status, second.CommandQueued = "22222222-2222-4222-8222-222222222222", "ready", true
	second.Branch, second.Worktree = "feat/1-22222222", "1-22222222"

	github.EXPECT().Run(listArgs(repo.FullName)).Return(gh.Result{Out: `[{"number":1},{"number":2}]`}).Once()
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready")}).Times(4)
	github.EXPECT().Run(viewArgs(repo.FullName, 2)).Return(gh.Result{Out: strings.Replace(issueJSON("OPEN", "status:ready"), `"number":1`, `"number":2`, 1)}).Times(3)
	expectPlanning := func(run store.LauncherRun, sha string) {
		db.EXPECT().RecordIssueSnapshot(mock.Anything, run, mock.Anything).Return(nil).Once()
		db.EXPECT().EnqueuePlanning(mock.Anything, run, mock.MatchedBy(func(input map[string]any) bool {
			return input["base_sha"] == sha && input["branch"] == run.Branch && filepath.Base(input["worktree"].(string)) == run.Worktree
		})).Return(nil).Once()
	}
	for _, entry := range []struct {
		run store.LauncherRun
		sha string
	}{{first, main}, {second, develop}} {
		claimed := entry.run
		claimed.Status = "claimed"
		db.EXPECT().ClaimReady(mock.Anything, entry.run, mock.Anything).Return(claimed, nil).Once()
		expectPlanning(claimed, entry.sha)
	}
	third, err := store.NewClaim(repo.FullName, 2, "main", repo.ShortName(), c.id, time.Now())
	require.NoError(t, err)
	third.ID = "33333333-3333-4333-8333-333333333333"
	db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(func(run store.LauncherRun) bool { return run.Issue == 2 })).Return(third, nil).Once()
	expectPlanning(third, main)
	code, err := c.once([]config.Repository{repo}, []store.LauncherRun{first, second}, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())
	require.Equal(t, main, launcherGit(t, repo.Worktree(1), "rev-parse", "HEAD"))
	require.Equal(t, develop, launcherGit(t, filepath.Join(repo.WorkspaceRoot, ".worktrees", second.Worktree), "rev-parse", "HEAD"))
}

func TestLauncherRunSelector(t *testing.T) {
	repo := config.Repository{FullName: "o/r", Enabled: true}
	a := store.LauncherRun{ID: "11111111-1111-4111-8111-111111111111", Parent: "main", Branch: "feat/1", Run: store.Run{Repo: repo.FullName, Issue: 1, Status: "done"}}
	b := store.LauncherRun{ID: "22222222-2222-4222-8222-222222222222", Parent: "develop", Branch: "feat/1-22222222", Run: store.Run{Repo: repo.FullName, Issue: 1, Status: "ready"}}
	for _, id := range []string{"", b.ID} {
		db, github := NewMockStore(t), NewMockGitHub(t)
		var log bytes.Buffer
		c := cycle{ctx: t.Context(), db: db, gh: github, w: &log, o: options{repo: repo.FullName, repoGiven: true, issue: 1, issueGiven: true, runID: id}}
		want := store.AmbiguousRuns(repo.FullName, 1, []store.LauncherRun{a, b}).Error()
		if id != "" {
			foreign := b
			foreign.Issue = 2
			db.EXPECT().ResolveRun(mock.Anything, id, "", 0).Return(foreign, nil).Once()
			want = "the supplied run does not belong to the supplied issue"
		}
		code, err := c.once([]config.Repository{repo}, []store.LauncherRun{a, b}, 0)
		require.NoError(t, err)
		require.Equal(t, 2, code)
		require.Contains(t, log.String(), want)
	}
}

func TestEnqueueSiblingWithCanonicalWorktreePresent(t *testing.T) {
	repo := launcherRepo(t)
	base := "develop"
	publishAlternate(t, repo, base)
	launcherGit(t, repo.MainCheckout(), "worktree", "add", "-b", "feat/1", repo.Worktree(1), "main")
	db, github := NewMockStore(t), NewMockGitHub(t)
	var log bytes.Buffer
	c := baseCycle(t, repo, db, github, &log)
	const id = "22222222-2222-4222-8222-222222222222"
	const basename = "1-22222222"
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN")}).Times(4)
	db.EXPECT().EnqueueRun(mock.Anything, mock.MatchedBy(func(run store.LauncherRun) bool {
		return run.Parent == base
	}), mock.Anything).RunAndReturn(func(_ context.Context, run store.LauncherRun, validate func(store.LauncherRun, bool) error) (store.LauncherRun, error) {
		run.ID, run.Branch, run.Worktree = id, "feat/"+basename, basename
		return run, validate(run, false)
	}).Twice()

	got, err := c.enqueue(repo, 1, &base)
	require.NoError(t, err, log.String())
	require.Equal(t, id, got)
	require.NoDirExists(t, filepath.Join(repo.WorkspaceRoot, ".worktrees", basename))
	require.Equal(t, "feat/1", launcherGit(t, repo.Worktree(1), "branch", "--show-current"))

	require.NoError(t, os.Mkdir(filepath.Join(repo.WorkspaceRoot, ".worktrees", basename), 0700))
	_, err = c.enqueue(repo, 1, &base)
	require.ErrorContains(t, err, "already exists")
}
