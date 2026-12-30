package prwatcher

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/prwatcher/cleanup"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/watcherrors"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

func watcherCheckout(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module github.com/uuta/sushisoup\n"), 0600))
	output, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput()
	require.NoError(t, err, string(output))
	return dir
}

// main: config failures degrade, --once is optional, and no terminal is needed.
func TestWatcherCommandDegrade(t *testing.T) {
	for _, args := range [][]string{{}, {"--once"}} {
		t.Run(stringJoin(args), func(t *testing.T) {
			db := newWatcherTestSession(t)
			db.MockStore.EXPECT().ListMergeReconciliationRuns().Return(nil, nil).Once()
			db.MockStore.EXPECT().ListPRWatchRuns().Return(nil, nil).Once()
			db.MockCleanupStore.EXPECT().ListFinishedWorkspaceRuns().Return(nil, nil).Once()
			db.MockCleanupStore.EXPECT().ListWorktreeCleanupRuns().Return(nil, nil).Once()
			db.MockStore.EXPECT().Close().Once()
			var out, errout bytes.Buffer
			code := RunWatcher(args, watcherCheckout(t), WatcherDependencies{Open: db.open, Home: func() (string, error) { return t.TempDir(), nil }}, &out, &errout)
			require.Equal(t, 0, code)
			require.Empty(t, out.String())
			require.Contains(t, errout.String(), "WARN: PR watcher could not load repositories config; no required-reviewer gate applied and default importance threshold used: ")
		})
	}
}
func TestStandaloneWatcherRequiresLoadedPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		want         int
	}{
		{name: "missing home config", want: 1},
		{name: "invalid home config", config: "repositories: [", want: 1},
		{name: "valid empty home config", config: "repositories: []"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd, home := t.TempDir(), t.TempDir()
			if tc.config != "" {
				path := filepath.Join(home, ".config/sushisoup/repositories.yml")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
				require.NoError(t, os.WriteFile(path, []byte(tc.config), 0600))
			}
			db := newWatcherTestSession(t)
			db.MockStore.EXPECT().Close().Once()
			if tc.want == 0 {
				db.MockStore.EXPECT().ListMergeReconciliationRuns().Return(nil, nil).Once()
				db.MockStore.EXPECT().ListPRWatchRuns().Return(nil, nil).Once()
				db.MockCleanupStore.EXPECT().ListFinishedWorkspaceRuns().Return(nil, nil).Once()
				db.MockCleanupStore.EXPECT().ListWorktreeCleanupRuns().Return(nil, nil).Once()
			} else {
				// A watched PR would be available if the pass reached the store.
				db.MockStore.EXPECT().ListPRWatchRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{reconcileRun()}), nil).Maybe()
			}
			var out, stderr bytes.Buffer
			d := WatcherDependencies{Open: db.open, Home: func() (string, error) { return home, nil }}
			require.Equal(t, tc.want, RunWatcher([]string{"--once"}, cwd, d, &out, &stderr), stderr.String())
			require.Empty(t, out.String())
			if tc.want != 0 {
				require.Contains(t, stderr.String(), "ERROR: PR watcher could not load repositories config")
				db.MockStore.AssertNotCalled(t, "ListPRWatchRuns")
			} else {
				require.Empty(t, stderr.String())
			}
		})
	}
}

func stringJoin(args []string) string {
	if len(args) == 0 {
		return "without_once"
	}
	return "once"
}

