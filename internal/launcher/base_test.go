package launcher

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/store"
)

func TestChooseBase(t *testing.T) {
	for _, tc := range []struct {
		name     string
		labels   []string
		want     string
		explicit bool
	}{
		{"default", []string{"Base:release", " base:release", "base"}, "main", false},
		{"alternate", []string{"status:ready", "base:release/next"}, "release/next", true},
		{"explicit default", []string{"base:main"}, "main", true},
		{"two", []string{"base:main", "base:release"}, "", true},
		{"empty", []string{"base:"}, "", true},
		{"option", []string{"base:--upload-pack=x"}, "", true},
		{"force marker", []string{"base:+release"}, "", true},
		{"invalid Git ref", []string{"base:release..next"}, "", true},
		{"NUL", []string{"base:release\x00next"}, "", true},
		{"unicode whitespace", []string{"base:release\u2003next"}, "", true},
		{"issue branch", []string{"base:feat/42"}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, explicit, err := chooseBase("main", tc.labels, 42, func(ref string) (bool, error) {
				result := git(".", "check-ref-format", ref)
				require.Contains(t, []int{0, 1}, result.Code)
				return result.Code == 0, nil
			})
			require.Equal(t, tc.explicit, explicit)
			if tc.want == "" {
				var refusal baseRefusal
				require.ErrorAs(t, err, &refusal)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
		})
	}
}

func publishAlternate(t *testing.T, repo config.Repository, branch string) string {
	t.Helper()
	main := repo.MainCheckout()
	tip := launcherGit(t, main, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "alternate tip")
	launcherGit(t, main, "push", "origin", tip+":refs/heads/"+branch)
	launcherGit(t, main, "update-ref", "-d", "refs/remotes/origin/"+branch)
	return tip
}

func baseCycle(t *testing.T, repo config.Repository, db *MockStore, github *MockGitHub, log *bytes.Buffer) cycle {
	t.Helper()
	path := filepath.Join(repo.WorkspaceRoot, "config.json")
	launcherFile(t, path, `{"max_active_runs":1}`)
	return cycle{ctx: context.Background(), db: db, gh: github, id: store.Identity{Runner: "runner", Machine: "machine"}, w: log, o: options{path: path}}
}

