package launcher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

func TestEnqueueBaseChoices(t *testing.T) {
	repo := launcherRepo(t)
	publishAlternate(t, repo, "release")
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
		{"two labels", "o/r#1", nil, []string{"base:main", "base:release"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{tc.ref}, tc.flags...)
			o, err := parseEnqueue(args)
			if tc.name == "repeated flags" {
				require.ErrorContains(t, err, "only once")
				return
			}
			require.NoError(t, err)
			require.Equal(t, repo.FullName, o.repo)
			require.Equal(t, 1, o.number)
			db, github := NewMockStore(t), NewMockGitHub(t)
			c := baseCycle(t, repo, db, github, &bytes.Buffer{})
			c.environment = append(c.environment, "GH_HOST=enterprise.example")
			db.EXPECT().GetLauncherRun(mock.Anything, repo.FullName, 1).Return(store.LauncherRun{}, pgx.ErrNoRows).Once()
			github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", tc.labels...)}).Once()
			if tc.base != "" {
				db.EXPECT().EnqueueRun(mock.Anything, mock.MatchedBy(func(r store.LauncherRun) bool {
					return r.Parent == tc.base && r.Branch == "feat/1" && r.Worktree == "1" && r.Generation() != "" && r.ReadyEvent == "" &&
						r.Mode() == "finite_steps" && r.Metadata["review_backend"] == "noninteractive" && r.Metadata["engineer_terminal_backend"] == "herdr"
				}), tc.base != "main").Return(store.LauncherRun{ID: "queued-run"}, nil).Once()
			}
			id, err := c.enqueue(repo, o.number, o.base)
			if tc.base == "" {
				require.ErrorContains(t, err, "base:")
				require.Empty(t, id)
			} else {
				require.NoError(t, err)
				require.Equal(t, "queued-run", id)
			}
		})
	}
}

func TestEnqueueUsesExplicitRepositoryConfig(t *testing.T) {
	repo := launcherRepo(t)
	home := t.TempDir()
	fallback := filepath.Join(home, ".config", "sushisoup", "repositories.yml")
	configPath := filepath.Join(repo.WorkspaceRoot, "runner.yml")
	configBody := func(enabled bool, base string) string {
		return fmt.Sprintf("repositories:\n- full_name: %s\n  enabled: %t\n  workspace_root: %s\n  default_branch: %s\n", repo.FullName, enabled, repo.WorkspaceRoot, base)
	}
	launcherFile(t, fallback, configBody(true, "other"))
	for _, name := range []string{"enabled", "disabled", "closed", "leftover"} {
		t.Run(name, func(t *testing.T) {
			launcherFile(t, configPath, configBody(name != "disabled", "main"))
			o, err := parseEnqueue([]string{"o/r#1", "--config", configPath})
			require.NoError(t, err)
			db, github := NewMockStore(t), NewMockGitHub(t)
			d := Dependencies{commandContext: context.Background(), Home: func() (string, error) { return home, nil }, GH: github,
				Open: func(context.Context) (Store, store.Identity, error) {
					require.NotEqual(t, "disabled", name)
					return db, store.Identity{Runner: "test", Machine: "test"}, nil
				},
			}
			if name != "disabled" {
				db.EXPECT().Close().Once()
				db.EXPECT().GetLauncherRun(mock.Anything, repo.FullName, 1).Return(store.LauncherRun{}, pgx.ErrNoRows).Once()
				response := issueJSON("OPEN")
				if name == "closed" {
					response = issueJSON("CLOSED")
				}
				if name == "leftover" {
					publishAlternate(t, repo, "release")
					launcherGit(t, repo.MainCheckout(), "branch", "feat/1")
					o.base = new("release")
				}
				github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: response}).Once()
			}
			if name == "enabled" {
				db.EXPECT().EnqueueRun(mock.Anything, mock.MatchedBy(func(r store.LauncherRun) bool { return r.Parent == "main" }), false).
					Return(store.LauncherRun{ID: "ready"}, nil).Once()
			}
			id, err := enqueueCommand(o, repo.WorkspaceRoot, d)
			switch name {
			case "enabled":
				require.NoError(t, err)
				require.Equal(t, "ready", id)
			case "disabled":
				require.ErrorContains(t, err, "not enabled")
			case "closed":
				require.ErrorContains(t, err, "must be open")
			case "leftover":
				require.ErrorContains(t, err, "a local branch")
			}
		})
	}
}