// main: an uncaught decode error exits before the pass, without status lines.
func TestWatcherCommandBadMergeByte(t *testing.T) {
	db := newWatcherTestSession(t)
	g := NewMockMergeGitHub(t)
	dir := watcherCheckout(t)
	path := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"repositories":[{"full_name":"o/r","workspace_root":"/w","default_branch":"main"}]}`), 0600))
	db.MockStore.EXPECT().ListMergeReconciliationRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{mergeRun()}), nil).Once()
	db.MockStore.EXPECT().Close().Once()
	g.EXPECT().Run([]string{"api", "--method", "GET", "repos/o/r/pulls/45"}).Return(gh.Result{Out: string([]byte{255})}).Once()
	var out, errout bytes.Buffer
	code := RunWatcher([]string{"--config", path}, dir, WatcherDependencies{Open: db.open, Merge: &MergeClient{GitHub: g}}, &out, &errout)
	require.Equal(t, 1, code)
	require.Empty(t, out.String())
	require.Equal(t, "ERROR: UnicodeDecodeError: output is not valid UTF-8\n", errout.String())
}
func TestWatcherCommandBoundaries(t *testing.T) {
	var out, errout bytes.Buffer
	dir := t.TempDir()
	dir = filepath.Join(dir, "absent")
	code := RunWatcher(nil, dir, WatcherDependencies{}, &out, &errout)
	require.Equal(t, 1, code)
	require.Contains(t, errout.String(), "absent")
	errout.Reset()
	code = RunWatcher(nil, watcherCheckout(t), WatcherDependencies{Open: func() (watcherSession, error) { return nil, errors.New("postgres://secret") }}, &out, &errout)
	require.Equal(t, 1, code)
	require.NotContains(t, errout.String(), "postgres://")
	require.Equal(t, 1, bytes.Count(errout.Bytes(), []byte("\n")))
}

// load_repo_watch_settings/load_required_reviewers_map: disabled entries survive,
// the final duplicate wins, and normalized reviewer/CI policy is retained.
func TestLoadRequiredReviewersMap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"repositories":[{"full_name":"o/r","workspace_root":"/first","default_branch":"main","required_reviewers":["old"]},{"full_name":"o/r","workspace_root":"/explicit","default_branch":"develop","enabled":false,"required_reviewers":[" bot "],"review_importance_threshold":7,"ci_fix_max_attempts":3,"ci_retry_max_attempts":4}]}`), 0600))
	r, err := LoadWatchSettings("/unused", "/unused", path, true)
	require.NoError(t, err)
	require.Len(t, r, 1)
	require.False(t, r["o/r"].Enabled)
	require.Equal(t, []string{"bot"}, r["o/r"].RequiredReviewers)
	require.Equal(t, 7, r["o/r"].ReviewImportanceThreshold)
	require.Equal(t, 3, r["o/r"].CIFixMaxAttempts)
	require.Equal(t, 4, r["o/r"].CIRetryMaxAttempts)
}

// main: production dependencies use a single snapshot, without probing Herdr,
// and each invocation receives an independent addressed-commit cache.
func TestMainWiring(t *testing.T) {
	db := newWatcherTestSession(t)
	repos := map[string]config.Repository{"o/r": {WorkspaceRoot: "/explicit"}}
	var logs bytes.Buffer
	a, b := PassDependencies{}, PassDependencies{}
	configureLivePass(&a, db, repos, "/checkout", "/service", &logs, nil, nil)
	configureLivePass(&b, db, repos, "/checkout", "/service", &logs, nil, nil)
	h := a.Handoffs.(*LiveHandoffs)
	require.Equal(t, "/checkout", h.TipsCheckout)
	require.Equal(t, "/service", h.ServiceCwd)
	run := reconcileRun()
	run.Set("worktree_basename", "12")
	require.Equal(t, "/explicit/.worktrees/12", cleanup.ResolveWorktree(fixtureAs[store.WatcherRun](run), h.Repositories))
	require.IsType(t, &LiveNotifier{}, a.Notifier)
	require.IsType(t, liveCI{}, a.CIRetry)
	require.IsType(t, liveCI{}, a.CIRerun)
	require.IsType(t, &Client{}, a.Fetch)
	require.IsType(t, livePassVerifier{}, a.Verifier)
	require.IsType(t, livePassVerifier{}, b.Verifier)
	// BuildLiveVerifier's cache behavior is owned by TestLiveVerifierCaches;
	// independent production construction is asserted by distinct client pointers.
	require.NotSame(t, a.Fetch, b.Fetch)
}

