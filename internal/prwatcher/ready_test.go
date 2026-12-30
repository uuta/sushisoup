package prwatcher

import (
	"bytes"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/store"
)

// app.slack_notify.build_ready_to_merge_message: entire message literals,
// including app.review_protocol.external_requirements_text and no final newline.
func TestReadyMessage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
		want  string
	}{
		{"zero", 0, "sushisoup PR ready to merge\no/r#12 -> PR #45\nhttps://github.com/o/r/pull/45\nready to merge — no unresolved non-blocking comments"},
		{"singular", 1, "sushisoup PR ready to merge\no/r#12 -> PR #45\nhttps://github.com/o/r/pull/45\nready to merge — 1 unresolved non-blocking comment"},
		{"plural", 2, "sushisoup PR ready to merge\no/r#12 -> PR #45\nhttps://github.com/o/r/pull/45\nready to merge — 2 unresolved non-blocking comments"},
	} {
		for _, external := range []bool{false, true} {
			name := tc.name
			if external {
				name += "_external"
			}
			t.Run(name, func(t *testing.T) {
				db := NewMockStore(t)
				db.EXPECT().RunEventRecorded(fixtureRunID(12), "slack_ready_to_merge_notified", mock.Anything).Return(false, nil).Maybe()
				row := reconcileRun()
				want := tc.want
				if external {
					row.Set("metadata", pyjson.O("review_execution_id", "review-id"))
					db.EXPECT().ReviewExternalRequirements("review-id").Return([]string{"Check device resume", "Supervisor checks 日本語"}, nil).Once()
					want += "\nSupervisor/human verifies these items before merge.\n- Check device resume\n- Supervisor checks 日本語"
				}
				sent := false
				n := &LiveNotifier{Store: db, Notifications: runnotify.Notifier{Get: func(key string) string {
					require.Equal(t, "SUSHISOUP_SLACK_WEBHOOK_URL", key)
					return "\u0085 webhook \u001f"
				}, Post: func(url, message string) error {
					require.Equal(t, "webhook", url)
					require.Equal(t, want, message)
					sent = true
					return nil
				}}}
				db.EXPECT().RecordRunNotification(fixtureRunID(12), "slack_ready_to_merge_notified", mock.Anything).Run(func(_ string, _ string, mdTyped store.WatcherEvent) {
					md := fixtureJSON(mdTyped)
					require.True(t, sent, "marker must follow the successful send")
					require.True(t, pyjson.Equal(pyjson.O("pr_number", 45, "entry_count", 1), md))
				}).Return(true, nil).Once()
				ok, err := n.Ready(fixtureAs[store.WatcherRun](row), big.NewInt(1), tc.count)
				require.NoError(t, err)
				require.True(t, ok)
			})
		}
	}
}

// app.slack_notify.ready_to_merge_already_notified and notify_ready_to_merge.
func TestReadyDedup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marker any
		entry  *big.Int
		skip   bool
	}{
		{"no_marker", nil, big.NewInt(1), false},
		{"same_entry", pyjson.O("pr_number", 45, "entry_count", 1), big.NewInt(1), true},
		{"reentry", pyjson.O("pr_number", 45, "entry_count", 1), big.NewInt(2), false},
		{"different_pr", pyjson.O("pr_number", 99, "entry_count", 1), big.NewInt(1), false},
		{"python_equal", pyjson.O("pr_number", 45.0, "entry_count", true), big.NewInt(1), true},
		{"non_mapping", []any{45, 1}, big.NewInt(1), false},
		{"missing_entry", pyjson.O("pr_number", 45), big.NewInt(1), false},
		{"missing_pr", pyjson.O("entry_count", 1), big.NewInt(1), false},
		{"string_not_integer", pyjson.O("pr_number", "45", "entry_count", 1), big.NewInt(1), false},
		{"large_entry", pyjson.O("pr_number", 45, "entry_count", new(big.Int).Lsh(big.NewInt(1), 100)), new(big.Int).Lsh(big.NewInt(1), 100), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := NewMockStore(t)
			db.EXPECT().RunEventRecorded(fixtureRunID(12), "slack_ready_to_merge_notified", mock.Anything).Return(false, nil).Maybe()
			row := reconcileRun()
			row.Set("metadata", pyjson.O("slack_ready_to_merge_notified", tc.marker, "review_execution_id", "review-id"))
			n := &LiveNotifier{Store: db, Notifications: runnotify.Notifier{Get: func(string) string { return "webhook" }}}
			posts := 0
			n.Notifications.Post = func(string, string) error { posts++; return nil }
			if !tc.skip {
				db.EXPECT().ReviewExternalRequirements("review-id").Return(nil, nil).Once()
				db.EXPECT().RecordRunNotification(fixtureRunID(12), "slack_ready_to_merge_notified", fixturePredicate[store.WatcherEvent](func(md *pyjson.Object) bool {
					return pyjson.Equal(md, pyjson.O("pr_number", 45, "entry_count", tc.entry))
				})).Return(true, nil).Once()
			}
			ok, err := n.Ready(fixtureAs[store.WatcherRun](row), tc.entry, 0)
			require.NoError(t, err)
			require.Equal(t, !tc.skip, ok)
			if tc.skip {
				require.Zero(t, posts)
			} else {
				require.Equal(t, 1, posts)
			}
		})
	}
}