func TestBaseSelectionContinuesWithinRepository(t *testing.T) {
	for _, name := range []string{"multiple labels", "missing branch", "failed read", "truncated labels", "unavailable remote", "unclear remote"} {
		t.Run(name, func(t *testing.T) {
			repo := launcherRepo(t)
			tip := publishAlternate(t, repo, "release")
			main := repo.MainCheckout()
			db, github := NewMockStore(t), launcherGitHub(t)
			var log bytes.Buffer
			c := baseCycle(t, repo, db, github, &log)
			first := gh.Result{Out: issueJSON("OPEN", "status:ready", "base:main", "base:release")}
			var diagnostic string
			switch name {
			case "multiple labels":
				diagnostic = "more than one"
			case "missing branch":
				first.Out = issueJSON("OPEN", "status:ready", "base:missing")
				diagnostic = "missing on origin"
			case "failed read", "truncated labels":
				first = gh.Result{Code: 1, Err: "GitHub issue read failed"}
				if name == "truncated labels" {
					first.Err = "issue labels truncated"
				}
				diagnostic = "pre-claim issue read failed"
			case "unavailable remote", "unclear remote":
				first.Out = issueJSON("OPEN", "status:ready", "base:unavailable")
				diagnostic = "could not confirm origin branch"
				code, out := "128", ""
				if name == "unclear remote" {
					code, out = "0", "indeterminate"
				}
				wrapBaseGit(t, &c, fmt.Sprintf(`
if [ "$3" = ls-remote ] && [ "$8" = refs/heads/unavailable ]; then
  printf '%%s' '%s'
  exit %s
fi`, out, code))
			}
			github.EXPECT().Run(listArgs(repo.FullName)).Return(gh.Result{Out: `[{"number":1},{"number":2,"labels":[{"name":"base:misleading"}]}]`}).Once()
			github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(first).Once()
			refused := name == "multiple labels" || name == "missing branch"
			if refused {
				github.EXPECT().Run(baseRefusalCommentsArgs(repo.FullName, 1)).Return(gh.Result{Out: `[[]]`}).Once()
				github.EXPECT().Run(mock.MatchedBy(func(args []string) bool {
					return len(args) == 7 && args[0] == "issue" && args[1] == "comment" && args[2] == "1" && strings.Contains(args[6], diagnostic)
				})).Return(gh.Result{}).Once()
			}
			second := strings.Replace(issueJSON("OPEN", "status:ready", "base:release"), `"number":1`, `"number":2`, 1)
			github.EXPECT().Run(viewArgs(repo.FullName, 2)).Return(gh.Result{Out: second}).Once()
			db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(func(run store.LauncherRun) bool {
				return run.Issue == 2 && run.Parent == "release"
			})).RunAndReturn(func(_ context.Context, run store.LauncherRun) (store.LauncherRun, error) { return run, nil }).Once()
			db.EXPECT().RecordIssueSnapshot(mock.Anything, mock.Anything, mock.MatchedBy(func(s store.IssueSnapshot) bool {
				return strings.Join(s.Labels, ",") == "status:ready,base:release"
			})).Return(nil).Once()
			db.EXPECT().EnqueuePlanning(mock.Anything, mock.Anything, mock.MatchedBy(func(input map[string]any) bool {
				return input["parent_branch"] == "release" && input["base_sha"] == tip
			})).Return(nil).Once()

			code, err := c.once([]config.Repository{repo}, nil, 0)
			require.NoError(t, err)
			require.Zero(t, code, log.String())
			require.Contains(t, log.String(), diagnostic)
			require.Equal(t, refused, strings.Contains(log.String(), "REFUSED:"))
			require.NoDirExists(t, repo.Worktree(1))
			require.Equal(t, tip, launcherGit(t, repo.Worktree(2), "rev-parse", "HEAD"))
			require.Equal(t, "main", launcherGit(t, main, "branch", "--show-current"))
		})
	}
}

func TestBaseSelectionExistingFeature(t *testing.T) {
	for _, kind := range []string{"worktree", "local branch", "origin branch", "cached origin branch"} {
		for _, base := range []string{"main", "release"} {
			// The extra uncached case exercises the alternate-base origin probe.
			if base == "main" && kind == "origin branch" {
				continue
			}
			t.Run(kind+"/"+base, func(t *testing.T) {
				repo := launcherRepo(t)
				alternate := publishAlternate(t, repo, "release")
				main := repo.MainCheckout()
				tip := launcherGit(t, main, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "existing work")
				switch kind {
				case "worktree":
					launcherGit(t, main, "worktree", "add", "-b", "feat/1", repo.Worktree(1), tip)
				case "local branch":
					launcherGit(t, main, "branch", "feat/1", tip)
				case "origin branch", "cached origin branch":
					launcherGit(t, main, "push", "origin", tip+":refs/heads/feat/1")
					if kind == "origin branch" {
						launcherGit(t, main, "update-ref", "-d", "refs/remotes/origin/feat/1")
					}
				}
				refs := launcherGit(t, main, "show-ref")
				db, github := NewMockStore(t), launcherGitHub(t)
				var log bytes.Buffer
				c := baseCycle(t, repo, db, github, &log)
				c.o.repoGiven, c.o.issueGiven, c.o.repo, c.o.issue = true, true, repo.FullName, 1
				labels := []string{"status:ready"}
				if base != "main" {
					labels = append(labels, "base:"+base)
				} else {
					db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(func(run store.LauncherRun) bool { return run.Parent == "main" })).
						RunAndReturn(func(_ context.Context, run store.LauncherRun) (store.LauncherRun, error) { return run, nil }).Once()
					db.EXPECT().RecordIssueSnapshot(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
					db.EXPECT().EnqueuePlanning(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
				}
				if base != "main" {
					github.EXPECT().Run(baseRefusalCommentsArgs(repo.FullName, 1)).Return(gh.Result{
						Out: `[[{"body":"<!-- sushisoup:base-refused:101 -->"}]]`,
					}).Once()
				}
				github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", labels...)}).Once()
				code, err := c.once([]config.Repository{repo}, nil, 0)
				require.NoError(t, err)
				require.Zero(t, code, log.String())
				if base != "main" {
					require.Equal(t, refs, launcherGit(t, main, "show-ref"))
					require.Contains(t, log.String(), "already exists for feature branch feat/1")
					if kind != "worktree" {
						require.NoDirExists(t, repo.Worktree(1))
						return
					}
				}
				require.Equal(t, tip, launcherGit(t, repo.Worktree(1), "rev-parse", "HEAD"))
				require.NotEqual(t, alternate, tip)
			})
		}
	}
}

func wrapBaseGit(t *testing.T, c *cycle, script string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "git")
	require.NoError(t, os.WriteFile(wrapper, []byte("#!/bin/sh\nset -eu\n"+script+"\nexec \"$REAL_GIT\" \"$@\"\n"), 0700))
	c.environment = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "REAL_GIT="+realGit)
}