// main: completed rows precede updated rows, exclusively on stderr.
func TestWatcherCommandStatusStderr(t *testing.T) {
	db, o, n, f := newWatcherTestSession(t), NewMockMergeObserver(t), NewMockNotifier(t), NewMockRealityFetcher(t)
	dir := watcherCheckout(t)
	path := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"repositories":[{"full_name":"o/r","workspace_root":"/explicit","default_branch":"main","review_importance_threshold":7}]}`), 0600))
	merged := mergeRun()
	done := merged.Copy()
	done.Set("status", "done")
	db.MockStore.EXPECT().ListMergeReconciliationRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{merged}), nil).Once()
	ev := pyjson.O("outcome", "merged", "pr_number", 45)
	o.EXPECT().ObserveMerge(fixtureMatch[*store.WatcherRun](merged)).Return(fixtureAs[store.MergeObservation](ev), nil).Once()
	write := db.MockStore.EXPECT().CompleteObservedMerge(fixtureMatch[*store.WatcherRun](merged), 45, fixtureMatch[*store.MergeObservation](ev)).Return(fixtureAs[store.WatcherRun](done), nil).Once()

	run := reconcileRun()
	run.Set("github_issue_number", 13)
	db.MockStore.EXPECT().ListPRWatchRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once().NotBefore(write)
	db.MockCleanupStore.EXPECT().ListFinishedWorkspaceRuns().Return(nil, nil).Once()
	db.MockCleanupStore.EXPECT().ListWorktreeCleanupRuns().Return(nil, nil).Once()
	r := reconcileReality()
	r.Closed = true
	f.EXPECT().FetchPRReality("o/r", 45, 7).Return(r, nil).Once()
	db.MockStore.EXPECT().RecordIssueLabelProjectionObservation(fixtureRunID(13), "pr_watching", 45, "feat/12", mock.Anything, mock.Anything).Return(fixtureAs[store.WatcherRun](run), true, nil).Once()
	blocked := run.Copy()
	blocked.Set("status", "blocked")
	db.MockStore.EXPECT().MarkBlocked(fixtureRunID(13), "PR #45 is closed without being merged", mock.Anything, []string{"pr_watching"}).Return(fixtureAs[store.WatcherRun](blocked), nil).Once()
	n.EXPECT().Comment(fixtureMatch[*store.WatcherRun](blocked), "PR #45 is closed without being merged").Return(nil).Once()
	n.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](blocked), true).Return(nil).Once()
	db.MockStore.EXPECT().Close().Once()
	var out, errout bytes.Buffer
	code := RunWatcher([]string{"--config", path}, dir, WatcherDependencies{Open: db.open, Merge: o, Pass: PassDependencies{Fetch: f, Notifier: n}}, &out, &errout)
	require.Equal(t, 0, code)
	require.Empty(t, out.String())
	require.Equal(t, "o/r#12: status=done pr=45\no/r#13: status=blocked pr=45\n", errout.String())
}

// main: config WARNs reach stderr before a later panic (amended issue #243 step 6).
func TestWatcherCommandPanic(t *testing.T) {
	db := newWatcherTestSession(t)
	dir := watcherCheckout(t)
	path := filepath.Join(dir, "missing.json")
	warn := fmt.Sprintf("WARN: PR watcher could not load repositories config; no required-reviewer gate applied and default importance threshold used: FileNotFoundError: Config not found: %s\n", path)
	var out, errout bytes.Buffer
	db.MockStore.EXPECT().ListMergeReconciliationRuns().Run(func() {
		require.Equal(t, warn, errout.String())
		panic(reviewprotocol.NewError(reviewprotocol.ClassTypeError, "bad input"))
	}).Return(nil, nil).Once()
	db.MockStore.EXPECT().Close().Once()
	code := RunWatcher([]string{"--config", path}, dir, WatcherDependencies{Open: db.open}, &out, &errout)
	require.Equal(t, 1, code)
	require.Equal(t, warn+"ERROR: TypeError: bad input\n", errout.String())
	require.Empty(t, out.String())
}

func TestWatcherRefusesDisappearedExplicitConfigInsideCheckout(t *testing.T) {
	db := newWatcherTestSession(t)
	dir := watcherCheckout(t)
	path := filepath.Join(dir, "supervisor.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"repositories":[]}`), 0600))
	require.NoError(t, os.Remove(path))
	db.MockStore.EXPECT().Close().Once()
	var log bytes.Buffer
	code := RunWatcher([]string{"--config", path, "--once"}, dir, WatcherDependencies{requireConfig: true, Open: db.open}, io.Discard, &log)
	require.Equal(t, 1, code)
	require.Contains(t, log.String(), "ERROR: PR watcher could not load repositories config")
	require.Contains(t, log.String(), path)
}