func TestExistingRunRefusal(t *testing.T) {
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
			c := cycle{ctx: context.Background(), db: db, gh: github, w: &bytes.Buffer{}}
			run := store.LauncherRun{Run: store.Run{Repo: "o/r", Issue: 1, Status: tc.status}, ID: "existing-id"}
			db.EXPECT().GetLauncherRun(mock.Anything, run.Repo, run.Issue).Return(run, nil).Once()
			if run.Status == "blocked" || run.Status == "cancelled" {
				db.EXPECT().CanResumeRun(mock.Anything, run.ID).Return(tc.canResume, nil).Once()
			}
			if tc.canResume {
				github.EXPECT().Run(viewArgs(run.Repo, run.Issue)).Return(gh.Result{Out: issueJSON(tc.state)}).Once()
			}
			id, err := c.enqueue(config.Repository{FullName: run.Repo}, run.Issue, nil)
			require.Empty(t, id)
			require.ErrorContains(t, err, "run existing-id already exists for o/r#1 (status "+tc.status+")")
			require.Equal(t, tc.hint, strings.Contains(err.Error(), "sushisoup resume"))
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
	c.environment = append(c.environment, "GH_HOST=enterprise.example")
	run, err := store.NewClaim(repo.FullName, 1, "release", repo.ShortName(), c.id, time.Now())
	require.NoError(t, err)
	run.ID, run.Status, run.Branch, run.Worktree = "queued-id", "ready", "feature/recorded", "recorded"
	run.CommandQueued, run.GuardUnusedFeature = true, true
	claimed := run
	claimed.Status = "claimed"
	github.EXPECT().Run([]string{"issue", "list", "--repo", "enterprise.example/o/r", "--label", "status:ready", "--state", "open", "--json", "number", "--limit", "50"}).
		Return(gh.Result{Out: "[]"}).Once()
	first := github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready", "base:main")}).Once()
	claim := db.EXPECT().ClaimReady(mock.Anything, run, mock.Anything).Return(claimed, nil).Once().NotBefore(first)
	issueURL := "https://github.com/o/r/issues/1"
	response := strings.Replace(issueJSON("OPEN"), "https://example.invalid/issue", issueURL, 1)
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: response}).Once().NotBefore(claim)
	db.EXPECT().RecordIssueSnapshot(mock.Anything, claimed, mock.Anything).Return(nil).Once()
	db.EXPECT().RecordTmpIgnoreWarning(mock.Anything, claimed, mock.Anything).Return(true, nil).Once()
	github.EXPECT().Run([]string{"issue", "comment", "1", "--repo", "github.com/o/r", "--body", TmpIgnoreWarningBody(repo.FullName, issueURL)}).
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
	publishAlternate(t, repo, "release")
	db, github := NewMockStore(t), NewMockGitHub(t)
	var log bytes.Buffer
	c := baseCycle(t, repo, db, github, &log)
	c.o.repoGiven, c.o.issueGiven, c.o.repo, c.o.issue = true, true, repo.FullName, 1
	run, err := store.NewClaim(repo.FullName, 1, "release", repo.ShortName(), c.id, time.Now())
	require.NoError(t, err)
	run.ID, run.Status = "queued-id", "ready"
	run.CommandQueued, run.GuardUnusedFeature = true, true
	claimed := run
	claimed.Status = "claimed"
	open := gh.Result{Out: issueJSON("OPEN")}
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(open).Once()
	db.EXPECT().ClaimReady(mock.Anything, run, mock.Anything).Return(claimed, nil).Once()
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Code: 1}).Once()
	db.EXPECT().CancelClaim(mock.Anything, claimed, "issue_snapshot_read_failed").Return(nil).Once()
	code, err := c.once([]config.Repository{repo}, []store.LauncherRun{run}, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())

	launcherGit(t, repo.MainCheckout(), "branch", "feat/1")
	run.PreviouslyClaimed = true
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(open).Twice()
	db.EXPECT().ClaimReady(mock.Anything, run, mock.Anything).Return(claimed, nil).Once()
	db.EXPECT().RecordIssueSnapshot(mock.Anything, claimed, mock.Anything).Return(nil).Once()
	db.EXPECT().CancelClaim(mock.Anything, claimed, "workspace_preparation_failed").Return(nil).Once()
	code, err = c.once([]config.Repository{repo}, []store.LauncherRun{run}, 0)
	require.NoError(t, err)
	require.Equal(t, 2, code, log.String())
	require.NoDirExists(t, repo.Worktree(1))
	require.Contains(t, log.String(), "a local branch")
}

