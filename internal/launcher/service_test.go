package launcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/store"
	"github.com/uuta/sushisoup/internal/worktree"
)

func launcherFile(t *testing.T, p, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0700))
	require.NoError(t, os.WriteFile(p, []byte(body), 0600))
}
func launcherGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	r := git(dir, args...)
	require.Equal(t, 0, r.Code, "git %v: %s", args, r.Err)
	return strings.TrimSpace(r.Out)
}
func launcherRepo(t *testing.T) config.Repository {
	t.Helper()
	root := t.TempDir()
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_SYSTEM": "/dev/null", "GIT_AUTHOR_NAME": "test", "GIT_AUTHOR_EMAIL": "test@example.invalid", "GIT_COMMITTER_NAME": "test", "GIT_COMMITTER_EMAIL": "test@example.invalid"} {
		t.Setenv(k, v)
	}
	launcherGit(t, root, "init", "--bare", "-b", "main", filepath.Join(root, "origin.git"))
	launcherGit(t, root, "clone", filepath.Join(root, "origin.git"), filepath.Join(root, "main"))
	r := config.Repository{FullName: "o/r", WorkspaceRoot: root, DefaultBranch: "main", Enabled: true}
	launcherFile(t, filepath.Join(r.MainCheckout(), "content"), "old")
	launcherFile(t, filepath.Join(r.MainCheckout(), ".gitignore"), "tmp/\n")
	launcherGit(t, r.MainCheckout(), "add", ".")
	launcherGit(t, r.MainCheckout(), "commit", "-qm", "initial")
	launcherGit(t, r.MainCheckout(), "push", "origin", "main")
	return r
}
func issueJSON(state string, labels ...string) string {
	ls := []map[string]string{}
	for _, l := range labels {
		ls = append(ls, map[string]string{"name": l})
	}
	b, _ := json.Marshal(map[string]any{"number": 1, "title": "Issue title", "url": "https://example.invalid/issue", "body": "contract", "state": state, "labels": ls, "lastEditedAt": "2026-11-07T03:00:00Z"})
	return string(b)
}
func listArgs(repo string) []string {
	return []string{"issue", "list", "--repo", repo, "--label", "status:ready", "--state", "open", "--json", "number", "--limit", "50"}
}
func viewArgs(repo string, n int) []string {
	return issueReadArgs(repo, n, true)
}
func readyEventArgs(repo string, number int) []string {
	return []string{"api", fmt.Sprintf("repos/%s/issues/%d/timeline?per_page=100", repo, number), "--paginate", "--jq", `.[] | select(.event == "labeled" and .label.name == "status:ready") | .id`}
}
func launcherGitHub(t *testing.T) *MockGitHub {
	github := NewMockGitHub(t)
	github.EXPECT().Run(mock.MatchedBy(func(args []string) bool {
		return len(args) > 1 && args[0] == "api" && strings.HasSuffix(args[1], "/timeline?per_page=100")
	})).Return(gh.Result{Out: "101\n"}).Maybe()
	return github
}