func TestAlternateBaseResume(t *testing.T) {
	repo := launcherRepo(t)
	tip := publishAlternate(t, repo, "release")
	db, github := NewMockStore(t), launcherGitHub(t)
	var log bytes.Buffer
	c := baseCycle(t, repo, db, github, &log)
	c.o.repoGiven, c.o.issueGiven, c.o.repo, c.o.issue = true, true, repo.FullName, 1

	var row store.LauncherRun
	claim := func(run store.LauncherRun) bool { return run.Parent == "release" }
	db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(claim)).
		RunAndReturn(func(_ context.Context, run store.LauncherRun) (store.LauncherRun, error) {
			row = run
			return run, nil
		}).Once()
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready", "base:release")}).Once()
	db.EXPECT().RecordIssueSnapshot(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
	db.EXPECT().EnqueuePlanning(mock.Anything, mock.Anything, mock.Anything).Return(fmt.Errorf("planned enqueue failure")).Once()
	db.EXPECT().CancelClaim(mock.Anything, mock.Anything, "finite_planning_enqueue_failed").Return(nil).Once()
	code, err := c.once([]config.Repository{repo}, nil, 0)
	require.NoError(t, err)
	require.Equal(t, 2, code, log.String())

	wt := repo.Worktree(1)
	require.Equal(t, tip, launcherGit(t, wt, "rev-parse", "HEAD"))
	launcherGit(t, wt, "commit", "--allow-empty", "-m", "existing feature work")
	feature := launcherGit(t, wt, "rev-parse", "HEAD")
	row.Status = "ready"
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready", "base:main", "base:missing")}).Once()
	db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(claim)).
		RunAndReturn(func(_ context.Context, run store.LauncherRun) (store.LauncherRun, error) { return run, nil }).Once()
	db.EXPECT().RecordIssueSnapshot(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
	db.EXPECT().EnqueuePlanning(mock.Anything, mock.Anything, mock.MatchedBy(func(input map[string]any) bool {
		return input["parent_branch"] == "release" && input["base_sha"] == tip
	})).Return(nil).Once()
	code, err = c.once([]config.Repository{repo}, []store.LauncherRun{row}, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())
	require.Equal(t, feature, launcherGit(t, wt, "rev-parse", "HEAD"))
}

