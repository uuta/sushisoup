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
	"github.com/uuta/sushisoup/internal/store"
)

func publicIssueJSON(state string, labels ...string) string {
	return strings.Replace(issueJSON(state, labels...), "https://example.invalid/issue", "https://github.com/o/r/issues/1", 1)
}

func enqueueFixture(t *testing.T, repo config.Repository) (*MockStore, *MockGitHub, func(...string) (int, string, string)) {
	t.Helper()
	github := NewMockGitHub(t)
	db, run := enqueueFixtureWithGitHub(t, repo, github)
	return db, github, run
}

func enqueueFixtureWithGitHub(t *testing.T, repo config.Repository, github GitHub) (*MockStore, func(...string) (int, string, string)) {
	t.Helper()
	home := t.TempDir()
	launcherFile(t, filepath.Join(home, ".config/sushisoup/repositories.yml"), fmt.Sprintf(`repositories:
  - full_name: %s
    workspace_root: %q
    default_branch: %s
    enabled: %t
`, repo.FullName, repo.WorkspaceRoot, repo.DefaultBranch, repo.Enabled))
	db := NewMockStore(t)
	d := Dependencies{
		Lookup: func(key string) string {
			if key == "HOME" {
				return home
			}
			return ""
		},
		Open: func(context.Context) (Store, store.Identity, error) {
			db.EXPECT().Close().Once()
			return db, store.Identity{Runner: "runner", Machine: "machine"}, nil
		},
		GH: github,
	}
	run := func(args ...string) (int, string, string) {
		var out, stderr bytes.Buffer
		code := enqueueCommand(args, home, func() (Dependencies, bool) { return d, true }, &out, &stderr)
		return code, out.String(), stderr.String()
	}
	return db, run
}

func TestRunCommandBaseSelection(t *testing.T) {
	for _, tc := range []struct {
		name, ref, parent, diagnostic string
		flags, labels                 []string
		leftover                      bool
	}{
		{name: "default with short reference", ref: "o/r#1", parent: "main"},
		{name: "label with issue URL", ref: "https://github.com/o/r/issues/1", labels: []string{"base:release"}, parent: "release"},
		{name: "split flag", flags: []string{"--base", "release"}, parent: "release"},
		{name: "equals flag", flags: []string{"--base=release"}, parent: "release"},
		{name: "flag and different label", flags: []string{"--base=main"}, labels: []string{"base:release"}, diagnostic: "cannot be combined"},
		{name: "flag and equal label", flags: []string{"--base", "release"}, labels: []string{"base:release"}, diagnostic: "cannot be combined"},
		{name: "flag and several labels", flags: []string{"--base=main"}, labels: []string{"base:main", "base:release"}, diagnostic: "cannot be combined"},
		{name: "two split flags", flags: []string{"--base", "main", "--base", "release"}, diagnostic: "only once"},
		{name: "two equals flags", flags: []string{"--base=main", "--base=release"}, diagnostic: "only once"},
		{name: "split then equals", flags: []string{"--base", "main", "--base=release"}, diagnostic: "only once"},
		{name: "equals then split", flags: []string{"--base=main", "--base", "release"}, diagnostic: "only once"},
		{name: "two labels", labels: []string{"base:main", "base:release"}, diagnostic: "more than one"},
		{name: "invalid ref", flags: []string{"--base=release..next"}, diagnostic: "valid"},
		{name: "own branch", flags: []string{"--base=feat/1"}, diagnostic: "feature branch"},
		{name: "missing on origin", flags: []string{"--base=missing"}, diagnostic: "missing on origin"},
		{name: "leftover", flags: []string{"--base=release"}, diagnostic: "a local branch", leftover: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := launcherRepo(t)
			publishAlternate(t, repo, "release")
			if tc.leftover {
				launcherGit(t, repo.MainCheckout(), "branch", "feat/1", "main")
			}
			db, github, run := enqueueFixture(t, repo)
			if tc.diagnostic != "only once" {
				github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: publicIssueJSON("OPEN", tc.labels...)}).Once()
				db.EXPECT().GetLauncherRun(mock.Anything, repo.FullName, 1).Return(store.LauncherRun{}, pgx.ErrNoRows).Once()
			}
			if tc.parent != "" {
				db.EXPECT().EnqueueRun(mock.Anything, mock.MatchedBy(func(r store.LauncherRun) bool {
					return r.Status == "ready" && r.Parent == tc.parent && r.Branch == "feat/1" && r.Worktree == "1" &&
						r.Lease == nil && r.LockedBy == nil && r.Generation() != "" && r.ReadyEvent == "" &&
						r.Mode() == "finite_steps" && r.Metadata["review_backend"] == "noninteractive" && r.Metadata["engineer_terminal_backend"] == "herdr"
				})).Return(store.LauncherRun{ID: "queued-id"}, nil).Once()
			}
			ref := tc.ref
			if ref == "" {
				ref = "o/r#1"
			}
			code, out, stderr := run(append([]string{ref}, tc.flags...)...)
			if tc.diagnostic != "" {
				require.Equal(t, 2, code)
				require.Empty(t, out)
				require.Contains(t, stderr, tc.diagnostic)
				return
			}
			require.Zero(t, code, stderr)
			require.Equal(t, "queued-id\n", out)
			require.Empty(t, stderr)
		})
	}
}