func TestReadySkip(t *testing.T) {
	for _, kind := range []string{"unset", "blank", "no_pr"} {
		t.Run(kind, func(t *testing.T) {
			row := reconcileRun()
			row.Set("metadata", pyjson.O("review_execution_id", "review-id"))
			url := ""
			if kind == "blank" {
				url = "\u0085\u001f\t "
			}
			if kind == "no_pr" {
				url = "webhook"
				row.Set("pr_number", nil)
			}
			n := &LiveNotifier{Store: NewMockStore(t), Notifications: runnotify.Notifier{Get: func(string) string { return url }, Post: func(string, string) error { t.Fatal("unexpected send"); return nil }}}
			ok, err := n.Ready(fixtureAs[store.WatcherRun](row), big.NewInt(1), 0)
			require.NoError(t, err)
			require.False(t, ok)
		})
	}
	t.Run("default_environment", func(t *testing.T) {
		t.Setenv("SUSHISOUP_SLACK_WEBHOOK_URL", "\u0085 ")
		n := &LiveNotifier{Store: NewMockStore(t)}
		ok, err := n.Ready(fixtureAs[store.WatcherRun](reconcileRun()), big.NewInt(1), 0)
		require.NoError(t, err)
		require.False(t, ok)
	})
}

// app.slack_notify.notify_ready_to_merge: a failed send never writes a marker;
// the same persisted row is retried, then its acknowledged marker suppresses it.
func TestReadyRetry(t *testing.T) {
	db := NewMockStore(t)
	recorded := false
	db.EXPECT().RunEventRecorded(fixtureRunID(12), "slack_ready_to_merge_notified", mock.Anything).RunAndReturn(func(string, string, store.WatcherEvent) (bool, error) { return recorded, nil }).Times(3)
	row := reconcileRun()
	oldMarker := pyjson.O("pr_number", 45, "entry_count", 0)
	row.Set("metadata", pyjson.O("slack_ready_to_merge_notified", oldMarker))
	var buf bytes.Buffer
	posts := 0
	n := &LiveNotifier{Store: db, Notifications: runnotify.Notifier{Err: &buf, Get: func(string) string { return "webhook" }, Post: func(string, string) error {
		posts++
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "slack down")
	}}}
	ok, err := n.Ready(fixtureAs[store.WatcherRun](row), big.NewInt(1), 0)
	require.NoError(t, err)
	require.False(t, ok)
	db.AssertNotCalled(t, "CommandMergeMetadata", mock.Anything, mock.Anything, mock.Anything)
	require.Same(t, oldMarker, objectOrEmpty(row.Get("metadata")).Get("slack_ready_to_merge_notified"))
	require.Equal(t, "WARN: Slack ready_to_merge notification failed for o/r#12 (PR #45): RuntimeError: slack down\n", buf.String())
	n.Notifications.Post = func(string, string) error { posts++; return nil }
	db.EXPECT().RecordRunNotification(fixtureRunID(12), "slack_ready_to_merge_notified", mock.Anything).Run(func(_ string, _ string, _ store.WatcherEvent) {
		require.Equal(t, 2, posts)
		recorded = true
	}).Return(true, nil).Once()
	ok, err = n.Ready(fixtureAs[store.WatcherRun](row), big.NewInt(1), 0)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = n.Ready(fixtureAs[store.WatcherRun](row), big.NewInt(1), 0)
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, 2, posts)
}

