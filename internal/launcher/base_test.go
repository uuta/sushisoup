package launcher

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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

func TestChooseBase(t *testing.T) {
	for _, tt := range []struct {
		name     string
		labels   []string
		want     string
		explicit bool
	}{
		{"unlabeled", nil, "main", false},
		{"other prefixes", []string{"Base:release", "base", "prebase:x", " base:x"}, "main", false},
		{"nested", []string{"status:ready", "base:release/next"}, "release/next", true},
		{"explicit default", []string{"base:main"}, "main", true},
		{"duplicate default first", []string{"base:main", "base:next"}, "", true},
		{"duplicate default last", []string{"base:next", "base:main"}, "", true},
		{"empty", []string{"base:"}, "", true},
		{"dash", []string{"base:-main"}, "", true},
		{"plus", []string{"base:+main"}, "", true},
		{"whitespace in stored parent", []string{"base:release\u2003next"}, "", true},
		{"own feature", []string{"base:feat/1"}, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, explicit, err := chooseBase("main", tt.labels, 1)
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.explicit, explicit)
			if tt.want == "" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
	t.Run("full ref parity", func(t *testing.T) {
		for _, name := range []string{
			"main", "release/next", "release./next", "refs/heads/main", "@", "HEAD",
			"release/@/next", "topic/-one/+two", "release/日本語", "release/a]b",
			"", "/", "/main", "release/", "release//next", ".", ".release", "release/.next", "release/next.",
			"release..next", "release.lock/next", "release/next.lock", "release/next.locked",
			"release@{next", "release^next", "release~next", "release:next", "release?next",
			"release*next", "release[next", "release\\next", "release next", "release\tnext",
			"release\nnext", "release\x1fnext", "release\x7fnext",
		} {
			t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
				err := exec.Command("git", "check-ref-format", "refs/heads/"+name).Run()
				if err != nil {
					var exit *exec.ExitError
					require.ErrorAs(t, err, &exit)
					require.Equal(t, 1, exit.ExitCode())
				}
				branch, explicit, choiceErr := chooseBase("main", []string{"base:" + name}, 1)
				require.True(t, explicit)
				if err == nil {
					require.NoError(t, choiceErr)
					require.Equal(t, name, branch)
				} else {
					require.Error(t, choiceErr)
					require.Empty(t, branch)
				}
			})
		}
	})
}

func TestBaseRefPreflight(t *testing.T) {
	r := launcherRepo(t)
	main := r.MainCheckout()
	launcherGit(t, main, "tag", "tag-only")
	launcherGit(t, main, "push", "origin", "refs/tags/tag-only")
	publishBranch(t, r, "prefix/refs/heads/release")
	publishBranch(t, r, "release/next")

	for _, tt := range []struct {
		branch, refusal string
	}{
		{"release/next", ""},
		{"main", ""},
		{"release", "missing from origin"},
		{"tag-only", "missing from origin"},
		{"missing", "missing from origin"},
	} {
		t.Run(tt.branch, func(t *testing.T) {
			refusal, retry := (cycle{}).checkBase(issue{Repo: r, Number: 1}, tt.branch)
			require.NoError(t, retry)
			if tt.refusal == "" {
				require.NoError(t, refusal)
			} else {
				require.ErrorContains(t, refusal, tt.refusal)
			}
		})
	}
	r.MainCheckoutPath = main
	r.DefaultBranch = "missing"
	refusal, retry := (cycle{}).checkBase(issue{Repo: r, Number: 1}, r.DefaultBranch)
	require.NoError(t, retry)
	require.ErrorContains(t, refusal, "missing from origin")
}