func TestRunCommandIssueEligibility(t *testing.T) {
	for _, tc := range []struct {
		name, ref, state, diagnostic string
		disabled                     bool
	}{
		{name: "closed", ref: "o/r#1", state: "CLOSED", diagnostic: "not an open issue"},
		{name: "disabled", ref: "o/r#1", disabled: true, diagnostic: "enabled repository"},
		{name: "missing", ref: "o/other#1", diagnostic: "enabled repository"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := config.Repository{FullName: "o/r", WorkspaceRoot: t.TempDir(), DefaultBranch: "main", Enabled: !tc.disabled}
			db, github, run := enqueueFixture(t, repo)
			if tc.state != "" {
				github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: publicIssueJSON(tc.state)}).Once()
				db.EXPECT().GetLauncherRun(mock.Anything, repo.FullName, 1).Return(store.LauncherRun{}, pgx.ErrNoRows).Once()
			}
			code, out, stderr := run(tc.ref)
			require.Equal(t, 2, code)
			require.Empty(t, out)
			require.Contains(t, stderr, tc.diagnostic)
		})
	}
}

func TestRunCommandReportsExistingRun(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		resumable    bool
		conflict     bool
		closed       bool
	}{
		{name: "ready", status: "ready"},
		{name: "claimed", status: "claimed"},
		{name: "pm_started", status: "pm_started"},
		{name: "engineering", status: "engineering"},
		{name: "reviewing", status: "reviewing"},
		{name: "fixing", status: "fixing"},
		{name: "pr_open", status: "pr_open"},
		{name: "pr_watching", status: "pr_watching"},
		{name: "ready_to_merge", status: "ready_to_merge"},
		{name: "done", status: "done"},
		{name: "blocked", status: "blocked", resumable: true},
		{name: "cancelled", status: "cancelled", resumable: true},
		{name: "cancelled with PR", status: "cancelled"},
		{name: "cancelled pending cleanup", status: "cancelled"},
		{name: "blocked legacy", status: "blocked"},
		{name: "blocked closed", status: "blocked", closed: true},
		{name: "label inserted after command read", status: "claimed", conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := config.Repository{FullName: "o/r", WorkspaceRoot: t.TempDir(), DefaultBranch: "main", Enabled: true}
			db, github, run := enqueueFixture(t, repo)
			state := "OPEN"
			if tc.closed {
				state = "CLOSED"
			}
			labels := []string{"base:missing"}
			if tc.conflict {
				labels = nil
			}
			github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: publicIssueJSON(state, labels...)}).Once()
			existing := store.LauncherRun{ID: "existing-id", Run: store.Run{Status: tc.status}}
			if tc.conflict {
				read := db.EXPECT().GetLauncherRun(mock.Anything, repo.FullName, 1).Return(store.LauncherRun{}, pgx.ErrNoRows).Once()
				insert := db.EXPECT().EnqueueRun(mock.Anything, mock.Anything).Return(store.LauncherRun{}, pgx.ErrNoRows).Once().NotBefore(read)
				db.EXPECT().GetLauncherRun(mock.Anything, repo.FullName, 1).Return(existing, nil).Once().NotBefore(insert)
			} else {
				db.EXPECT().GetLauncherRun(mock.Anything, repo.FullName, 1).Return(existing, nil).Once()
			}
			if !tc.closed {
				var err error
				if !tc.resumable {
					err = errors.New("resume ineligible")
				}
				db.EXPECT().CheckResumeEligibility(mock.Anything, "existing-id").Return(err).Once()
			}
			code, out, stderr := run("o/r#1")
			require.Equal(t, 2, code)
			require.Empty(t, out)
			require.Contains(t, stderr, "run existing-id (status "+tc.status+")")
			if tc.resumable {
				require.Contains(t, stderr, "sushisoup resume o/r#1")
			} else {
				require.NotContains(t, stderr, "sushisoup resume")
			}
		})
	}
}