// main/check_once: retain a pass WARN before an error or panic, but do not
// print status rows, including a merge completed before the failing pass.
func TestWatcherCommandWarnThenFatal(t *testing.T) {
	for _, kind := range []string{"error", "panic"} {
		t.Run(kind, func(t *testing.T) {
			db, o, n, f := newWatcherTestSession(t), NewMockMergeObserver(t), NewMockNotifier(t), NewMockRealityFetcher(t)
			dir := watcherCheckout(t)
			path := filepath.Join(dir, "config.json")
			require.NoError(t, os.WriteFile(path, []byte(`{"repositories":[{"full_name":"o/r","workspace_root":"/explicit","default_branch":"main"}]}`), 0600))
			merged := mergeRun()
			done := merged.Copy()
			done.Set("status", "done")
			db.MockStore.EXPECT().ListMergeReconciliationRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{merged}), nil).Once()
			evidence := pyjson.O("outcome", "merged", "pr_number", 45)
			o.EXPECT().ObserveMerge(fixtureMatch[*store.WatcherRun](merged)).Return(fixtureAs[store.MergeObservation](evidence), nil).Once()
			db.MockStore.EXPECT().CompleteObservedMerge(fixtureMatch[*store.WatcherRun](merged), 45, fixtureMatch[*store.MergeObservation](evidence)).Return(fixtureAs[store.WatcherRun](done), nil).Once()

			first, second := reconcileRun(), reconcileRun()
			second.Set("github_issue_number", 13)
			second.Set("pr_number", 46)
			db.MockStore.EXPECT().ListPRWatchRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{first, second}), nil).Once()
			db.MockStore.EXPECT().Close().Once()
			warn := "WARN: deferring PR watch for o/r#12: temporary outage\n"
			var out, errout bytes.Buffer
			initial := f.EXPECT().FetchPRReality("o/r", 45, 4).Return(PRReality{}, runtimeError("temporary outage")).Once()
			fatal := f.EXPECT().FetchPRReality("o/r", 46, 4)
			fatal.NotBefore(initial).Once()
			fatal.Run(func(string, int, int) {
				require.Equal(t, warn, errout.String())
				if kind == "panic" {
					panic(reviewprotocol.NewError(reviewprotocol.ClassValueError, "bad observation"))
				}
			}).Return(PRReality{}, reviewprotocol.NewError(reviewprotocol.ClassValueError, "bad observation"))
			code := RunWatcher([]string{"--config", path}, dir, WatcherDependencies{Open: db.open, Merge: o, Pass: PassDependencies{Fetch: f, Notifier: n}}, &out, &errout)
			require.Equal(t, 1, code)
			require.Empty(t, out.String())
			require.Equal(t, warn+"ERROR: ValueError: bad observation\n", errout.String())
		})
	}
}

// Config lookup and parsing preserve their exception class.
func TestWatchSettingsErrors(t *testing.T) {
	for _, tc := range []struct{ name, extension, body, class string }{
		{"missing", ".json", "", "FileNotFoundError"},
		{"malformed JSON", ".json", "{", "JSONDecodeError"},
		{"malformed YAML", ".yml", "repositories: [", "ConfigError"},
		{"invalid", ".json", "{}", "ConfigError"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config"+tc.extension)
			if tc.name != "missing" {
				require.NoError(t, os.WriteFile(path, []byte(tc.body), 0600))
			}
			r, err := LoadWatchSettings(dir, dir, path, true)
			require.Nil(t, r)
			require.Error(t, err)
			require.Equal(t, tc.class, watcherrors.Class(err))
		})
	}
}