func TestAlternateBasePreparationRefusesLateFeature(t *testing.T) {
	for _, scenario := range []struct {
		name, script, diagnostic string
		worktree                 bool
	}{
		{
			name: "worktree during fetch",
			script: `
if [ "$3" = fetch ]; then
  "$REAL_GIT" "$@"
  exec "$REAL_GIT" -C "$2" worktree add -b feat/1 "$2/../.worktrees/1" main
fi`,
			diagnostic: "appeared during fetch",
			worktree:   true,
		},
		{
			name: "branch at worktree add",
			script: `
if [ "$3" = worktree ] && [ "$4" = add ]; then
  "$REAL_GIT" -C "$2" branch feat/1 main
fi`,
			diagnostic: "already exists",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			repo := launcherRepo(t)
			publishAlternate(t, repo, "release")
			main := repo.MainCheckout()
			mainTip := launcherGit(t, main, "rev-parse", "HEAD")
			db, github := NewMockStore(t), launcherGitHub(t)
			var log bytes.Buffer
			c := baseCycle(t, repo, db, github, &log)
			c.o.repoGiven, c.o.issueGiven, c.o.repo, c.o.issue = true, true, repo.FullName, 1
			wrapBaseGit(t, &c, scenario.script)
			github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready", "base:release")}).Once()
			db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(func(run store.LauncherRun) bool { return run.Parent == "release" })).
				RunAndReturn(func(_ context.Context, run store.LauncherRun) (store.LauncherRun, error) { return run, nil }).Once()
			db.EXPECT().RecordIssueSnapshot(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			db.EXPECT().CancelClaim(mock.Anything, mock.Anything, "workspace_preparation_failed").Return(nil).Once()

			code, err := c.once([]config.Repository{repo}, nil, 0)
			require.NoError(t, err)
			require.Equal(t, 2, code, log.String())
			require.Contains(t, log.String(), scenario.diagnostic)
			require.Equal(t, mainTip, launcherGit(t, main, "rev-parse", "refs/heads/feat/1"))
			if scenario.worktree {
				require.Equal(t, mainTip, launcherGit(t, repo.Worktree(1), "rev-parse", "HEAD"))
			} else {
				require.NoDirExists(t, repo.Worktree(1))
			}
		})
	}
}

func TestAlternateBaseFetchReportsStaleTrackingRef(t *testing.T) {
	repo := launcherRepo(t)
	publishAlternate(t, repo, "release/next")
	main := repo.MainCheckout()
	launcherGit(t, main, "update-ref", "refs/remotes/origin/release", "HEAD")
	direct := git(main, "fetch", "origin", "release/next")
	require.NotZero(t, direct.Code)
	require.Contains(t, direct.Err, "cannot lock ref 'refs/remotes/origin/release/next'")
	refs := launcherGit(t, main, "show-ref")

	db, github := NewMockStore(t), launcherGitHub(t)
	var log bytes.Buffer
	c := baseCycle(t, repo, db, github, &log)
	c.o.repoGiven, c.o.issueGiven, c.o.repo, c.o.issue = true, true, repo.FullName, 1
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready", "base:release/next")}).Once()
	db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(func(run store.LauncherRun) bool { return run.Parent == "release/next" })).
		RunAndReturn(func(_ context.Context, run store.LauncherRun) (store.LauncherRun, error) { return run, nil }).Once()
	db.EXPECT().RecordIssueSnapshot(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
	db.EXPECT().CancelClaim(mock.Anything, mock.Anything, "workspace_preparation_failed").Return(nil).Once()

	code, err := c.once([]config.Repository{repo}, nil, 0)
	require.NoError(t, err)
	require.Equal(t, 2, code, log.String())
	require.Contains(t, log.String(), strings.TrimSpace(direct.Err))
	require.Equal(t, refs, launcherGit(t, main, "show-ref"))
	require.NoDirExists(t, repo.Worktree(1))
}