func TestQueuedDispatch(t *testing.T) {
	for _, scenario := range []string{"label-withdrawn", "work-before-claim", "work-before-resumed-claim", "work-during-fetch", "stale-selection", "prepared-resume-reuses"} {
		t.Run(scenario, func(t *testing.T) {
			repo := launcherRepo(t)
			tip := publishAlternate(t, repo, "release")
			main := repo.MainCheckout()
			mainTip := launcherGit(t, main, "rev-parse", "HEAD")
			db, github := NewMockStore(t), NewMockGitHub(t)
			var log bytes.Buffer
			c := baseCycle(t, repo, db, github, &log)
			queued, err := store.NewQueuedRun(repo.FullName, 1, "release", repo.ShortName(), c.id)
			require.NoError(t, err)
			queued.ID, queued.FirstQueuedStart, queued.QueuedWorkspacePending = "queued-id", true, true
			// Label discovery began before the withdrawal. The durable row
			// still authorizes the dispatch and its recorded base.
			github.EXPECT().Run(listArgs(repo.FullName)).Return(gh.Result{Out: `[{"number":1}]`}).Once()
			github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "base:main")}).Once()

			switch scenario {
			case "work-before-claim", "work-before-resumed-claim":
				queued.FirstQueuedStart = scenario == "work-before-claim"
				launcherGit(t, main, "branch", "feat/1", "main")
			default:
				if scenario == "prepared-resume-reuses" {
					queued.FirstQueuedStart, queued.QueuedWorkspacePending = false, false
					launcherGit(t, main, "fetch", "origin", "+refs/heads/release:refs/remotes/origin/release")
					launcherGit(t, main, "worktree", "add", "-b", queued.Branch, repo.Worktree(1), tip)
					launcherGit(t, repo.Worktree(1), "commit", "--allow-empty", "-m", "preserve prepared workspace")
				}
				claimed, err := store.NewClaim(repo.FullName, 1, "release", repo.ShortName(), c.id, time.Now())
				require.NoError(t, err)
				claimed.ID = queued.ID
				switch scenario {
				case "stale-selection":
					db.EXPECT().ClaimReady(mock.Anything, queued, "", c.id, mock.Anything).Return(store.LauncherRun{}, pgx.ErrNoRows).Once()
				default:
					db.EXPECT().ClaimReady(mock.Anything, queued, "", c.id, mock.Anything).Return(claimed, nil).Once()
					github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "base:missing")}).Once()
					db.EXPECT().RecordIssueSnapshot(mock.Anything, claimed, mock.Anything).Return(nil).Once()
				}
				if scenario == "work-during-fetch" {
					wrapBaseGit(t, &c, `
if [ "$3" = fetch ]; then
  "$REAL_GIT" "$@"
  exec "$REAL_GIT" -C "$2" worktree add -b feat/1 "$2/../.worktrees/1" main
fi`)
					db.EXPECT().CancelClaim(mock.Anything, claimed, "workspace_preparation_failed").Return(nil).Once()
				}
				if scenario == "label-withdrawn" || scenario == "prepared-resume-reuses" {
					db.EXPECT().EnqueuePlanning(mock.Anything, claimed, mock.MatchedBy(func(input map[string]any) bool {
						return input["parent_branch"] == "release" && input["base_sha"] == tip &&
							input["branch"] == queued.Branch && input["worktree"] == repo.Worktree(1)
					})).Return(nil).Once()
				}
			}
			code, err := c.once([]config.Repository{repo}, []store.LauncherRun{queued}, 0)
			require.NoError(t, err)
			switch scenario {
			case "label-withdrawn":
				require.Zero(t, code, log.String())
				require.Equal(t, tip, launcherGit(t, repo.Worktree(1), "rev-parse", "HEAD"))
			case "work-before-claim", "work-before-resumed-claim":
				require.Zero(t, code, log.String())
				require.Contains(t, log.String(), "already exists")
				require.Equal(t, mainTip, launcherGit(t, main, "rev-parse", "feat/1"))
			case "prepared-resume-reuses":
				require.Zero(t, code, log.String())
				require.Equal(t, "preserve prepared workspace", launcherGit(t, repo.Worktree(1), "log", "-1", "--format=%s"))
			case "work-during-fetch":
				require.Equal(t, 2, code, log.String())
				require.Contains(t, log.String(), "appeared during fetch")
				require.Equal(t, mainTip, launcherGit(t, repo.Worktree(1), "rev-parse", "HEAD"))
			case "stale-selection":
				require.Zero(t, code, log.String())
				require.NoDirExists(t, repo.Worktree(1))
			}
		})
	}
}