// app.slack_notify.notify_ready_to_merge: both exception boundaries return false.
func TestReadyFailures(t *testing.T) {
	for _, kind := range []string{"document", "document_panic", "send_panic", "marker", "marker_panic"} {
		t.Run(kind, func(t *testing.T) {
			db := NewMockStore(t)
			db.EXPECT().RunEventRecorded(fixtureRunID(12), "slack_ready_to_merge_notified", mock.Anything).Return(false, nil).Maybe()
			row := reconcileRun()
			var buf bytes.Buffer
			posts := 0
			n := &LiveNotifier{Store: db, Notifications: runnotify.Notifier{Err: &buf, Get: func(string) string { return "webhook" }, Post: func(string, string) error {
				posts++
				if kind == "send_panic" {
					panic("failed")
				}
				return nil
			}}}
			if kind == "document" || kind == "document_panic" {
				row.Set("metadata", pyjson.O("review_execution_id", "review-id"))
				call := db.EXPECT().ReviewExternalRequirements("review-id").Return(nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "failed")).Once()
				if kind == "document_panic" {
					call.Run(func(mock.Arguments) { panic("failed") })
				}
			}
			want := "WARN: Slack ready_to_merge notification failed for o/r#12 (PR #45): RuntimeError: failed\n"
			if kind == "marker" || kind == "marker_panic" {
				call := db.EXPECT().RecordRunNotification(fixtureRunID(12), "slack_ready_to_merge_notified", mock.Anything).Run(func(string, string, store.WatcherEvent) { require.Equal(t, 1, posts) }).Return(false, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "failed")).Once()
				if kind == "marker_panic" {
					call.Run(func(mock.Arguments) { panic("failed") })
				}
				want = "WARN: Slack ready_to_merge notify marker persist failed for o/r#12 (PR #45); message sent but may re-send next pass: RuntimeError: failed\n"
			}
			ok, err := n.Ready(fixtureAs[store.WatcherRun](row), big.NewInt(1), 0)
			require.NoError(t, err)
			require.False(t, ok)
			require.Equal(t, want, buf.String())
			if kind == "document" || kind == "document_panic" {
				require.Zero(t, posts)
			} else {
				require.Equal(t, 1, posts)
			}
			require.False(t, pyjson.Truthy(objectOrEmpty(row.Get("metadata")).Get("slack_ready_to_merge_notified")))
		})
	}
}

// notify_ready_to_merge reads only a truthy review_execution_id and omits an
// absent/empty unverifiable_external list (including historical documents).
func TestReadyExternalLookup(t *testing.T) {
	for _, tc := range []struct {
		name      string
		execution any
		document  *pyjson.Object
	}{
		{"none", nil, nil},
		{"empty_id", "", nil},
		{"false_id", false, nil},
		{"zero_id", 0, nil},
		{"historical", "review-id", pyjson.O()},
		{"empty_list", "review-id", pyjson.O("unverifiable_external", []any{})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := NewMockStore(t)
			db.EXPECT().RunEventRecorded(fixtureRunID(12), "slack_ready_to_merge_notified", mock.Anything).Return(false, nil).Maybe()
			row := reconcileRun()
			row.Set("metadata", pyjson.O("review_execution_id", tc.execution))
			if tc.document != nil {
				db.EXPECT().ReviewExternalRequirements("review-id").Return(nil, nil).Once()
			}
			n := &LiveNotifier{Store: db, Notifications: runnotify.Notifier{Get: func(string) string { return "webhook" }, Post: func(_ string, message string) error {
				require.Equal(t, "sushisoup PR ready to merge\no/r#12 -> PR #45\nhttps://github.com/o/r/pull/45\nready to merge — no unresolved non-blocking comments", message)
				return nil
			}}}
			db.EXPECT().RecordRunNotification(fixtureRunID(12), "slack_ready_to_merge_notified", mock.Anything).Return(true, nil).Once()
			ok, err := n.Ready(fixtureAs[store.WatcherRun](row), big.NewInt(1), 0)
			require.NoError(t, err)
			require.True(t, ok)
		})
	}
}

// The production wrapper uses the shared bounded Slack adapter. Exercise the
// default poster against HTTP, never the live webhook or an ambient URL.
func TestReadyDefaultPoster(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			posted := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "POST", r.Method)
				require.Equal(t, "application/json", r.Header.Get("Content-Type"))
				var payload map[string]string
				require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
				require.Equal(t, map[string]string{"text": "sushisoup PR ready to merge\no/r#12 -> PR #45\nhttps://github.com/o/r/pull/45\nready to merge — no unresolved non-blocking comments"}, payload)
				posted = true
				w.WriteHeader(status)
			}))
			defer server.Close()
			t.Setenv("SUSHISOUP_SLACK_WEBHOOK_URL", "\u0085"+server.URL+" ")
			db := NewMockStore(t)
			db.EXPECT().RunEventRecorded(fixtureRunID(12), "slack_ready_to_merge_notified", mock.Anything).Return(false, nil).Maybe()
			var buf bytes.Buffer
			n := &LiveNotifier{Store: db, Notifications: runnotify.Notifier{Err: &buf}}
			if status == http.StatusOK {
				db.EXPECT().RecordRunNotification(fixtureRunID(12), "slack_ready_to_merge_notified", mock.Anything).Run(func(string, string, store.WatcherEvent) { require.True(t, posted) }).Return(true, nil).Once()
			}
			ok, err := n.Ready(fixtureAs[store.WatcherRun](reconcileRun()), big.NewInt(1), 0)
			require.NoError(t, err)
			require.Equal(t, status == http.StatusOK, ok)
			require.True(t, posted)
			if status == http.StatusOK {
				require.Empty(t, buf.String())
			} else {
				require.Contains(t, buf.String(), "WARN: Slack ready_to_merge notification failed for o/r#12 (PR #45): ")
			}
		})
	}
}