func publishBranch(t *testing.T, r config.Repository, branch string) string {
	t.Helper()
	main := r.MainCheckout()
	tip := launcherGit(t, main, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", branch)
	launcherGit(t, main, "push", "origin", tip+":refs/heads/"+branch)
	return tip
}

func baseCycle(t *testing.T, r config.Repository, direct bool) (cycle, *MockGitHub, *MockStore, *bytes.Buffer) {
	t.Helper()
	db, github, log := NewMockStore(t), NewMockGitHub(t), &bytes.Buffer{}
	path := filepath.Join(r.WorkspaceRoot, "config.json")
	launcherFile(t, path, `{"max_active_runs":1}`)
	c := cycle{ctx: context.Background(), db: db, gh: github, w: log, id: store.Identity{Runner: "test-runner", Machine: "test-machine"}, o: options{path: path}}
	if direct {
		c.o.repoGiven, c.o.issueGiven, c.o.repo, c.o.issue = true, true, r.FullName, 1
	}
	return c, github, db, log
}

func runBaseCycle(t *testing.T, c cycle, r config.Repository) {
	t.Helper()
	code, err := c.once([]config.Repository{r}, nil, 0)
	require.NoError(t, err)
	require.Zero(t, code, fmt.Sprint(c.w))
}

func expectBaseClaim(t *testing.T, db *MockStore, number int, parent, event, tip string) *mock.Call {
	t.Helper()
	claim := db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(func(p store.LauncherRun) bool {
		return p.Issue == number && p.Parent == parent && p.ReadyEvent == event
	})).RunAndReturn(func(_ context.Context, p store.LauncherRun) (store.LauncherRun, error) {
		return p, nil
	}).Once()
	db.EXPECT().RecordIssueSnapshot(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
	db.EXPECT().EnqueuePlanning(mock.Anything, mock.Anything, mock.MatchedBy(func(input map[string]any) bool {
		return input["issue"] == number && input["parent_branch"] == parent && input["base_sha"] == tip
	})).Return(nil).Once()
	return claim
}

func TestLauncherBasePreflightRetries(t *testing.T) {
	for _, failure := range []string{"unavailable", "unclear", "failed-read", "truncated-labels"} {
		t.Run(failure, func(t *testing.T) {
			r := launcherRepo(t)
			main := r.MainCheckout()
			intent := "release/next"
			tip := publishBranch(t, r, intent)
			// Keep origin/main and the selected branch on divergent tips, and
			// leave a stale tracking ref for the selected branch before retry.
			launcherGit(t, main, "commit", "--allow-empty", "-qm", "advance main")
			launcherGit(t, main, "push", "origin", "main")
			mainTip := launcherGit(t, main, "rev-parse", "HEAD")
			launcherGit(t, main, "update-ref", "refs/remotes/origin/"+intent, mainTip)
			direct := failure == "unavailable"
			c, github, db, log := baseCycle(t, r, direct)
			if !direct {
				github.EXPECT().Run(listArgs(r.FullName)).Return(gh.Result{Out: "[" + issueJSON("OPEN", "status:ready", "base:wrong") + "]"}).Twice()
			}
			detail := gh.Result{Out: issueJSON("OPEN", "status:ready", "base:"+intent)}
			first := detail
			switch failure {
			case "unavailable":
				launcherGit(t, main, "remote", "set-url", "origin", filepath.Join(r.WorkspaceRoot, "absent"))
			case "unclear":
				bin := t.TempDir()
				realGit, err := exec.LookPath("git")
				require.NoError(t, err)
				sh := "#!/bin/sh\nif [ \"$3\" = ls-remote ]; then printf 'bad response\\n'; exit 0; fi\nexec \"" + realGit + "\" \"$@\"\n"
				path := filepath.Join(bin, "git")
				launcherFile(t, path, sh)
				require.NoError(t, os.Chmod(path, 0700))
				t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			case "failed-read":
				first = gh.Result{Code: 1, Err: "rate limit"}
			case "truncated-labels":
				require.Contains(t, strings.Join(issueReadArgs(r.FullName, 1), " "), `if .labels.pageInfo.hasNextPage then error("issue labels truncated")`)
				first = gh.Result{Code: 1, Err: "issue labels truncated"}
			}
			originFailed := failure == "unavailable" || failure == "unclear"
			if originFailed {
				launcherGit(t, main, "branch", "feat/1")
			}
			github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(first).Once()
			if first.Code == 0 {
				github.EXPECT().Run(readyEventArgs(r.FullName, 1)).Return(gh.Result{Out: "101\n"}).Once()
			}
			runBaseCycle(t, c, r)
			db.AssertNotCalled(t, "AcquireClaim", mock.Anything, mock.Anything)
			require.NoDirExists(t, r.Worktree(1))
			if first.Code == 0 {
				require.Contains(t, log.String(), "retrying next cycle")
				require.NotContains(t, log.String(), "base refused")
			} else {
				require.Contains(t, log.String(), "pre-claim issue read failed")
			}
			if failure == "unavailable" {
				launcherGit(t, main, "remote", "set-url", "origin", filepath.Join(r.WorkspaceRoot, "origin.git"))
			}
			if failure == "unclear" {
				_, originalPath, _ := strings.Cut(os.Getenv("PATH"), ":")
				t.Setenv("PATH", originalPath)
			}
			if originFailed {
				require.Equal(t, mainTip, launcherGit(t, main, "rev-parse", "refs/heads/feat/1"))
				launcherGit(t, main, "branch", "-d", "feat/1")
			}
			mock.InOrder(
				github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(detail).Once(),
				github.EXPECT().Run(readyEventArgs(r.FullName, 1)).Return(gh.Result{Out: "101\n"}).Once(),
				expectBaseClaim(t, db, 1, intent, "101", tip),
				github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready", "base:main")}).Once(),
			)
			runBaseCycle(t, c, r)
			require.Equal(t, tip, launcherGit(t, r.Worktree(1), "rev-parse", "HEAD"))
			require.Equal(t, mainTip, launcherGit(t, main, "rev-parse", "HEAD"))
			require.Equal(t, "main", launcherGit(t, main, "branch", "--show-current"))
		})
	}
}

func TestLauncherBaseRefusal(t *testing.T) {
	r := launcherRepo(t)
	c, github, db, log := baseCycle(t, r, false)
	const endpoint = "repos/o/r/issues/1/comments"
	const marker = "<!-- sushisoup:base-refusal ready-event=101 -->"
	lookup := []string{"api", "--paginate", "--slurp", endpoint + "?per_page=100"}
	listed := issueJSON("OPEN", "status:ready")
	refused := issueJSON("OPEN", "status:ready", "base:main", "base:release")
	second := strings.Replace(listed, `"number":1`, `"number":2`, 1)
	mainTip := launcherGit(t, r.MainCheckout(), "rev-parse", "HEAD")

	github.EXPECT().Run(listArgs(r.FullName)).Return(gh.Result{Out: "[" + listed + "]"}).Once()
	github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(gh.Result{Out: refused}).Once()
	c.o.dry = true
	runBaseCycle(t, c, r)
	c.o.dry = false

	var postedBody string
	runRefusal := func(detail string, page gh.Result, post bool) {
		t.Helper()
		github.EXPECT().Run(listArgs(r.FullName)).Return(gh.Result{Out: "[" + listed + "]"}).Once()
		github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(gh.Result{Out: detail}).Once()
		github.EXPECT().Run(readyEventArgs(r.FullName, 1)).Return(gh.Result{Out: "98\n101\n"}).Once()
		github.EXPECT().Run(lookup).Return(page).Once()
		if post {
			github.EXPECT().Run(mock.MatchedBy(func(args []string) bool {
				return len(args) == 6 && strings.Join(args[:5], " ") == "api --method POST "+endpoint+" -f" &&
					strings.Contains(args[5], marker) && strings.Contains(args[5], "more than one") &&
					strings.Contains(args[5], "Correcting the labels")
			})).Run(func(args []string) {
				postedBody = strings.TrimPrefix(args[5], "body=")
			}).Return(gh.Result{}).Once()
		}
		runBaseCycle(t, c, r)
	}
	runRefusal(refused, gh.Result{Code: 1, Out: "[[]]"}, false)
	runRefusal(refused, gh.Result{Out: `[[{"user":{"id":88},"body":"` + marker + `"},{"body":"` + marker + `"}]]`}, true)
	require.NotEmpty(t, postedBody)
	encoded, err := json.Marshal(postedBody)
	require.NoError(t, err)
	// A past launcher's full notice on page two also covers a different
	// refusal reason for this event. The current launcher needs no actor lookup.
	priorNotice := gh.Result{Out: `[[{"body":"unrelated"}],[{"user":{"id":88},"body":` + string(encoded) + `}]]`}
	runRefusal(issueJSON("OPEN", "status:ready", "base:"), priorNotice, false)
	require.Contains(t, log.String(), "base refused")
	require.Contains(t, log.String(), "could not look up base refusal comments")
	require.NoDirExists(t, r.Worktree(1))
	db.AssertNotCalled(t, "AcquireClaim", mock.Anything, mock.Anything)

	github.EXPECT().Run(listArgs(r.FullName)).Return(gh.Result{Out: "[" + listed + "," + second + "]"}).Once()
	github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(gh.Result{Out: refused}).Once()
	github.EXPECT().Run(readyEventArgs(r.FullName, 1)).Return(gh.Result{Out: "101\n"}).Once()
	github.EXPECT().Run(lookup).Return(priorNotice).Once()
	github.EXPECT().Run(viewArgs(r.FullName, 2)).Return(gh.Result{Out: second}).Twice()
	github.EXPECT().Run(readyEventArgs(r.FullName, 2)).Return(gh.Result{Out: "201\n"}).Once()
	expectBaseClaim(t, db, 2, "main", "201", mainTip)
	runBaseCycle(t, c, r)
	require.NoDirExists(t, r.Worktree(1))
	require.DirExists(t, r.Worktree(2))

	github.EXPECT().Run(listArgs(r.FullName)).Return(gh.Result{Out: "[" + refused + "]"}).Once()
	github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(gh.Result{Out: listed}).Twice()
	github.EXPECT().Run(readyEventArgs(r.FullName, 1)).Return(gh.Result{Out: "101\n"}).Once()
	expectBaseClaim(t, db, 1, "main", "101", mainTip)
	runBaseCycle(t, c, r)
	require.DirExists(t, r.Worktree(1))
}

func TestLauncherNonDefaultBaseLeftovers(t *testing.T) {
	for _, leftover := range []string{"worktree", "missing registered worktree", "path", "local ref", "cached remote ref", "live remote ref"} {
		t.Run(leftover, func(t *testing.T) {
			r := launcherRepo(t)
			main, wt := r.MainCheckout(), r.Worktree(1)
			publishBranch(t, r, "release")
			switch leftover {
			case "worktree", "missing registered worktree":
				launcherGit(t, main, "worktree", "add", "--detach", wt)
				if leftover == "missing registered worktree" {
					require.NoError(t, os.RemoveAll(wt))
				}
			case "path":
				launcherFile(t, filepath.Join(wt, "keep"), "untouched")
			case "local ref":
				launcherGit(t, main, "branch", "feat/1")
			case "cached remote ref":
				launcherGit(t, main, "update-ref", "refs/remotes/origin/feat/1", "HEAD")
			case "live remote ref":
				publishBranch(t, r, "feat/1")
				launcherGit(t, main, "update-ref", "-d", "refs/remotes/origin/feat/1")
			}
			before := launcherGit(t, main, "show-ref")
			remoteBefore := launcherGit(t, main, "ls-remote", "origin")
			treesBefore := launcherGit(t, main, "worktree", "list", "--porcelain")
			c, github, db, log := baseCycle(t, r, true)
			github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready", "base:release")}).Once()
			github.EXPECT().Run(readyEventArgs(r.FullName, 1)).Return(gh.Result{Out: "101\n"}).Once()
			github.EXPECT().Run([]string{"api", "--paginate", "--slurp", "repos/o/r/issues/1/comments?per_page=100"}).Return(gh.Result{Out: "[[]]"}).Once()
			github.EXPECT().Run(mock.MatchedBy(func(args []string) bool {
				return len(args) == 6 && args[2] == "POST" && strings.Contains(args[5], "a non-default base cannot reuse")
			})).Return(gh.Result{}).Once()
			runBaseCycle(t, c, r)
			require.Contains(t, log.String(), "a non-default base cannot reuse")
			db.AssertNotCalled(t, "AcquireClaim", mock.Anything, mock.Anything)
			require.Equal(t, before, launcherGit(t, main, "show-ref"))
			require.Equal(t, remoteBefore, launcherGit(t, main, "ls-remote", "origin"))
			require.Equal(t, treesBefore, launcherGit(t, main, "worktree", "list", "--porcelain"))
			if leftover == "path" {
				contents, err := os.ReadFile(filepath.Join(wt, "keep"))
				require.NoError(t, err)
				require.Equal(t, "untouched", string(contents))
			} else if leftover != "worktree" {
				require.NoDirExists(t, wt)
			}
		})
	}
}

func TestOriginProbeCancellation(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "git")
	launcherFile(t, script, "#!/bin/sh\nexec /bin/sleep 3600\n")
	require.NoError(t, os.Chmod(script, 0700))
	ctx, cancel := context.WithTimeout(runtimeenv.IsolateCLI(t.Context()), 100*time.Millisecond)
	defer cancel()
	c := cycle{cli: ctx, environment: append(os.Environ(), "PATH="+dir)}
	found, err := c.originHasHead(dir, "refs/heads/release")
	require.False(t, found)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestLauncherFirstAlternateClaimDoesNotAdoptConcurrentWork(t *testing.T) {
	r := launcherRepo(t)
	main := r.MainCheckout()
	tip := publishBranch(t, r, "release")
	c, github, db, log := baseCycle(t, r, true)
	response := gh.Result{Out: issueJSON("OPEN", "status:ready", "base:release")}
	github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(response).Twice()
	github.EXPECT().Run(readyEventArgs(r.FullName, 1)).Return(gh.Result{Out: "101\n"}).Once()
	db.EXPECT().AcquireClaim(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, p store.LauncherRun) (store.LauncherRun, error) {
		require.Equal(t, "release", p.Parent)
		launcherGit(t, main, "worktree", "add", "-b", "feat/1", r.Worktree(1), "main")
		launcherFile(t, filepath.Join(r.Worktree(1), "keep"), "concurrent work")
		return p, nil
	}).Once()
	db.EXPECT().RecordIssueSnapshot(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
	var ready store.LauncherRun
	db.EXPECT().CancelClaim(mock.Anything, mock.Anything, store.AlternateBaseWorktreeConflict).Run(func(_ context.Context, run store.LauncherRun, reason string) {
		ready = run
		ready.Status = "ready"
		ready.Metadata["cancel_reason"] = reason
	}).Return(nil).Once()
	code, err := c.once([]config.Repository{r}, nil, 0)
	require.NoError(t, err)
	require.Equal(t, 2, code, log.String())
	require.Contains(t, log.String(), "feature work appeared after the claim")
	require.Equal(t, launcherGit(t, main, "rev-parse", "main"), launcherGit(t, r.Worktree(1), "rev-parse", "HEAD"))
	require.FileExists(t, filepath.Join(r.Worktree(1), "keep"))

	// The persisted refusal still applies when the operator resumes without the label.
	github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN")}).Twice()
	db.EXPECT().AcquireClaim(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, p store.LauncherRun) (store.LauncherRun, error) {
		require.Equal(t, "release", p.Parent)
		p.Metadata["cancel_reason"] = ready.Metadata["cancel_reason"]
		return p, nil
	}).Once()
	db.EXPECT().RecordIssueSnapshot(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
	db.EXPECT().CancelClaim(mock.Anything, mock.Anything, store.AlternateBaseWorktreeConflict).Return(nil).Once()
	code, err = c.once([]config.Repository{r}, []store.LauncherRun{ready}, 0)
	require.NoError(t, err)
	require.Equal(t, 2, code, log.String())
	require.Equal(t, launcherGit(t, main, "rev-parse", "main"), launcherGit(t, r.Worktree(1), "rev-parse", "HEAD"))
	db.AssertNotCalled(t, "EnqueuePlanning", mock.Anything, mock.Anything, mock.Anything)

	saved := filepath.Join(r.WorkspaceRoot, "saved-feature")
	launcherGit(t, main, "worktree", "move", r.Worktree(1), saved)
	launcherGit(t, saved, "branch", "-m", "saved-feature")
	github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN")}).Twice()
	expectBaseClaim(t, db, 1, "release", "", tip).Run(func(args mock.Arguments) {
		args.Get(1).(store.LauncherRun).Metadata["cancel_reason"] = ready.Metadata["cancel_reason"]
	})
	code, err = c.once([]config.Repository{r}, []store.LauncherRun{ready}, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())
	require.Equal(t, tip, launcherGit(t, r.Worktree(1), "rev-parse", "HEAD"))
	require.FileExists(t, filepath.Join(saved, "keep"))
}

func TestLauncherAlternateBaseSymbolicTrackingRef(t *testing.T) {
	for _, referent := range []string{"refs/remotes/origin/main", "refs/heads/feat/2"} {
		t.Run(referent, func(t *testing.T) {
			r := launcherRepo(t)
			main := r.MainCheckout()
			tip := publishBranch(t, r, "release")
			mainTip := launcherGit(t, main, "rev-parse", "HEAD")
			require.NotEqual(t, mainTip, tip)
			launcherGit(t, main, "update-ref", referent, mainTip)
			const tracking = "refs/remotes/origin/release"
			launcherGit(t, main, "symbolic-ref", tracking, referent)
			c, github, db, log := baseCycle(t, r, true)
			github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready", "base:release")}).Twice()
			github.EXPECT().Run(readyEventArgs(r.FullName, 1)).Return(gh.Result{Out: "101\n"}).Once()
			db.EXPECT().AcquireClaim(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, p store.LauncherRun) (store.LauncherRun, error) {
				require.Equal(t, "release", p.Parent)
				return p, nil
			}).Once()
			db.EXPECT().RecordIssueSnapshot(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			db.EXPECT().CancelClaim(mock.Anything, mock.Anything, "workspace_preparation_failed").Return(nil).Once()
			code, err := c.once([]config.Repository{r}, nil, 0)
			require.NoError(t, err)
			require.Equal(t, 2, code, log.String())
			require.Contains(t, log.String(), "refusing to fetch into symbolic tracking ref")
			require.Equal(t, referent, launcherGit(t, main, "symbolic-ref", tracking))
			require.Equal(t, mainTip, launcherGit(t, main, "rev-parse", referent))
			require.NoDirExists(t, r.Worktree(1))
			db.AssertNotCalled(t, "EnqueuePlanning", mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

func TestLauncherAlternateBaseTrackingCollision(t *testing.T) {
	for _, tt := range []struct{ parent, stale string }{
		{"release/next", "release"},
		{"release", "release/old"},
	} {
		t.Run(tt.parent, func(t *testing.T) {
			r := launcherRepo(t)
			main := r.MainCheckout()
			tip := publishBranch(t, r, tt.parent)
			mainTip := launcherGit(t, main, "rev-parse", "HEAD")
			launcherGit(t, main, "update-ref", "-d", "refs/remotes/origin/"+tt.parent)
			launcherGit(t, main, "update-ref", "refs/remotes/origin/"+tt.stale, mainTip)
			c, github, db, log := baseCycle(t, r, true)
			github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready", "base:"+tt.parent)}).Twice()
			github.EXPECT().Run(readyEventArgs(r.FullName, 1)).Return(gh.Result{Out: "101\n"}).Once()
			db.EXPECT().AcquireClaim(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, p store.LauncherRun) (store.LauncherRun, error) {
				require.Equal(t, tt.parent, p.Parent)
				return p, nil
			}).Once()
			db.EXPECT().RecordIssueSnapshot(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
			var cancelled store.LauncherRun
			db.EXPECT().CancelClaim(mock.Anything, mock.Anything, "workspace_preparation_failed").Run(func(_ context.Context, p store.LauncherRun, _ string) {
				cancelled = p
			}).Return(nil).Once()

			code, err := c.once([]config.Repository{r}, nil, 0)
			require.NoError(t, err)
			require.Equal(t, 2, code, log.String())
			require.Contains(t, log.String(), "git fetch origin "+tt.parent+" failed")
			require.Contains(t, log.String(), "cannot lock ref 'refs/remotes/origin/"+tt.parent+"'")
			require.NoDirExists(t, r.Worktree(1))
			require.Empty(t, launcherGit(t, main, "for-each-ref", "refs/heads/feat/1", "refs/sushisoup-fetch"))
			db.AssertNotCalled(t, "EnqueuePlanning", mock.Anything, mock.Anything, mock.Anything)
			require.Equal(t, mainTip, launcherGit(t, main, "rev-parse", "refs/remotes/origin/"+tt.stale))

			launcherGit(t, main, "remote", "prune", "origin")
			require.Empty(t, launcherGit(t, main, "for-each-ref", "refs/remotes/origin/"+tt.stale))
			// Model the operator's durable resume after pruning. Labels are no
			// longer needed, and the previously recorded parent still controls.
			cancelled.Status = "ready"
			github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN")}).Twice()
			expectBaseClaim(t, db, 1, tt.parent, "", tip)
			code, err = c.once([]config.Repository{r}, []store.LauncherRun{cancelled}, 0)
			require.NoError(t, err)
			require.Zero(t, code, log.String())
			require.Equal(t, tip, launcherGit(t, r.Worktree(1), "rev-parse", "HEAD"))
			require.Equal(t, tip, launcherGit(t, main, "rev-parse", "refs/remotes/origin/"+tt.parent))
			require.Equal(t, mainTip, launcherGit(t, main, "rev-parse", "HEAD"))
		})
	}
}
