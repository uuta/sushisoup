package prwatcher

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/watcherrors"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/store"
)

// A strict decode failure reaches the watcher-level "raised" WARN after the
// durable transition; Slack delivery belongs to workflow monitor.
func TestLiveNotificationDecodeFailure(t *testing.T) {
	for _, kind := range []string{"comment", "view", "close"} {
		t.Run(kind, func(t *testing.T) {
			fakeNotifierGH(t)
			t.Setenv("TEST_GH_BAD", kind)
			db := NewMockStore(t)
			run := reconcileRun()
			row := run.Copy()
			var buf bytes.Buffer
			slackObserved := false
			n := &LiveNotifier{Store: closeIssueStore(t), Notifications: runnotify.Notifier{Err: &buf, Get: func(key string) string {
				require.Equal(t, "SUSHISOUP_SLACK_WEBHOOK_URL", key)
				slackObserved = true
				return ""
			}}}
			r := reconcileReality()
			what := "done GitHub cleanup raised"
			if kind == "comment" {
				row.Set("status", "blocked")
				db.EXPECT().MarkBlocked(fixtureRunID, "why", mock.Anything, []string{"pr_watching"}).Return(fixtureAs[store.WatcherRun](row), nil).Once()
				what = "blocked GitHub notification raised"
			} else {
				row.Set("status", "done")
				r.Merged = true
				db.EXPECT().MarkDone(fixtureRunID, mock.Anything, []string{"pr_watching"}).Return(fixtureAs[store.WatcherRun](row), nil).Once()
			}
			s := newReconcileState(fixtureAs[store.WatcherRun](run), r, db, nil, n, &buf)
			var got any
			var err error
			if kind == "comment" {
				got, err = s.blocked("why", s.metadata)
			} else {
				got, _, err = s.merged()
			}
			require.NoError(t, err)
			requireFixture(t, row, got)
			require.False(t, slackObserved)
			require.Equal(t, "WARN: "+what+" for o/r#12: UnicodeDecodeError: output is not valid UTF-8\n", buf.String())
		})
	}
}