func TestLauncherDispatch(t *testing.T) {
	for _, name := range []string{"launcher-first-claim", "launcher-direct-first-claim", "launcher-direct-ready-no-labels", "launcher-db-ready-priority", "launcher-reclaim-pr", "launcher-direct-closed-after-claim", "launcher-direct-label-removed", "launcher-direct-read-failed", "launcher-direct-malformed-json", "launcher-direct-rate-limited", "launcher-direct-snapshot-write-failed", "launcher-base-unavailable", "launcher-dry-fresh", "launcher-dry-reused", "launcher-dry-ready-pr", "enqueue-failed", "workspace-failed"} {
		t.Run(name, func(t *testing.T) {
			r := launcherRepo(t)
			db := NewMockStore(t)
			github := launcherGitHub(t)
			var log bytes.Buffer
			c := cycle{ctx: context.Background(), db: db, gh: github, id: store.Identity{Runner: "test-runner", Machine: "test-machine"}, w: &log}
			ready := name == "launcher-direct-ready-no-labels" || name == "launcher-db-ready-priority" || name == "launcher-reclaim-pr"
			dry := strings.HasPrefix(name, "launcher-dry-")
			c.o.dry = dry
			if name == "launcher-dry-reused" || name == "launcher-dry-ready-pr" || name == "launcher-base-unavailable" {
				_, e := prepare(r, 1, false, &bytes.Buffer{})
				require.NoError(t, e)
			}
			if name == "launcher-base-unavailable" {
				launcherGit(t, r.MainCheckout(), "update-ref", "-d", "refs/remotes/origin/main")
			}
			if name == "workspace-failed" {
				launcherFile(t, filepath.Join(r.Worktree(1), "keep"), "keep")
			}
			before := launcherGit(t, r.MainCheckout(), "show-ref")
			payload, e := store.NewClaim("o/r", 1, "main", "r", c.id, time.Now())
			require.NoError(t, e)
			if name == "launcher-reclaim-pr" {
				n := 23
				payload.PR = &n
			}
			cancel := ""
			want := 0
			state := "OPEN"
			labels := []string{"status:ready"}
			title, url, body := "Issue title", "https://example.invalid/issue", "contract"
			var readFailure gh.Result
			switch name {
			case "launcher-direct-first-claim":
				title, url, body = "Updated title", "https://example.invalid/updated", "updated contract"
				labels = append(labels, "base:missing")
				wrapBaseGit(t, &c, `
if [ "$3" = fetch ] && [ "$5" != +refs/heads/main:refs/remotes/origin/main ]; then
  printf 'expected main fetch refspec, got %s\n' "$5" >&2
  exit 1
fi`)
			case "launcher-direct-ready-no-labels":
				labels = nil
			case "launcher-direct-closed-after-claim":
				state = "CLOSED"
				cancel = "github_reverification_failed"
			case "launcher-direct-label-removed":
				labels = nil
				cancel = "github_reverification_failed"
			case "launcher-direct-read-failed":
				readFailure = gh.Result{Code: 1, Err: "read failed"}
				cancel = "issue_snapshot_read_failed"
			case "launcher-direct-malformed-json":
				readFailure = gh.Result{Out: "{"}
				cancel = "issue_snapshot_read_failed"
			case "launcher-direct-rate-limited":
				readFailure = gh.Result{Code: 1, Err: "GraphQL: API rate limit exceeded"}
				cancel = "issue_snapshot_read_failed"
			case "launcher-direct-snapshot-write-failed":
				cancel = "issue_snapshot_write_failed"
			case "launcher-base-unavailable":
				cancel = "starting_head_unavailable"
				want = 2
			case "workspace-failed":
				cancel = "workspace_preparation_failed"
				want = 2
			case "enqueue-failed":
				cancel = "finite_planning_enqueue_failed"
				want = 2
			}
			if !dry {
				var claim *mock.Call
				if ready {
					claim = db.EXPECT().ClaimReady(mock.Anything, mock.MatchedBy(func(p store.LauncherRun) bool {
						return p.Repo == "o/r" && p.Issue == 1 && p.Parent == "main" && p.Status == "ready"
					}), mock.Anything).Return(payload, nil).Once()
				} else {
					claim = db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(func(p store.LauncherRun) bool {
						return p.Repo == "o/r" && p.Issue == 1 && p.Parent == "main" && p.Mode() == "finite_steps" && p.Generation() != ""
					})).Return(payload, nil).Once()
				}
				if strings.HasPrefix(name, "launcher-direct-") {
					firstRead := github.EXPECT().Run(viewArgs("o/r", 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready")}).Once()
					claim.NotBefore(firstRead)
					if !ready {
						preclaim := github.EXPECT().Run(viewArgs("o/r", 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready")}).Once().NotBefore(firstRead)
						claim.NotBefore(preclaim)
					}
				}
				response := readFailure
				if cancel != "issue_snapshot_read_failed" {
					out := strings.NewReplacer("Issue title", title, "https://example.invalid/issue", url, `"contract"`, `"`+body+`"`).Replace(issueJSON(state, labels...))
					response = gh.Result{Out: out}
				}
				github.EXPECT().Run(viewArgs("o/r", 1)).Return(response).Once().NotBefore(claim)
			}
			if !dry && cancel != "issue_snapshot_read_failed" {
				var snapshotErr error
				if name == "launcher-direct-snapshot-write-failed" {
					snapshotErr = errors.New("snapshot unavailable")
				}
				db.EXPECT().RecordIssueSnapshot(mock.Anything, payload, mock.MatchedBy(func(s store.IssueSnapshot) bool {
					return s.Title == title && s.Body == body && s.State == state && slices.Equal(s.Labels, labels) && s.LastEditedAt != nil && s.LastEditedAt.Format(time.RFC3339) == "2026-11-07T03:00:00Z"
				})).Run(func(_ context.Context, _ store.LauncherRun, _ store.IssueSnapshot) {
					if name != "launcher-base-unavailable" && name != "workspace-failed" {
						require.NoDirExists(t, r.Worktree(1))
					}
				}).Return(snapshotErr).Once()
				if snapshotErr == nil && state == "OPEN" && (cancel == "" || cancel == "workspace_preparation_failed" || cancel == "starting_head_unavailable" || cancel == "finite_planning_enqueue_failed") {
					db.EXPECT().RecordRunWorktree(mock.Anything, payload, mock.Anything).Return(nil).Once()
				}
			}
			if cancel != "" && !dry {
				db.EXPECT().CancelClaim(mock.Anything, payload, cancel).Return(nil).Once()
			}
			if cancel == "" && !dry && payload.PR == nil || name == "enqueue-failed" {
				var enqueueErr error
				if name == "enqueue-failed" {
					enqueueErr = &store.PlanningError{Code: "recorded_process_ownership_unproven"}
				}
				db.EXPECT().EnqueuePlanning(mock.Anything, payload, mock.MatchedBy(func(input map[string]any) bool {
					return input["repository"] == "o/r" && input["issue"] == 1 && input["issue_contract"] == body && input["issue_title"] == title && input["issue_url"] == url && input["base_sha"] == launcherGit(t, r.MainCheckout(), "rev-parse", "origin/main") && input["worktree"] == r.Worktree(1) && input["branch"] == "feat/1" && input["parent_branch"] == "main" && input["required_outcome"] == "Supplement only what is not written in the Issue; do not rewrite Issue content. No supplement is needed when the Issue is complete. Otherwise provide supplements, or a specific human-attention reason for an unresolved product or permission question. Successful work must submit a typed candidate for the pinned assignment and must not choose or start a reviewer."
				})).Return(enqueueErr).Once()
			}
			var code int
			if strings.HasPrefix(name, "launcher-direct-") || name == "launcher-dry-ready-pr" {
				c.o.path = filepath.Join(r.WorkspaceRoot, "config.json")
				launcherFile(t, c.o.path, `{"max_active_runs":1}`)
				var known []store.LauncherRun
				if ready || name == "launcher-dry-ready-pr" {
					stored := payload
					stored.Status = "ready"
					known = []store.LauncherRun{stored}
				}
				if name == "launcher-dry-ready-pr" {
					n := 23
					known[0].PR = &n
					github.EXPECT().Run(listArgs("o/r")).Return(gh.Result{Out: "[" + issueJSON("OPEN", "status:ready") + "]"}).Once()
					github.EXPECT().Run(viewArgs("o/r", 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready")}).Once()
				} else {
					c.o.repoGiven = true
					c.o.issueGiven = true
					c.o.repo = "r"
					c.o.issue = 1
				}
				code, e = c.once([]config.Repository{r}, known, 0)
			} else {
				edited, err := time.Parse(time.RFC3339, "2026-11-07T03:00:00Z")
				require.NoError(t, err)
				i := issue{Repo: r, Number: 1, Title: "Issue title", Body: "contract",
					Snapshot: store.IssueSnapshot{Title: "Issue title", Body: "contract", State: "OPEN", LastEditedAt: &edited}}
				candidate := payload
				if ready {
					candidate.Status = "ready"
				}
				code, e = c.dispatch(launchPlan{issue: i, run: candidate, reuse: true})
			}
			require.NoError(t, e)
			require.Equal(t, want, code, log.String())
			if dry {
				require.Equal(t, before, launcherGit(t, r.MainCheckout(), "show-ref"))
				require.Contains(t, log.String(), "DRY:")
			}
			switch cancel {
			case "github_reverification_failed", "issue_snapshot_read_failed", "issue_snapshot_write_failed":
				require.NoDirExists(t, r.Worktree(1))
			}
			const planningPreview = "DRY: would enqueue finite planning step for o/r#1; no PM pane would be created"
			switch name {
			case "launcher-dry-fresh", "launcher-dry-reused":
				require.Empty(t, github.Calls)
				output := log.String()
				require.Contains(t, output, planningPreview)
				require.NotContains(t, output, "could not pin the Engineer assignment base SHA")
				if name == "launcher-dry-fresh" {
					preview := fmt.Sprintf("DRY: would prepare worktree %s on branch feat/1 for o/r#1 (base origin/main)", r.Worktree(1))
					require.Contains(t, output, preview)
					require.Less(t, strings.Index(output, preview), strings.Index(output, planningPreview))
					_, err := os.Lstat(r.Worktree(1))
					require.ErrorIs(t, err, os.ErrNotExist)
				}
			case "launcher-dry-ready-pr", "launcher-reclaim-pr":
				require.Contains(t, log.String(), "resumed PR #23 for o/r#1; the PR watcher owns review/CI recovery")
				require.NotContains(t, log.String(), planningPreview)
			}
		})
	}
}
func TestLauncherPlanning(t *testing.T) {
	for _, name := range []string{"launcher-already-current", "launcher-empty-repo-normal", "launcher-empty-repo-direct", "launcher-config-order-capacity", "launcher-failure-isolation", "launcher-disabled-filter", "launcher-repo-filter", "launcher-issue-filter-reads-ready", "launcher-non-actionable-labels-and-row", "launcher-db-ready-priority", "launcher-other-runner-capacity", "launcher-direct-disabled", "launcher-direct-unreadable", "launcher-direct-closed", "launcher-direct-legacy", "launcher-direct-capacity", "launcher-direct-skip-row", "launcher-direct-skip-labels", "launcher-list-failure", "launcher-list-malformed", "launcher-rest-list", "launcher-rest-view", "launcher-rest-timeout"} {
		t.Run(name, func(t *testing.T) {
			db := NewMockStore(t)
			github := launcherGitHub(t)
			var log bytes.Buffer
			root := t.TempDir()
			path := filepath.Join(root, "config.json")
			cap := 1
			active := 0
			repos := []config.Repository{{FullName: "o/r", WorkspaceRoot: root, DefaultBranch: "main", Enabled: true}, {FullName: "o/other", WorkspaceRoot: root, DefaultBranch: "main", Enabled: true}, {FullName: "o/disabled"}}
			c := cycle{ctx: context.Background(), db: db, gh: github, id: store.Identity{Runner: "test-runner", Machine: "test-machine"}, w: &log, o: options{path: path}}
			known := []store.LauncherRun{}
			planned := []string{}
			direct := strings.HasPrefix(name, "launcher-direct-") || name == "launcher-empty-repo-direct"
			finite := store.LauncherRun{Run: store.Run{Repo: "o/r", Issue: 1, Status: "ready", Metadata: map[string]any{"orchestration_mode": "finite_steps"}}, Parent: "main"}
			if direct {
				c.o.repoGiven = true
				c.o.issueGiven = true
				c.o.repo = "r"
				c.o.issue = 1
			}
			switch name {
			case "launcher-empty-repo-direct":
				c.o.repo = ""
			case "launcher-direct-disabled":
				c.o.repo = "disabled"
			case "launcher-disabled-filter":
				c.o.repo = "disabled"
			case "launcher-repo-filter":
				c.o.repo = "other"
			case "launcher-issue-filter-reads-ready":
				c.o.issueGiven = true
				c.o.issue = 99
				known = []store.LauncherRun{finite}
			case "launcher-db-ready-priority", "launcher-list-failure", "launcher-list-malformed":
				known = []store.LauncherRun{finite}
				planned = []string{"o/r"}
			case "launcher-config-order-capacity", "launcher-failure-isolation":
				cap = 2
				planned = []string{"o/r", "o/other"}
			case "launcher-rest-list", "launcher-rest-view":
				planned = []string{"o/r"}
			case "launcher-other-runner-capacity", "launcher-direct-capacity":
				active = 1
			case "launcher-direct-legacy":
				finite.Metadata = nil
				known = []store.LauncherRun{finite}
			case "launcher-non-actionable-labels-and-row":
				finite.Issue = 3
				finite.Status = "done"
				known = []store.LauncherRun{finite}
			case "launcher-direct-skip-row":
				finite.Status = "done"
				known = []store.LauncherRun{finite}
			}
			if name == "launcher-failure-isolation" {
				repos[1] = launcherRepo(t)
				repos[1].FullName = "o/other"
			}
			launcherFile(t, path, fmt.Sprintf(`{"max_active_runs":%d}`, cap))
			if direct && c.o.repo != "disabled" && c.o.repo != "" {
				response := gh.Result{Out: issueJSON("OPEN")}
				if name == "launcher-direct-capacity" {
					response.Out = issueJSON("OPEN", "status:ready")
				}
				if name == "launcher-direct-unreadable" {
					response = gh.Result{Code: 1, Err: "unreadable"}
				}
				if name == "launcher-direct-closed" {
					response.Out = issueJSON("CLOSED")
				}
				github.EXPECT().Run(viewArgs("o/r", 1)).Return(response).Once()
			} else if !direct && active == 0 {
				for _, r := range repos {
					if !r.Enabled || !matches(r, c.o.repo) {
						continue
					}
					if len(planned) == 1 && r.FullName == "o/other" {
						break
					}
					response := gh.Result{Out: "[]"}
					if len(planned) > 0 && !(name == "launcher-db-ready-priority" || name == "launcher-list-failure" || name == "launcher-list-malformed") {
						response.Out = "[" + issueJSON("OPEN", "status:ready") + "," + strings.Replace(issueJSON("OPEN", "status:ready"), `"number":1`, `"number":2`, 1) + "]"
					}
					switch name {
					case "launcher-db-ready-priority":
						response.Out = "[" + strings.Replace(issueJSON("OPEN", "status:ready"), `"number":1`, `"number":2`, 1) + "]"
					case "launcher-list-failure":
						response = gh.Result{Code: 1, Err: "list failed"}
					case "launcher-list-malformed":
						response.Out = "["
					case "launcher-rest-timeout":
						if r.FullName == "o/r" {
							response = gh.Result{Code: 124, Err: "timed out after 30s"}
						}
					case "launcher-non-actionable-labels-and-row":
						if r.FullName == "o/r" {
							response.Out = "[" + issueJSON("OPEN", "status:ready", "status:blocked") + "," + strings.Replace(issueJSON("OPEN", "status:ready", "status:in-progress"), `"number":1`, `"number":2`, 1) + "," + strings.Replace(issueJSON("OPEN", "status:ready"), `"number":1`, `"number":3`, 1) + "," + strings.Replace(issueJSON("OPEN", "observation"), `"number":1`, `"number":4`, 1) + "]"
						}
					}
					github.EXPECT().Run(listArgs(r.FullName)).Return(response).Once()
					switch {
					case r.FullName == "o/r" && len(known) > 0 && known[0].Status == "ready" && name != "launcher-issue-filter-reads-ready":
						github.EXPECT().Run(viewArgs("o/r", 1)).Return(gh.Result{Out: issueJSON("OPEN")}).Once()
					case slices.Contains(planned, r.FullName):
						github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready")}).Once()
					case r.FullName == "o/r" && name == "launcher-non-actionable-labels-and-row":
						github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready", "status:blocked")}).Once()
						github.EXPECT().Run(viewArgs(r.FullName, 2)).Return(gh.Result{Out: strings.Replace(issueJSON("OPEN", "status:ready", "status:in-progress"), `"number":1`, `"number":2`, 1)}).Once()
						github.EXPECT().Run(viewArgs(r.FullName, 4)).Return(gh.Result{Out: strings.Replace(issueJSON("OPEN", "observation"), `"number":1`, `"number":4`, 1)}).Once()
					}
				}
			}
			var calls []*mock.Call
			for _, repo := range planned {
				if repo == "o/r" && len(known) > 0 && known[0].Status == "ready" {
					call := db.EXPECT().ClaimReady(mock.Anything, mock.MatchedBy(func(r store.LauncherRun) bool { return r.Repo == repo && r.Issue == 1 }), mock.Anything).Return(store.LauncherRun{}, errors.New("claim refused")).Once()
					calls = append(calls, call)
					continue
				}
				github.EXPECT().Run(viewArgs(repo, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready")}).Once()
				if name == "launcher-failure-isolation" && repo == "o/other" {
					p, e := store.NewClaim(repo, 1, "main", "other", c.id, time.Now())
					require.NoError(t, e)
					n := 23
					p.PR = &n
					calls = append(calls, db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(func(r store.LauncherRun) bool { return r.Repo == repo })).Return(p, nil).Once())
					github.EXPECT().Run(viewArgs(repo, 1)).Return(gh.Result{Out: issueJSON("OPEN", "status:ready")}).Once()
					db.EXPECT().RecordIssueSnapshot(mock.Anything, p, mock.Anything).Return(nil).Once()
					db.EXPECT().RecordRunWorktree(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
					continue
				}
				call := db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(func(r store.LauncherRun) bool { return r.Repo == repo && r.Issue == 1 })).Return(store.LauncherRun{}, errors.New("claim refused")).Once()
				calls = append(calls, call)
			}
			mock.InOrder(calls...)
			code, e := c.once(repos, known, active)
			require.NoError(t, e)
			want := 0
			if len(planned) > 0 || direct && name != "launcher-direct-capacity" && name != "launcher-direct-skip-row" && name != "launcher-direct-skip-labels" {
				want = 2
			}
			require.Equal(t, want, code, log.String())
			if name == "launcher-failure-isolation" {
				require.Contains(t, log.String(), "resumed PR #23 for o/other#1")
			}
			if name == "launcher-rest-timeout" {
				require.Contains(t, log.String(), "timed out after 30s")
			}
		})
	}
}
func TestLauncherWorktrees(t *testing.T) {
	for _, name := range []string{"launcher-fresh-fetch-keeps-main", "launcher-local-branch", "launcher-remote-branch", "launcher-wrong-branch", "launcher-squatting-path", "launcher-fetch-failed", "launcher-reclaim-fences-reuses-base"} {
		t.Run(name, func(t *testing.T) {
			r := launcherRepo(t)
			main := r.MainCheckout()
			initial := launcherGit(t, main, "rev-parse", "HEAD")
			want := initial
			switch name {
			case "launcher-local-branch":
				launcherGit(t, main, "branch", "feat/1")
			case "launcher-remote-branch":
				want = launcherGit(t, main, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "remote work")
				launcherGit(t, main, "update-ref", "refs/remotes/origin/feat/1", want)
			case "launcher-wrong-branch":
				launcherGit(t, main, "worktree", "add", "-b", "other", r.Worktree(1))
			case "launcher-squatting-path":
				launcherFile(t, filepath.Join(r.Worktree(1), "keep"), "keep")
			case "launcher-fetch-failed":
				launcherGit(t, main, "remote", "set-url", "origin", filepath.Join(r.WorkspaceRoot, "absent"))
			case "launcher-reclaim-fences-reuses-base":
				_, e := prepare(r, 1, false, &bytes.Buffer{})
				require.NoError(t, e)
				launcherFile(t, filepath.Join(r.Worktree(1), "implementation"), "keep")
				launcherGit(t, r.Worktree(1), "add", ".")
				launcherGit(t, r.Worktree(1), "commit", "-qm", "implementation")
				want = launcherGit(t, r.Worktree(1), "rev-parse", "HEAD")
			}
			if name == "launcher-fresh-fetch-keeps-main" || name == "launcher-local-branch" {
				publisher := filepath.Join(r.WorkspaceRoot, "publisher")
				launcherGit(t, r.WorkspaceRoot, "clone", filepath.Join(r.WorkspaceRoot, "origin.git"), publisher)
				launcherFile(t, filepath.Join(publisher, "new"), "new")
				launcherGit(t, publisher, "add", ".")
				launcherGit(t, publisher, "commit", "-qm", "next")
				launcherGit(t, publisher, "push", "origin", "main")
				if name == "launcher-fresh-fetch-keeps-main" {
					want = launcherGit(t, publisher, "rev-parse", "HEAD")
				}
			}
			before := launcherGit(t, main, "show-ref")
			var log bytes.Buffer
			wt, e := prepare(r, 1, false, &log)
			if name == "launcher-wrong-branch" || name == "launcher-squatting-path" || name == "launcher-fetch-failed" {
				require.Error(t, e)
				require.Equal(t, before, launcherGit(t, main, "show-ref"))
				return
			}
			require.NoError(t, e)
			require.Equal(t, r.Worktree(1), wt)
			require.Equal(t, want, launcherGit(t, wt, "rev-parse", "HEAD"))
			require.Equal(t, "feat/1", launcherGit(t, wt, "branch", "--show-current"))
			if name == "launcher-remote-branch" {
				require.Equal(t, "origin/feat/1", launcherGit(t, wt, "rev-parse", "--abbrev-ref", "@{upstream}"))
			}
			require.Equal(t, initial, launcherGit(t, main, "rev-parse", "HEAD"))
			base := initial
			if name == "launcher-fresh-fetch-keeps-main" {
				base = want
			}
			require.Equal(t, base, launcherGit(t, wt, "merge-base", "origin/main", "HEAD"))
		})
	}
}
func TestLauncherRun(t *testing.T) {
	for _, name := range []string{"launcher-bad-argument", "launcher-invalid-integer", "launcher-help", "launcher-missing-config", "launcher-empty-config", "launcher-unsupported-extension", "launcher-no-config", "launcher-default-discovery", "launcher-json-config", "launcher-schema-error", "launcher-yaml-error", "launcher-bad-cap", "launcher-null-cap", "identity", "update-panic", "dry-update", "direct-args"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			launcherGit(t, root, "init", "-q")
			launcherFile(t, filepath.Join(root, "go.mod"), "module github.com/uuta/sushisoup\n")
			path := filepath.Join(root, "config.json")
			launcherFile(t, path, `{"repositories":[]}`)
			db := NewMockStore(t)
			github := launcherGitHub(t)
			var stdout, stderr bytes.Buffer
			updates := []bool{}
			d := Dependencies{Lookup: func(key string) string {
				if key == "HOME" {
					return root
				}
				return ""
			}, GH: github, update: func(checkout, installDir string, dry bool) {
				updates = append(updates, dry)
				if name == "update-panic" {
					panic("update failed")
				}
			}, Open: func(context.Context) (Store, store.Identity, error) {
				if name == "identity" {
					return nil, store.Identity{}, errors.New("missing identity")
				}
				return db, store.Identity{Runner: "test-runner", Machine: "test-machine"}, nil
			}}
			args := []string{"--config", path}
			want := 0
			readDB := true
			switch name {
			case "launcher-bad-argument":
				args = []string{"--bad"}
				want = 2
				readDB = false
			case "launcher-invalid-integer":
				args = []string{"--issue", "invalid"}
				want = 2
				readDB = false
			case "launcher-help":
				args = []string{"--help"}
				readDB = false
			case "launcher-missing-config":
				args = []string{"--config", path + "missing"}
				want = 1
				readDB = false
			case "launcher-empty-config":
				args = []string{"--config", ""}
				want = 1
				readDB = false
				t.Chdir(root)
			case "launcher-unsupported-extension":
				path = filepath.Join(root, "bad.txt")
				launcherFile(t, path, "")
				args = []string{"--config", path}
				want = 1
				readDB = false
			case "launcher-no-config":
				args = nil
				want = 1
				readDB = false
			case "launcher-default-discovery":
				args = nil
				launcherFile(t, filepath.Join(root, "app/config/repositories.yml"), "repositories: []\n")
			case "launcher-schema-error":
				launcherFile(t, path, `{"repositories":"broken"}`)
				want = 1
				readDB = false
			case "launcher-yaml-error":
				path = filepath.Join(root, "bad.yml")
				launcherFile(t, path, "repositories: [\n")
				args = []string{"--config", path}
				want = 1
				readDB = false
			case "launcher-bad-cap":
				launcherFile(t, path, `{"repositories":[],"max_active_runs":0}`)
				want = 1
			case "launcher-null-cap":
				launcherFile(t, path, `{"repositories":[],"max_active_runs":null}`)
				want = 1
			case "identity":
				want = 2
				readDB = false
			case "direct-args":
				args = append(args, "--repo", "r", "--issue", "+1_000")
				want = 2
			case "dry-update":
				args = append(args, "--dry-run")
			}
			if readDB {
				db.EXPECT().ListClaimCandidates(mock.Anything, []string{}).Return(nil, nil).Once()
				db.EXPECT().ListActive(mock.Anything).Return(nil, nil).Once()
				closes := 1
				if name == "dry-update" {
					closes = 2
				}
				db.EXPECT().Close().Times(closes)
			}
			code := Run(args, root, d, &stdout, &stderr)
			require.Equal(t, want, code, stderr.String())
			require.Empty(t, stdout.String())
			if name == "launcher-bad-argument" || name == "launcher-invalid-integer" || name == "launcher-help" {
				require.Empty(t, updates)
			} else {
				require.Equal(t, []bool{name == "dry-update"}, updates)
			}
			if name == "identity" {
				require.Contains(t, stderr.String(), "DB infra gate")
			}
			if name == "update-panic" {
				require.Contains(t, stderr.String(), "self-update crashed")
			}
		})
	}
}

func TestLauncherCancelledReclaim(t *testing.T) {
	reasons := []string{"github_reverification_failed", "issue_snapshot_read_failed", "issue_snapshot_write_failed", "workspace_preparation_failed", "starting_head_unavailable", "finite_planning_enqueue_failed", "issue closed while blocked"}
	for _, direct := range []bool{false, true} {
		for _, reason := range reasons {
			for _, labels := range [][]string{nil, {"status:ready"}, {"status:ready", "status:blocked"}, {"status:ready", "status:in-progress"}} {
				t.Run(fmt.Sprintf("direct=%t/%s/%v", direct, reason, labels), func(t *testing.T) {
					r := launcherRepo(t)
					db := NewMockStore(t)
					github := launcherGitHub(t)
					var log bytes.Buffer
					c := cycle{ctx: context.Background(), db: db, gh: github, id: store.Identity{Runner: "test-runner", Machine: "test-machine"}, w: &log}
					c.o.path = filepath.Join(r.WorkspaceRoot, "config.json")
					launcherFile(t, c.o.path, `{"max_active_runs":1}`)
					old, err := store.NewClaim("o/r", 1, "main", "r", c.id, time.Now())
					require.NoError(t, err)
					old.Status = "cancelled"
					old.Metadata["cancel_reason"] = reason
					response := gh.Result{Out: issueJSON("OPEN", labels...)}
					if direct {
						c.o.repoGiven, c.o.issueGiven, c.o.repo, c.o.issue = true, true, "r", 1
						github.EXPECT().Run(viewArgs("o/r", 1)).Return(response).Once()
					} else {
						listed := "[]"
						if len(labels) > 0 {
							listed = "[" + response.Out + "]"
						}
						github.EXPECT().Run(listArgs("o/r")).Return(gh.Result{Out: listed}).Once()
					}
					code, err := c.once([]config.Repository{r}, []store.LauncherRun{old}, 0)
					require.NoError(t, err)
					require.Zero(t, code, log.String())
				})
			}
		}
	}
}

func TestLauncherInitialClaimReverifiesLabels(t *testing.T) {
	for _, labels := range [][]string{nil, {"status:ready", "status:blocked"}, {"status:ready", "status:in-progress"}} {
		t.Run(fmt.Sprint(labels), func(t *testing.T) {
			db := NewMockStore(t)
			github := launcherGitHub(t)
			var log bytes.Buffer
			r := config.Repository{FullName: "o/r", DefaultBranch: "main", Enabled: true}
			c := cycle{ctx: context.Background(), db: db, gh: github, id: store.Identity{Runner: "test-runner", Machine: "test-machine"}, w: &log}
			c.o.path = filepath.Join(t.TempDir(), "config.json")
			launcherFile(t, c.o.path, `{"max_active_runs":1}`)
			github.EXPECT().Run(listArgs("o/r")).Return(gh.Result{Out: "[" + issueJSON("OPEN", "status:ready") + "]"}).Once()
			github.EXPECT().Run(viewArgs("o/r", 1)).Return(gh.Result{Out: issueJSON("OPEN", labels...)}).Once()
			code, err := c.once([]config.Repository{r}, nil, 0)
			require.NoError(t, err)
			require.Zero(t, code)
			require.Contains(t, log.String(), "is no longer status:ready")
		})
	}
}

func TestReadyEventRead(t *testing.T) {
	for _, tt := range []struct {
		name   string
		result gh.Result
		signal string
		ok     bool
	}{
		{"paginated", gh.Result{Out: "98\n101\n100\n"}, "101", true},
		{"failed_partial_read", gh.Result{Code: 1, Out: "101\n"}, "", false},
		{"missing", gh.Result{}, "", false},
		{"malformed", gh.Result{Out: "101\nnull\n"}, "", false},
		{"zero", gh.Result{Out: "0\n"}, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			github := NewMockGitHub(t)
			github.EXPECT().Run(readyEventArgs("o/r", 1)).Return(tt.result).Once()
			c := cycle{gh: github, w: &bytes.Buffer{}}
			signal, ok := c.readyEvent(issue{Repo: config.Repository{FullName: "o/r"}, Number: 1})
			require.Equal(t, tt.signal, signal)
			require.Equal(t, tt.ok, ok)
		})
	}
}

func TestLauncherReadyEventUnavailableDoesNotClaim(t *testing.T) {
	github := NewMockGitHub(t)
	db := NewMockStore(t)
	github.EXPECT().Run(readyEventArgs("o/r", 1)).Return(gh.Result{Code: 1}).Once()
	c := cycle{ctx: context.Background(), gh: github, db: db, id: store.Identity{Runner: "test-runner", Machine: "test-machine"}, w: &bytes.Buffer{}}
	_, ok := c.selectBase(issue{Repo: config.Repository{FullName: "o/r", DefaultBranch: "main"}, Number: 1, Labels: []string{"status:ready"}}, store.LauncherRun{})
	require.False(t, ok)
}

func TestLauncherSkipsCancelledBeforeSelectingNewIssue(t *testing.T) {
	r := launcherRepo(t)
	db := NewMockStore(t)
	github := NewMockGitHub(t)
	var log bytes.Buffer
	c := cycle{ctx: context.Background(), db: db, gh: github, id: store.Identity{Runner: "test-runner", Machine: "test-machine"}, w: &log}
	c.o.path = filepath.Join(r.WorkspaceRoot, "config.json")
	launcherFile(t, c.o.path, `{"max_active_runs":1}`)
	old, err := store.NewClaim("o/r", 1, "main", "r", c.id, time.Now())
	require.NoError(t, err)
	old.Status = "cancelled"
	old.Metadata["cancel_reason"] = "workspace_preparation_failed"
	old.Metadata["ready_label_event"] = "101"
	old.Metadata[store.ProjectionKey] = map[string]any{"consecutive_failures": 1}
	second := strings.Replace(issueJSON("OPEN", "status:ready"), `"number":1`, `"number":2`, 1)
	github.EXPECT().Run(listArgs("o/r")).Return(gh.Result{Out: "[" + issueJSON("OPEN", "status:ready") + "," + second + "]"}).Once()
	github.EXPECT().Run(readyEventArgs("o/r", 2)).Return(gh.Result{Out: "201\n"}).Once()
	db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(func(p store.LauncherRun) bool { return p.Issue == 2 && p.ReadyEvent == "201" })).RunAndReturn(func(_ context.Context, p store.LauncherRun) (store.LauncherRun, error) { return p, nil }).Once()
	github.EXPECT().Run(viewArgs("o/r", 2)).Return(gh.Result{Out: second}).Times(3)
	db.EXPECT().RecordIssueSnapshot(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
	db.EXPECT().RecordRunWorktree(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
	db.EXPECT().EnqueuePlanning(mock.Anything, mock.MatchedBy(func(p store.LauncherRun) bool { return p.Issue == 2 }), mock.MatchedBy(func(input map[string]any) bool { return input["issue"] == 2 })).Return(nil).Once()
	code, err := c.once([]config.Repository{r}, []store.LauncherRun{old}, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())
	require.Contains(t, log.String(), "OK: queued finite planning for o/r#2")
}

func TestLauncherSkipsUnreadableDBReadyRun(t *testing.T) {
	r := launcherRepo(t)
	other := launcherRepo(t)
	other.FullName = "o/other"
	db := NewMockStore(t)
	github := launcherGitHub(t)
	var log bytes.Buffer
	c := cycle{ctx: context.Background(), db: db, gh: github, id: store.Identity{Runner: "test-runner", Machine: "test-machine"}, w: &log}
	c.o.path = filepath.Join(r.WorkspaceRoot, "config.json")
	launcherFile(t, c.o.path, `{"max_active_runs":2}`)
	unreadable, err := store.NewClaim(r.FullName, 1, "main", "r", c.id, time.Now())
	require.NoError(t, err)
	unreadable.Status = "ready"
	github.EXPECT().Run(viewArgs(r.FullName, 1)).Return(gh.Result{Code: 1, Err: "GraphQL: API rate limit exceeded"}).Once()
	for _, candidate := range []struct {
		repo   config.Repository
		number int
	}{{r, 2}, {other, 1}} {
		response := strings.Replace(issueJSON("OPEN", "status:ready"), `"number":1`, fmt.Sprintf(`"number":%d`, candidate.number), 1)
		github.EXPECT().Run(listArgs(candidate.repo.FullName)).Return(gh.Result{Out: "[" + response + "]"}).Once()
		payload, err := store.NewClaim(candidate.repo.FullName, candidate.number, "main", candidate.repo.ShortName(), c.id, time.Now())
		require.NoError(t, err)
		db.EXPECT().AcquireClaim(mock.Anything, mock.MatchedBy(func(p store.LauncherRun) bool {
			return p.Repo == payload.Repo && p.Issue == payload.Issue
		})).Return(payload, nil).Once()
		github.EXPECT().Run(viewArgs(payload.Repo, payload.Issue)).Return(gh.Result{Out: response}).Times(3)
		db.EXPECT().RecordIssueSnapshot(mock.Anything, payload, mock.Anything).Return(nil).Once()
		db.EXPECT().RecordRunWorktree(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		db.EXPECT().EnqueuePlanning(mock.Anything, payload, mock.Anything).Return(nil).Once()
	}
	code, err := c.once([]config.Repository{r, other}, []store.LauncherRun{unreadable}, 0)
	require.NoError(t, err)
	require.Zero(t, code, log.String())
	require.Contains(t, log.String(), "WARN: pre-claim issue read failed for o/r#1:")
	db.AssertNotCalled(t, "CancelClaim", mock.Anything, mock.Anything, mock.Anything)
}

func TestLauncherDBReadyRecoveryWithoutTimeline(t *testing.T) {
	for _, direct := range []bool{false, true} {
		for _, pr := range []bool{false, true} {
			for _, tt := range []struct {
				name   string
				event  gh.Result
				signal string
			}{
				{"failed", gh.Result{Code: 1}, ""},
				{"missing", gh.Result{}, ""},
				{"consumed", gh.Result{Out: "101\n"}, "101"},
			} {
				t.Run(fmt.Sprintf("direct=%t/pr=%t/%s", direct, pr, tt.name), func(t *testing.T) {
					r := launcherRepo(t)
					db := NewMockStore(t)
					github := NewMockGitHub(t)
					var log bytes.Buffer
					c := cycle{ctx: context.Background(), db: db, gh: github, id: store.Identity{Runner: "test-runner", Machine: "test-machine"}, w: &log}
					c.o.path = filepath.Join(r.WorkspaceRoot, "config.json")
					launcherFile(t, c.o.path, `{"max_active_runs":1}`)
					old, err := store.NewClaim("o/r", 1, "main", "r", c.id, time.Now())
					require.NoError(t, err)
					old.Status = "ready"
					old.Metadata["ready_label_event"] = "101"
					if pr {
						n := 23
						old.PR = &n
					}
					response := gh.Result{Out: issueJSON("OPEN", "status:ready")}
					if direct {
						c.o.repoGiven, c.o.issueGiven, c.o.repo, c.o.issue = true, true, "r", 1
					} else {
						github.EXPECT().Run(listArgs("o/r")).Return(gh.Result{Out: "[" + response.Out + "]"}).Once()
					}
					github.EXPECT().Run(readyEventArgs("o/r", 1)).Return(tt.event).Once()
					db.EXPECT().ClaimReady(mock.Anything, mock.MatchedBy(func(p store.LauncherRun) bool { return p.Issue == 1 && p.ReadyEvent == tt.signal }), mock.Anything).RunAndReturn(func(_ context.Context, p store.LauncherRun, _ time.Time) (store.LauncherRun, error) {
						p.Metadata = map[string]any{"orchestration_mode": "finite_steps", "orchestration_generation": "new"}
						p.Status = "claimed"
						if p.PR != nil {
							p.Status = "pr_open"
						}
						return p, nil
					}).Once()
					github.EXPECT().Run(viewArgs("o/r", 1)).Return(response).Once()
					github.EXPECT().Run(viewArgs("o/r", 1)).Return(gh.Result{Out: issueJSON("OPEN", "base:other")}).Once()
					db.EXPECT().RecordIssueSnapshot(mock.Anything, mock.MatchedBy(func(p store.LauncherRun) bool {
						return p.Generation() != "" && p.Generation() != old.Generation() && p.PR == old.PR
					}), mock.Anything).Return(nil).Once()
					db.EXPECT().RecordRunWorktree(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
					if !pr {
						db.EXPECT().EnqueuePlanning(mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
					}
					code, err := c.once([]config.Repository{r}, []store.LauncherRun{old}, 0)
					require.NoError(t, err)
					require.Zero(t, code, log.String())
					if pr {
						require.Contains(t, log.String(), "OK: resumed PR #23")
					} else {
						require.Contains(t, log.String(), "OK: queued finite planning")
					}
				})
			}
		}
	}
}

func prepare(repo config.Repository, number int, dry bool, w io.Writer) (string, error) {
	return worktree.Prepare(repo, number, dry, w, nil)
}

func git(dir string, args ...string) gh.Result {
	return worktree.RunGit(nil, dir, args...)
}