func TestBaseRefusalNoticeAcrossCycles(t *testing.T) {
	repo := launcherRepo(t)
	tip := publishAlternate(t, repo, "release")
	db, github := NewMockStore(t), NewMockGitHub(t)
	var log bytes.Buffer
	c := baseCycle(t, repo, db, github, &log)
	c.o.repoGiven, c.o.issueGiven, c.o.repo, c.o.issue = true, true, repo.FullName, 1
	const marker = "<!-- sushisoup:base-refused:101 -->"
	const reason = "more than one `base:` label"
	const fix = "Keep one valid `base:<branch>` label or remove the `base:` labels to use the configured default."
	refused := gh.Result{Out: issueJSON("OPEN", "status:ready", "base:main", "base:release")}

	for _, tc := range []struct {
		name     string
		read     gh.Result
		post     bool
		postCode int
		warning  string
	}{
		{name: "read failed", read: gh.Result{Code: 1, Err: "read failed"}, warning: "read failed"},
		{name: "invalid JSON", read: gh.Result{Out: `[[{"body":"ordinary comment"}],]`}, warning: "invalid comment JSON"},
		{name: "invalid body", read: gh.Result{Out: `[[{"body":null}]]`}, warning: "invalid comment JSON"},
		{name: "post failed", read: gh.Result{Out: "[[]]"}, post: true, postCode: 1, warning: "post failed"},
		{name: "post succeeded", read: gh.Result{Out: `[[{"body":"<!-- sushisoup:base-refused:1010 -->"}]]`}, post: true},
		{name: "copied marker on later page", read: gh.Result{Out: `[[{"body":"ordinary comment"}],[{"user":{"login":"someone-else"},"body":"quoted ` + marker + ` here"}]]`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log.Reset()
			github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(refused).Once()
			github.EXPECT().Run(readyEventArgs(repo.FullName, 1)).Return(gh.Result{Out: "101\n"}).Once()
			github.EXPECT().Run(baseRefusalCommentsArgs(repo.FullName, 1)).Return(tc.read).Once()
			if tc.post {
				github.EXPECT().Run(mock.MatchedBy(func(args []string) bool {
					return len(args) == 7 && strings.Join(args[:6], " ") == "issue comment 1 --repo o/r --body" &&
						strings.Contains(args[6], reason) && strings.Contains(args[6], fix) && strings.HasSuffix(args[6], "\n"+marker)
				})).Return(gh.Result{Code: tc.postCode, Err: "post failed"}).Once()
			}
			code, err := c.once([]config.Repository{repo}, nil, 0)
			require.NoError(t, err)
			require.Zero(t, code, log.String())
			require.Contains(t, log.String(), "REFUSED: o/r#1")
			require.Contains(t, log.String(), reason)
			require.Contains(t, log.String(), fix)
			if tc.warning != "" {
				require.Contains(t, log.String(), tc.warning)
			} else {
				require.NotContains(t, log.String(), "WARN:")
			}
			require.NoDirExists(t, repo.Worktree(1))
			github.AssertExpectations(t)
		})
	}

	log.Reset()
	c.o.dry = true
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(refused).Once()
	code, err := c.once([]config.Repository{repo}, nil, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())
	require.Contains(t, log.String(), "REFUSED: o/r#1")
	require.NoDirExists(t, repo.Worktree(1))

	c.o.dry = false
	github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready", "base:release")}).Once()
	github.EXPECT().Run(readyEventArgs(repo.FullName, 1)).Return(gh.Result{Out: "101\n"}).Once()
	db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(func(run store.LauncherRun) bool {
		return run.Issue == 1 && run.Parent == "release" && run.ReadyEvent == "101"
	})).RunAndReturn(func(_ context.Context, run store.LauncherRun) (store.LauncherRun, error) { return run, nil }).Once()
	db.EXPECT().RecordIssueSnapshot(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
	db.EXPECT().EnqueuePlanning(mock.Anything, mock.Anything, mock.MatchedBy(func(input map[string]any) bool {
		return input["parent_branch"] == "release" && input["base_sha"] == tip
	})).Return(nil).Once()
	code, err = c.once([]config.Repository{repo}, nil, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())
	require.Equal(t, tip, launcherGit(t, repo.Worktree(1), "rev-parse", "HEAD"))
}

func baseRefusalCommentsArgs(repo string, issue int) []string {
	return []string{"api", fmt.Sprintf("repos/%s/issues/%d/comments", repo, issue), "--paginate", "--slurp"}
}