func fakeNotifierGH(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "args")
	t.Setenv("PATH", dir)
	t.Setenv("HOME", dir)
	t.Setenv("TEST_GH_ARGS", log)
	script := `#!/bin/sh
printf "%s\000" "$@" >> "$TEST_GH_ARGS"
printf "\000" >> "$TEST_GH_ARGS"
case "$2" in
 view) if [ "$TEST_GH_BAD" = view ]; then printf '\377'; else printf "%s" "$TEST_GH_VIEW"; fi; printf "%s" "$TEST_GH_STDERR" >&2; exit "$TEST_GH_VIEW_CODE";;
 close|comment) if [ "$TEST_GH_BAD" = "$2" ]; then printf '\377'; fi; printf "%s" "$TEST_GH_STDERR" >&2; exit "$TEST_GH_WRITE_CODE";;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700))
	t.Setenv("TEST_GH_VIEW", `{"state":"OPEN","labels":[]}`)
	t.Setenv("TEST_GH_VIEW_CODE", "0")
	t.Setenv("TEST_GH_WRITE_CODE", "0")
	t.Setenv("TEST_GH_STDERR", "")
	t.Setenv("TEST_GH_BAD", "")
	return log
}
func notifierArgv(t *testing.T, path string) [][]string {
	t.Helper()
	b, e := os.ReadFile(path)
	require.NoError(t, e)
	var out [][]string
	for _, call := range strings.Split(strings.TrimSuffix(string(b), "\x00\x00"), "\x00\x00") {
		out = append(out, strings.Split(call, "\x00"))
	}
	return out
}

// app.done.cleanup_issue_done: exact argv and all best-effort outcomes.
func TestLiveDone(t *testing.T) {
	for _, tc := range []struct {
		name, view, code, writeCode, bad, warn string
		closed, ok, err                        bool
	}{
		{name: "open", view: `{"state":"OPEN","labels":[]}`, ok: true},
		{name: "closed", view: `{"state":"CLOSED","labels":[{"name":"status:in-progress"}]}`, closed: true, ok: true},
		{name: "lowercase_closed", view: `{"state":"closed"}`, closed: true, ok: true},
		{name: "unknown", view: `{"state":"UNRECOGNIZED"}`, ok: true},
		{name: "read_failed", code: "1", ok: true, warn: "WARN: done cleanup could not read o/r#12: failure\n      Attempting to close the issue anyway.\n"},
		{name: "malformed", view: `oops`, ok: true, warn: "WARN: done cleanup got unparseable issue JSON for o/r#12: "},
		{name: "null", view: `null`, ok: true, warn: "WARN: done cleanup got NoneType instead of an issue object for o/r#12\n"},
		{name: "array", view: `[]`, ok: true, warn: "WARN: done cleanup got list instead of an issue object for o/r#12\n"},
		{name: "close_failed", view: `{}`, writeCode: "1", warn: "WARN: done issue close failed for o/r#12: failure\n"},
		{name: "bad_view_bytes", bad: "view", err: true},
		{name: "bad_close_bytes", view: `{}`, bad: "close", err: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := fakeNotifierGH(t)
			t.Setenv("TEST_GH_VIEW", tc.view)
			if tc.code != "" {
				t.Setenv("TEST_GH_VIEW_CODE", tc.code)
			}
			if tc.writeCode != "" {
				t.Setenv("TEST_GH_WRITE_CODE", tc.writeCode)
			}
			t.Setenv("TEST_GH_BAD", tc.bad)
			t.Setenv("TEST_GH_STDERR", " failure\n")
			var buf bytes.Buffer
			n := &LiveNotifier{Store: closeIssueStore(t), Notifications: runnotify.Notifier{Err: &buf}}
			ok, e := n.Done(fixtureAs[store.WatcherRun](reconcileRun()))
			require.Equal(t, tc.ok, ok)
			if tc.err {
				require.Equal(t, "UnicodeDecodeError", watcherrors.Class(e))
			} else {
				require.NoError(t, e)
			}
			if tc.name == "malformed" {
				require.True(t, strings.HasPrefix(buf.String(), tc.warn))
			} else {
				require.Equal(t, tc.warn, buf.String())
			}
			calls := [][]string{{"issue", "view", "12", "--repo", "o/r", "--json", "state,labels"}}
			if !tc.closed && tc.bad != "view" {
				calls = append(calls, []string{"issue", "close", "12", "--repo", "o/r"})
			}
			require.Equal(t, calls, notifierArgv(t, log))
		})
	}
}

// app.blocked.post_blocked_comment: the callers reason replaces only the copy.
func TestLiveComment(t *testing.T) {
	for _, outcome := range []string{"success", "failure", "bad_bytes"} {
		t.Run(outcome, func(t *testing.T) {
			log := fakeNotifierGH(t)
			if outcome == "failure" {
				t.Setenv("TEST_GH_WRITE_CODE", "1")
				t.Setenv("TEST_GH_STDERR", " failed\n")
			}
			if outcome == "bad_bytes" {
				t.Setenv("TEST_GH_BAD", "comment")
			}
			row := reconcileRun()
			row.Set("block_reason", "durable reason")
			var buf bytes.Buffer
			n := &LiveNotifier{Store: closeIssueStore(t), Notifications: runnotify.Notifier{Err: &buf}}
			e := n.Comment(fixtureAs[store.WatcherRun](row), "caller reason")
			require.Equal(t, "durable reason", row.Get("block_reason"))
			if outcome == "bad_bytes" {
				require.Equal(t, "UnicodeDecodeError", watcherrors.Class(e))
			} else {
				require.NoError(t, e)
			}
			if outcome == "failure" {
				require.Equal(t, "WARN: blocked comment failed for o/r#12: failed\n", buf.String())
			} else {
				require.Empty(t, buf.String())
			}
			require.Equal(t, [][]string{{"issue", "comment", "12", "--repo", "o/r", "--body", runnotify.BlockedCommentBody("caller reason", fixtureRunID)}}, notifierArgv(t, log))
		})
	}
}

func TestLiveBlockedOwnedByMonitor(t *testing.T) {
	n := &LiveNotifier{}
	require.NoError(t, n.Blocked(fixtureAs[store.WatcherRun](reconcileRun()), true))
}

func TestLiveContractResetComment(t *testing.T) {
	for _, outcome := range []string{"success", "failure", "bad_bytes"} {
		t.Run(outcome, func(t *testing.T) {
			log := fakeNotifierGH(t)
			if outcome == "failure" {
				t.Setenv("TEST_GH_WRITE_CODE", "1")
			}
			if outcome == "bad_bytes" {
				t.Setenv("TEST_GH_BAD", "comment")
			}
			n := &LiveNotifier{}
			err := n.ContractReset(fixtureAs[store.WatcherRun](reconcileRun()), "Reset PR review repair allowance after Issue body edit.")
			if outcome == "success" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.Equal(t, [][]string{{"issue", "comment", "12", "--repo", "o/r", "--body", "Reset PR review repair allowance after Issue body edit."}}, notifierArgv(t, log))
		})
	}
}

func closeIssueStore(t *testing.T) *MockStore {
	db := NewMockStore(t)
	db.EXPECT().CloseMergedIssue(mock.Anything, mock.Anything).
		RunAndReturn(func(_ *store.WatcherRun, closeIssue func() (bool, error)) (bool, error) { return closeIssue() }).Maybe()
	return db
}