func TestWatcherLiveAdaptersUseFileEnvironment(t *testing.T) {
	home := t.TempDir()
	checkout, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(checkout, "go.mod"), []byte("module github.com/uuta/sushisoup\n"), 0600))
	require.NoError(t, os.MkdirAll(filepath.Join(checkout, "app/config"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(checkout, "app/config/repositories.yml"), []byte("decoy"), 0600))
	dir := filepath.Join(home, ".config/sushisoup")
	require.NoError(t, os.MkdirAll(dir, 0700))
	const hook = "https://fixture.invalid/secret-webhook"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "env"), []byte(
		"PATH=\"$HOME\"\nGH_HOST=github.fixture\nHERDR_CONFIG_PATH=\"$HOME/config\"\nSUSHISOUP_HERDR_SESSION=sushisoup\nSUSHISOUP_BIN=\"$HOME/custom sushisoup\"\nSUSHISOUP_DATABASE_URL=secret-dsn\nSUSHISOUP_SLACK_WEBHOOK_URL="+hook+"\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "repositories.yml"), []byte(`defaults: &defaults
  workspace_root: /repo
  default_branch: main
repositories:
  - <<: *defaults
    full_name: o/r
`), 0600))
	check := `#!/bin/sh
[ "$PATH" = "$HOME" ] && [ "$HERDR_CONFIG_PATH" = "$HOME/config" ] &&
[ "$GH_HOST" = github.fixture ] &&
[ -z "${SUSHISOUP_DATABASE_URL+x}${SUSHISOUP_SLACK_WEBHOOK_URL+x}" ] || exit 91
`
	for name, body := range map[string]string{
		"gh": `printf '%s' '{"login":"fixture-actor"}'`,
		"herdr": `[ "$*" = '--session sushisoup api snapshot' ] || exit 92
printf '%s' '{"snapshot":{"workspaces":[],"agents":[],"panes":[]}}'`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(home, name), []byte(check+body+"\n"), 0700))
	}
	env, err := runtimeenv.Resolve(os.Getwd, []string{"HOME=" + home}, runtimeenv.AccountHome)
	require.NoError(t, err)
	db := newWatcherTestSession(t)
	closed := finishedWorkspaceRun()
	db.MockStore.EXPECT().ListMergeReconciliationRuns().Return(nil, nil).Once()
	db.MockStore.EXPECT().ListPRWatchRuns().Return(nil, nil).Once()
	db.MockCleanupStore.EXPECT().ListFinishedWorkspaceRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{closed}), nil).Once()
	db.MockCleanupStore.EXPECT().RecordWorkspaceClose(fixtureMatch[*store.WatcherRun](closed), fixturePredicate[store.WorkspaceClose](func(marker *pyjson.Object) bool {
		return marker.Get("state") == "absent"
	})).Return(fixtureAs[store.WatcherRun](closed), nil).Once()
	db.MockCleanupStore.EXPECT().ListWorktreeCleanupRuns().Return(nil, nil).Once()
	db.MockStore.EXPECT().Close().Once()
	var out, logs bytes.Buffer
	d := WatcherDependencies{live: &env, Home: env.Home, Open: db.open}
	require.Zero(t, RunWatcher([]string{"--once"}, checkout, d, &out, &logs), logs.String())
	require.Empty(t, logs.String())

	var pass PassDependencies
	configureLivePass(&pass, db, nil, "", checkout, &logs, &env, liveHerdrFactory(env, checkout))
	client := pass.Fetch.(*Client)
	require.Equal(t, "github.fixture", client.host())
	actor, err := client.FetchAuthenticatedGitHubLogin()
	require.NoError(t, err)
	require.Equal(t, "fixture-actor", actor)
	handoffs := pass.Handoffs.(*LiveHandoffs)
	gateway, err := handoffs.NewHerdr("", "codex")
	require.NoError(t, err)
	require.Equal(t, checkout, gateway.(*herdr.Gateway).Cwd)
	_, err = gateway.(*herdr.Gateway).WorkspaceSnapshot()
	require.NoError(t, err)
	binary, err := handoffs.Prompts.binary()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, "custom sushisoup"), binary)

	notifier := pass.Notifier.(*LiveNotifier)
	notifier.Notifications.Post = func(url, message string) error {
		require.Equal(t, hook, url)
		require.Contains(t, message, "o/r#12")
		return nil
	}
	row := pyjson.O("repository_full_name", "o/r", "github_issue_number", 12, "pr_number", 45)
	db.MockStore.EXPECT().RunEventRecorded(fixtureRunID(12), "slack_ready_to_merge_notified", mock.Anything).Return(false, nil).Once()
	db.MockStore.EXPECT().RecordRunNotification(fixtureRunID(12), "slack_ready_to_merge_notified", mock.Anything).Return(true, nil).Once()
	ok, err := notifier.Ready(fixtureAs[store.WatcherRun](row), big.NewInt(0), 0)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotContains(t, logs.String(), "secret-")
}

func TestWatcherSweepFailureIsSuccessfulPass(t *testing.T) {
	for _, class := range []string{"ServerAbsent", "HerdrTimeout", "MalformedJSON"} {
		t.Run(class, func(t *testing.T) {
			db := newWatcherTestSession(t)
			h := struct {
				*MockHerdr
				*MockCleanupHerdr
			}{NewMockHerdr(t), NewMockCleanupHerdr(t)}
			merge := db.MockStore.EXPECT().ListMergeReconciliationRuns().Return(nil, nil).Once()
			check := db.MockStore.EXPECT().ListPRWatchRuns().Return(nil, nil).Once().NotBefore(merge)
			workspace := db.MockCleanupStore.EXPECT().ListFinishedWorkspaceRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{finishedWorkspaceRun()}), nil).Once().NotBefore(check)
			snapshot := h.MockCleanupHerdr.EXPECT().WorkspaceSnapshot().Return(nil, herdr.Failure(reviewprotocol.Class(class), "unavailable", nil)).Once().NotBefore(workspace)
			worktree := db.MockCleanupStore.EXPECT().ListWorktreeCleanupRuns().Return(nil, nil).Once().NotBefore(snapshot)
			db.MockStore.EXPECT().Close().Once().NotBefore(worktree)
			var out, logs bytes.Buffer
			code := RunWatcher(nil, watcherCheckout(t), WatcherDependencies{
				Open:  db.open,
				Home:  func() (string, error) { return t.TempDir(), nil },
				Herdr: func(string, string) (watcherHerdr, error) { return h, nil },
			}, &out, &logs)
			require.Equal(t, 0, code)
			require.Equal(t, 1, db.opens)
			require.Contains(t, logs.String(), "WARN: finished workspace sweep:")
		})
	}
}

func TestWorktreeCleanupFailureFollowsMergeCompletion(t *testing.T) {
	db, observer, notifier := newWatcherTestSession(t), NewMockMergeObserver(t), NewMockNotifier(t)
	dir := watcherCheckout(t)
	path := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"repositories":[{"full_name":"o/r","workspace_root":"/explicit","default_branch":"main"}]}`), 0600))
	run := mergeRun()
	done := run.Copy()
	done.Set("status", "done")
	db.MockStore.EXPECT().ListMergeReconciliationRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
	facts := pyjson.O("outcome", "merged", "pr_number", 45)
	observer.EXPECT().ObserveMerge(fixtureMatch[*store.WatcherRun](run)).Return(fixtureAs[store.MergeObservation](facts), nil).Once()
	complete := db.MockStore.EXPECT().CompleteObservedMerge(fixtureMatch[*store.WatcherRun](run), 45, fixtureMatch[*store.MergeObservation](facts)).Return(fixtureAs[store.WatcherRun](done), nil).Once()

	pass := db.MockStore.EXPECT().ListPRWatchRuns().Return(nil, nil).Once().NotBefore(complete)
	workspace := db.MockCleanupStore.EXPECT().ListFinishedWorkspaceRuns().Return(nil, nil).Once().NotBefore(pass)
	worktree := db.MockCleanupStore.EXPECT().ListWorktreeCleanupRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{done}), nil).Once().NotBefore(workspace)
	cleanup := db.MockCleanupStore.EXPECT().CleanupFinishedWorktree(fixtureMatch[*store.WatcherRun](done), mock.Anything).Return(errors.New("cleanup failed")).Once().NotBefore(worktree)
	db.MockStore.EXPECT().Close().Once().NotBefore(cleanup)
	var out, logs bytes.Buffer
	code := RunWatcher([]string{"--config", path}, dir, WatcherDependencies{Open: db.open, Merge: observer, Pass: PassDependencies{Notifier: notifier}}, &out, &logs)
	require.Equal(t, 0, code)
	require.Equal(t, 1, db.opens)
	require.Contains(t, logs.String(), "WARN: finished worktree cleanup: cleanup failed")
	require.Contains(t, logs.String(), "status=done")
}