func TestLabelWithdrawnDuringBaseValidation(t *testing.T) {
	repo := launcherRepo(t)
	publishAlternate(t, repo, "release")
	db, github := NewMockStore(t), NewMockGitHub(t)
	var log bytes.Buffer
	c := baseCycle(t, repo, db, github, &log)
	host := "enterprise.example"
	probe := filepath.Join(t.TempDir(), "remote-checked")
	wrapBaseGit(t, &c, `
if [ "$3" = ls-remote ] && [ "$8" = refs/heads/release ]; then
  touch "$REMOTE_CHECKED"
fi`)
	c.environment = append(c.environment, "GH_HOST="+host, "REMOTE_CHECKED="+probe)
	github.EXPECT().Run([]string{"issue", "list", "--repo", host + "/o/r", "--label", "status:ready", "--state", "open", "--json", "number", "--limit", "50"}).
		Return(gh.Result{Out: `[{"number":1}]`}).Once()
	github.EXPECT().Run(issueReadArgs(repo.FullName, 1, host)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready", "base:release")}).Once()
	args := readyEventArgs(repo.FullName, 1)
	args[3] = host
	github.EXPECT().Run(args).Return(gh.Result{Out: "101\n"}).Once()
	github.EXPECT().Run(issueReadArgs(repo.FullName, 1, host)).Run(func(_ []string) {
		_, err := os.Stat(probe)
		require.NoError(t, err, "reverification must follow the origin check")
	}).Return(gh.Result{Out: issueJSON("OPEN", "base:release")}).Once()
	code, err := c.once([]config.Repository{repo}, nil, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())
	require.Contains(t, log.String(), "no longer eligible before claim")
	require.NoDirExists(t, repo.Worktree(1))
}

func TestBaseRefusalCommentUsesIssueHost(t *testing.T) {
	repo := launcherRepo(t)
	db, github := NewMockStore(t), NewMockGitHub(t)
	var log bytes.Buffer
	c := baseCycle(t, repo, db, github, &log)
	host := "enterprise.example"
	c.environment = append(c.environment, "GH_HOST="+host)
	c.o.repoGiven, c.o.issueGiven, c.o.repo, c.o.issue = true, true, repo.FullName, 1
	github.EXPECT().Run(issueReadArgs(repo.FullName, 1, host)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready", "base:one", "base:two")}).Once()
	timeline := readyEventArgs(repo.FullName, 1)
	timeline[3] = host
	github.EXPECT().Run(timeline).Return(gh.Result{Out: "101\n"}).Once()
	comments := baseRefusalCommentsArgs(repo.FullName, 1)
	comments[3] = host
	github.EXPECT().Run(comments).Return(gh.Result{Out: "[[]]"}).Once()
	github.EXPECT().Run(mock.MatchedBy(func(args []string) bool {
		return len(args) == 7 && args[4] == host+"/o/r" && strings.Contains(args[6], "sushisoup:base-refused:101")
	})).Return(gh.Result{}).Once()
	code, err := c.once([]config.Repository{repo}, nil, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())
}

func TestCommandLosesInsertRace(t *testing.T) {
	repo := launcherRepo(t)
	db, github := NewMockStore(t), NewMockGitHub(t)
	c := baseCycle(t, repo, db, github, &bytes.Buffer{})
	db.EXPECT().GetLauncherRun(mock.Anything, repo.FullName, 1).Return(store.LauncherRun{}, pgx.ErrNoRows).Once()
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN")}).Once()
	conflict := &store.ExistingRunError{Run: store.LauncherRun{Run: store.Run{Repo: repo.FullName, Issue: 1, Status: "claimed"}, ID: "label-winner"}}
	db.EXPECT().EnqueueRun(mock.Anything, mock.Anything, false).Return(store.LauncherRun{}, conflict).Once()
	_, err := c.enqueue(repo, 1, nil)
	require.True(t, errors.Is(err, conflict))
}
