package launcher

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/slack"
	"github.com/uuta/sushisoup/internal/store"
)

func TestTmpIgnoreWarningDispatch(t *testing.T) {
	for _, name := range []string{"ignored", "tracked-but-ignored", "not-ignored", "already-marked", "marker-no-row", "marker-error", "comment-error", "slack-error", "git-128", "git-start-error", "dry", "legacy", "resumed-pr", "no-webhook", "global-exclude", "info-exclude"} {
		t.Run(name, func(t *testing.T) {
			repo := launcherRepo(t)
			worktree, err := prepare(repo, 1, false, &bytes.Buffer{})
			require.NoError(t, err)
			launcherFile(t, filepath.Join(worktree, ".gitignore"), "")
			switch name {
			case "ignored", "tracked-but-ignored":
				launcherFile(t, filepath.Join(worktree, ".gitignore"), "tmp/\n")
				if name == "tracked-but-ignored" {
					launcherFile(t, filepath.Join(worktree, "tmp/review-result.json"), "{}")
					launcherGit(t, worktree, "add", "-f", "tmp/review-result.json")
					launcherGit(t, worktree, "commit", "-qm", "tracked scratch")
				}
			case "global-exclude":
				excludes := filepath.Join(t.TempDir(), "ignore")
				launcherFile(t, excludes, "tmp/\n")
				launcherGit(t, worktree, "config", "core.excludesFile", excludes)
			case "info-exclude":
				launcherFile(t, filepath.Join(repo.MainCheckout(), ".git/info/exclude"), "tmp/\n")
			}
			db := NewMockStore(t)
			github := NewMockGitHub(t)
			var log bytes.Buffer
			run, err := store.NewClaim(repo.FullName, 1, "main", "r", store.Identity{Runner: "test", Machine: "test"}, time.Now())
			require.NoError(t, err)
			if name == "already-marked" {
				run.Metadata["tmp_ignore_warning"] = nil
			}
			if name == "legacy" {
				run.Metadata["orchestration_mode"] = "legacy_pm"
			}
			if name == "resumed-pr" {
				n := 23
				run.PR = &n
			}
			c := cycle{ctx: context.Background(), db: db, gh: github, id: store.Identity{Runner: "test", Machine: "test"}, w: &log}
			c.o.dry = name == "dry"
			c.lookup = func(key string) string {
				require.Equal(t, "SUSHISOUP_SLACK_WEBHOOK_URL", key)
				if name == "no-webhook" {
					return ""
				}
				return "https://slack.invalid/webhook"
			}
			checkCalls, posts := 0, 0
			c.checkIgnore = func(dir string, args ...string) gh.Result {
				checkCalls++
				require.Equal(t, worktree, dir)
				require.Equal(t, []string{"check-ignore", "-q", "--no-index", "tmp/review-result.json"}, args)
				if name == "git-128" {
					return gh.Result{Code: 128}
				}
				if name == "git-start-error" {
					return gh.Result{Code: 127, Err: "start failed"}
				}
				return git(dir, args...)
			}
			wantNotice := name == "not-ignored" || name == "comment-error" || name == "slack-error" || name == "no-webhook"
			markerWritten := false
			if wantNotice || name == "marker-no-row" || name == "marker-error" {
				var markerErr error
				if name == "marker-error" {
					markerErr = errors.New("write failed")
				}
				db.EXPECT().RecordTmpIgnoreWarning(mock.Anything, run, mock.Anything).Run(func(_ context.Context, _ store.LauncherRun, at time.Time) {
					require.False(t, at.IsZero())
					markerWritten = wantNotice
				}).Return(wantNotice, markerErr).Once()
			}
			if wantNotice {
				code := 0
				if name == "comment-error" {
					code = 1
				}
				github.EXPECT().Run([]string{"issue", "comment", "1", "--repo", gh.ResidualHost + "/" + repo.FullName, "--body", TmpIgnoreWarningBody(repo.FullName, "https://example.invalid/issue")}).Run(func(_ []string) { require.True(t, markerWritten) }).Return(gh.Result{Code: code}).Once()
			}
			c.post = func(url, body string) *slack.DeliveryError {
				posts++
				require.True(t, markerWritten)
				require.Equal(t, "https://slack.invalid/webhook", url)
				require.Equal(t, TmpIgnoreSlackText(repo.FullName, 1, "https://example.invalid/issue"), body)
				if name == "slack-error" {
					return &slack.DeliveryError{Name: "HTTPError"}
				}
				return nil
			}
			if !c.o.dry {
				db.EXPECT().AcquireClaim(mock.Anything, mock.Anything).Return(run, nil).Once()
				github.EXPECT().Run(viewArgs(repo.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready")}).Once()
				db.EXPECT().RecordIssueSnapshot(mock.Anything, run, mock.Anything).Return(nil).Once()
			}
			if name != "legacy" && name != "resumed-pr" && !c.o.dry {
				db.EXPECT().EnqueuePlanning(mock.Anything, run, mock.Anything).Return(nil).Once()
			}
			before := launcherGit(t, worktree, "status", "--porcelain", "--ignored")
			code, err := c.dispatch(launchPlan{issue: issue{Repo: repo, Number: 1, host: gh.ResidualHost}, run: run, reuse: true})
			require.NoError(t, err)
			if name == "legacy" {
				require.Equal(t, 2, code)
			} else {
				require.Zero(t, code, log.String())
			}
			require.Equal(t, before, launcherGit(t, worktree, "status", "--porcelain", "--ignored"))
			wantChecks := 1
			if name == "dry" || name == "legacy" || name == "resumed-pr" || name == "already-marked" {
				wantChecks = 0
			}
			require.Equal(t, wantChecks, checkCalls)
			wantPosts := 0
			if wantNotice && name != "no-webhook" {
				wantPosts = 1
			}
			require.Equal(t, wantPosts, posts)
			if name == "marker-no-row" || name == "marker-error" || name == "comment-error" || name == "slack-error" || name == "git-128" || name == "git-start-error" {
				require.Equal(t, 1, bytes.Count(log.Bytes(), []byte("WARN:")), log.String())
			} else {
				require.NotContains(t, log.String(), "WARN:")
			}
			if wantNotice {
				// A later observation, including failed delivery, must not retry.
				run.Metadata["tmp_ignore_warning"] = map[string]any{"at": "recorded"}
				c.warnTmpIgnore(run, issue{}, worktree)
				require.Equal(t, wantPosts, posts)
				require.Equal(t, wantChecks, checkCalls)
			}
		})
	}
}

func TestTmpIgnoreWarningBody(t *testing.T) {
	body := TmpIgnoreWarningBody("owner/repo", "https://github.com/owner/repo/issues/110")
	for _, text := range []string{"`tmp/` is not ignored in owner/repo", "tmp/review-result.json", "add `tmp/` to .gitignore", "sushisoup does not change .gitignore"} {
		require.Contains(t, body, text)
	}
}

func TestTmpIgnoreSlackText(t *testing.T) {
	require.Equal(t, `sushisoup tmp ignore [warning]
owner/repo#110
https://github.com/owner/repo/issues/110
repo: owner/repo
fix: add tmp/ to .gitignore (sushisoup does not change it)`, TmpIgnoreSlackText("owner/repo", 110, "https://github.com/owner/repo/issues/110"))
}