func TestWatcherRemovesMergedWorktreeWithoutIssueLink(t *testing.T) {
	dir := watcherCheckout(t)
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	git("symbolic-ref", "HEAD", "refs/heads/main")
	git("add", "go.mod")
	git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "initial")
	wt := filepath.Join(dir, ".worktrees", "12")
	git("worktree", "add", "-b", "feat/12", wt)
	head := git("-C", wt, "rev-parse", "HEAD")
	require.Empty(t, git("-C", wt, "status", "--porcelain"))
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := fmt.Sprintf(`{"repositories":[{"full_name":"o/r","workspace_root":%q,"main_checkout_path":%q,"default_branch":"main"}]}`, dir, dir)
	require.NoError(t, os.WriteFile(path, []byte(cfg), 0600))

	db, g := newWatcherTestSession(t), NewMockMergeGitHub(t)
	pr := mergePull()
	objectOrEmpty(pr.Get("head")).Set("sha", head)
	for range 2 { // Reconciliation and cleanup each read current GitHub evidence.
		expectMergeRead(t, g, "repos/o/r/pulls/45", false, pr)
		expectMergeRead(t, g, "repos/o/r/issues/12/timeline?per_page=100", true, []any{[]any{}})
	}
	run := mergeRun()
	run.Set("status", "blocked")
	run.Set("worktree_basename", "12")
	done := run.Copy()
	done.Set("status", "done")
	done.Set("metadata", pyjson.O("herdr_workspace_close", pyjson.O("state", "closed")))
	doneRow := fixtureAs[store.WatcherRun](done)
	db.MockStore.EXPECT().ListMergeReconciliationRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
	facts := mock.MatchedBy(func(f *store.MergeObservation) bool {
		return f.Outcome == "merged" && f.PRNumber != nil && f.PRNumber.Int64() == 45 && f.HeadSHA == head
	})
	complete := db.MockStore.EXPECT().CompleteObservedMerge(fixtureMatch[*store.WatcherRun](run), 45, facts).Return(doneRow, nil).Once()
	pass := db.MockStore.EXPECT().ListPRWatchRuns().Return(nil, nil).Once().NotBefore(complete)
	workspace := db.MockCleanupStore.EXPECT().ListFinishedWorkspaceRuns().Return(nil, nil).Once().NotBefore(pass)
	sweep := db.MockCleanupStore.EXPECT().ListWorktreeCleanupRuns().Return([]*store.WatcherRun{doneRow}, nil).Once().NotBefore(workspace)
	db.MockCleanupStore.EXPECT().CleanupFinishedWorktree(doneRow, mock.Anything).RunAndReturn(func(current *store.WatcherRun, prepare func(*store.WatcherRun) (store.WorktreeCleanup, func() store.WorktreeCleanup)) error {
		intent, remove := prepare(current)
		require.NotNil(t, remove, intent.Reason)
		result := remove()
		require.Equal(t, "removed", result.Outcome, result.Reason)
		require.Equal(t, head, result.HeadSHA)
		return nil
	}).Once().NotBefore(sweep)
	db.MockStore.EXPECT().Close().Once()

	var out, logs bytes.Buffer
	code := RunWatcher([]string{"--once", "--config", path}, dir, WatcherDependencies{Open: db.open, Merge: &MergeClient{GitHub: g}}, &out, &logs)
	require.Equal(t, 0, code, logs.String())
	require.Equal(t, "o/r#12: status=done pr=45\n", logs.String())
	require.NoDirExists(t, wt)
	require.Empty(t, git("branch", "--list", "feat/12"))
}

func finishedWorkspaceRun() *pyjson.Object {
	return pyjson.O("repository_full_name", "o/r", "github_issue_number", 12, "status", "done", "worktree_basename", "12", "herdr_session", "sushisoup", "herdr_workspace_id", "ws", "herdr_pane_id", "pane", "herdr_terminal_id", "term", "herdr_agent_name", "eng-unit")
}

type watcherTestSession struct {
	*MockStore
	*MockCleanupStore
	opens int
}

func newWatcherTestSession(t *testing.T) *watcherTestSession {
	return &watcherTestSession{MockStore: NewMockStore(t), MockCleanupStore: NewMockCleanupStore(t)}
}

func (db *watcherTestSession) open() (watcherSession, error) {
	db.opens++
	return db, nil
}