func TestLabelInsertLosesToQueuedRun(t *testing.T) {
	repo := launcherRepo(t)
	db, github := NewMockStore(t), NewMockGitHub(t)
	var log bytes.Buffer
	c := baseCycle(t, repo, db, github, &log)
	github.EXPECT().Run(listArgs(repo.FullName)).Return(gh.Result{Out: `[{"number":1}]`}).Once()
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready")}).Twice()
	github.EXPECT().Run(readyEventArgs(repo.FullName, 1)).Return(gh.Result{Out: "101\n"}).Once()
	// The ready row was inserted after this launcher read its candidates.
	db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(func(run store.LauncherRun) bool {
		return run.Status == "claimed" && run.ReadyEvent == "101"
	})).Return(store.LauncherRun{}, pgx.ErrNoRows).Once()
	code, err := c.once([]config.Repository{repo}, nil, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())
	require.NoDirExists(t, repo.Worktree(1))
}

func TestRunCommandUsesSelectedRunnerConfig(t *testing.T) {
	repo := launcherRepo(t)
	db, github, run := enqueueFixture(t, repo)
	path := filepath.Join(t.TempDir(), "runner-repositories.yml")
	launcherFile(t, path, fmt.Sprintf(`repositories:
  - full_name: o/r
    workspace_root: %q
    default_branch: runner-base
`, repo.WorkspaceRoot))
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: publicIssueJSON("OPEN")}).Once()
	db.EXPECT().GetLauncherRun(mock.Anything, repo.FullName, 1).Return(store.LauncherRun{}, pgx.ErrNoRows).Once()
	db.EXPECT().EnqueueRun(mock.Anything, mock.MatchedBy(func(r store.LauncherRun) bool {
		return r.Parent == "runner-base"
	})).Return(store.LauncherRun{ID: "from-runner-config"}, nil).Once()

	code, out, stderr := run("o/r#1", "--config", path)
	require.Zero(t, code, stderr)
	require.Equal(t, "from-runner-config\n", out)
	require.Empty(t, stderr)
}

func TestRunCommandPinsIssueURLHost(t *testing.T) {
	repo := launcherRepo(t)
	bin := t.TempDir()
	fakeGH := filepath.Join(bin, "gh")
	launcherFile(t, fakeGH, `#!/bin/sh
if [ "$GH_HOST" != enterprise.example ] || [ "$1 $2 $3 $4" != "api graphql --hostname github.com" ]; then
  echo 'unexpected issue host' >&2
  exit 1
fi
printf '%s\n' '{"number":1,"title":"Public issue","url":"https://github.com/o/r/issues/1","body":"Public contract","state":"OPEN","labels":[]}'
`)
	require.NoError(t, os.Chmod(fakeGH, 0700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_HOST", "enterprise.example")
	db, run := enqueueFixtureWithGitHub(t, repo, gh.WithEnvironment(os.Environ()))
	db.EXPECT().GetLauncherRun(mock.Anything, repo.FullName, 1).Return(store.LauncherRun{}, pgx.ErrNoRows).Once()
	db.EXPECT().EnqueueRun(mock.Anything, mock.Anything).Return(store.LauncherRun{ID: "public-issue-run"}, nil).Once()

	code, out, stderr := run("https://github.com/o/r/issues/1")
	require.Zero(t, code, stderr)
	require.Equal(t, "public-issue-run\n", out)
	require.Empty(t, stderr)
}

func TestRunCommandRefusesIssueURLMismatch(t *testing.T) {
	repo := launcherRepo(t)
	_, github, run := enqueueFixture(t, repo)
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{
		Out: strings.Replace(publicIssueJSON("OPEN", "base:enterprise"), "github.com", "enterprise.example", 1),
	}).Once()

	code, out, stderr := run("https://github.com/o/r/issues/1")
	require.Equal(t, 2, code)
	require.Empty(t, out)
	require.Contains(t, stderr, "outside the requested coordinates")
}
