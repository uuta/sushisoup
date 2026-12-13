package prwatcher

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/watcherrors"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func mergeRun() *pyjson.Object { r := reconcileRun(); r.Set("parent_branch", "main"); return r }
func mergePull() *pyjson.Object {
	return pyjson.O("number", 45, "url", "https://api.github.com/repos/o/r/pulls/45", "html_url", "https://github.com/o/r/pull/45", "state", "closed", "merged", true, "merged_at", "2026-09-17T11:41:48Z", "head", pyjson.O("ref", "feat/12", "sha", strings.Repeat("a", 40), "repo", pyjson.O("full_name", "o/r")), "base", pyjson.O("ref", "main", "repo", pyjson.O("full_name", "o/r")))
}
func mergeTimeline() []any {
	return []any{pyjson.O("event", "cross-referenced", "source", pyjson.O("issue", pyjson.O("pull_request", pyjson.O("url", "https://api.github.com/repos/o/r/pulls/45"))))}
}
func expectMergeRead(t *testing.T, g *MockMergeGitHub, endpoint string, pages bool, v any) {
	t.Helper()
	raw, e := pyjson.Encode(v, 0)
	require.NoError(t, e)
	args := []string{"api", "--method", "GET", endpoint}
	if pages {
		args = append(args, "--paginate", "--slurp")
	}
	g.EXPECT().Run(args).Return(gh.Result{Out: string(raw)}).Once()
}

// observe_merge: exact ordered urlencode and REST argv.
func TestMergeDiscovery(t *testing.T) {
	g := NewMockMergeGitHub(t)
	r := mergeRun()
	r.Set("pr_number", nil)
	expectMergeRead(t, g, "repos/o/r/pulls?state=all&head=o%3Afeat%2F12&base=main&per_page=100", true, []any{[]any{pyjson.O("number", 45)}})
	expectMergeRead(t, g, "repos/o/r/pulls/45", false, mergePull())
	expectMergeRead(t, g, "repos/o/r/issues/12/timeline?per_page=100", true, []any{[]any{}, mergeTimeline()})
	now := time.Date(2026, 9, 18, 0, 0, 0, 0, time.UTC)
	o, e := (&MergeClient{GitHub: g, Now: func() time.Time { return now }}).ObserveMerge(fixtureAs[store.WatcherRun](r))
	require.NoError(t, e)
	require.Equal(t, "merged", fixtureJSON(o).Get("outcome"))
	require.Equal(t, "2026-09-18T00:00:00+00:00", fixtureJSON(o).Get("observed_at"))
}
func TestMergeBadByteEscapes(t *testing.T) {
	g := NewMockMergeGitHub(t)
	g.EXPECT().Run([]string{"api", "--method", "GET", "repos/o/r/pulls/45"}).Return(gh.Result{Out: string([]byte{255})}).Once()
	_, e := (&MergeClient{GitHub: g}).ObserveMerge(fixtureAs[store.WatcherRun](mergeRun()))
	require.Equal(t, "UnicodeDecodeError", watcherrors.Class(e))
}

// observe_merge: no candidate is selected from an ambiguous or empty result.
func TestMergeCandidates(t *testing.T) {
	for _, tc := range []struct {
		name         string
		candidates   any
		outcome, err string
	}{
		{"none", []any{}, "no_matching_pr", ""}, {"ambiguous", []any{pyjson.O("number", 45), pyjson.O("number", 46)}, "ambiguous_pr", ""},
		{"bool", []any{pyjson.O("number", true)}, "", "GitHub PR candidate has no valid number"},
		{"float", []any{pyjson.O("number", 45.5)}, "", "GitHub PR candidate has no valid number"},
		{"missing", []any{nil}, "", "GitHub PR candidate has no valid number"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewMockMergeGitHub(t)
			r := mergeRun()
			r.Set("pr_number", nil)
			expectMergeRead(t, g, "repos/o/r/pulls?state=all&head=o%3Afeat%2F12&base=main&per_page=100", true, []any{tc.candidates})
			o, e := (&MergeClient{GitHub: g}).ObserveMerge(fixtureAs[store.WatcherRun](r))
			if tc.err != "" {
				require.EqualError(t, e, tc.err)
			} else {
				require.NoError(t, e)
				require.Equal(t, tc.outcome, fixtureJSON(o).Get("outcome"))
			}
		})
	}
}

// observe_merge: exact coordinates, explicit merge truth, timestamps and link.
func TestMergeOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, outcome, err string
		edit               func(*pyjson.Object)
		events             []any
	}{
		{name: "number", outcome: "pr_coordinates_mismatch", edit: func(p *pyjson.Object) { p.Set("number", 46) }},
		{name: "url", outcome: "pr_coordinates_mismatch", edit: func(p *pyjson.Object) { p.Set("url", "https://api.github.com/repos/x/r/pulls/45") }},
		{name: "head", outcome: "pr_coordinates_mismatch", edit: func(p *pyjson.Object) { objectOrEmpty(p.Get("head")).Set("ref", "feat/13") }},
		{name: "retargeted_base", outcome: "merged", edit: func(p *pyjson.Object) { objectOrEmpty(p.Get("base")).Set("ref", "develop") }, events: mergeTimeline()},
		{name: "fork", outcome: "pr_coordinates_mismatch", edit: func(p *pyjson.Object) { objectOrEmpty(p.Get("head")).Set("repo", pyjson.O("full_name", "fork/r")) }},
		{name: "base_repo", outcome: "pr_coordinates_mismatch", edit: func(p *pyjson.Object) { objectOrEmpty(p.Get("base")).Set("repo", pyjson.O("full_name", "o/other")) }},
		{name: "missing_fork", outcome: "pr_coordinates_mismatch", edit: func(p *pyjson.Object) { objectOrEmpty(p.Get("head")).Set("repo", nil) }},
		{name: "unmerged", outcome: "not_merged", edit: func(p *pyjson.Object) { p.Set("merged", false) }},
		{name: "truthy_not_true", outcome: "not_merged", edit: func(p *pyjson.Object) { p.Set("merged", 1) }},
		{name: "no_time", outcome: "not_merged", edit: func(p *pyjson.Object) { p.Set("merged_at", nil) }},
		{name: "open", outcome: "not_merged", edit: func(p *pyjson.Object) { p.Set("state", "open") }},
		{name: "bad_coordinates", err: "GitHub PR coordinates are malformed", edit: func(p *pyjson.Object) { p.Set("head", true) }},
		{name: "bad_sha", err: "merged PR has no valid head SHA", edit: func(p *pyjson.Object) { objectOrEmpty(p.Get("head")).Set("sha", strings.Repeat("A", 40)) }},
		{name: "non_ascii_sha", err: "merged PR has no valid head SHA", edit: func(p *pyjson.Object) { objectOrEmpty(p.Get("head")).Set("sha", strings.Repeat("a", 39)+"ａ") }},
		{name: "no_link", outcome: "issue_link_unverified", events: []any{}},
		{name: "other_link", outcome: "issue_link_unverified", events: []any{pyjson.O("event", "cross-referenced", "source", pyjson.O("issue", pyjson.O("pull_request", pyjson.O("url", "https://api.github.com/repos/o/r/pulls/450"))))}},
		{name: "reopened", outcome: "issue_reopened_after_merge", events: append(mergeTimeline(), pyjson.O("event", "reopened", "created_at", "2026-09-17T12:00:00Z"))},
		{name: "earlier_reopen", outcome: "merged", events: append(mergeTimeline(), pyjson.O("event", "reopened", "created_at", "2026-09-17T11:00:00+00:00"))},
		{name: "naive", err: "GitHub merge/timeline timestamps are malformed", edit: func(p *pyjson.Object) { p.Set("merged_at", "2026-09-17T12:00:00") }},
		{name: "bad_time", err: "GitHub merge/timeline timestamps are malformed", edit: func(p *pyjson.Object) { p.Set("merged_at", "bad") }},
		{name: "bad_event", err: "GitHub merge/timeline timestamps are malformed", events: []any{nil}},
		{name: "naive_reopen", err: "GitHub merge/timeline timestamps are malformed", events: []any{pyjson.O("event", "reopened", "created_at", "2026-09-18T00:00:00")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewMockMergeGitHub(t)
			p := mergePull()
			if tc.edit != nil {
				tc.edit(p)
			}
			expectMergeRead(t, g, "repos/o/r/pulls/45", false, p)
			needsEvents := tc.events != nil || tc.name == "naive" || tc.name == "bad_time"
			if needsEvents {
				events := tc.events
				if events == nil {
					events = mergeTimeline()
				}
				expectMergeRead(t, g, "repos/o/r/issues/12/timeline?per_page=100", true, []any{events})
			}
			o, e := (&MergeClient{GitHub: g}).ObserveMerge(fixtureAs[store.WatcherRun](mergeRun()))
			if tc.err != "" {
				require.EqualError(t, e, tc.err)
			} else {
				require.NoError(t, e)
				require.Equal(t, tc.outcome, fixtureJSON(o).Get("outcome"))
				if tc.outcome == "not_merged" {
					require.Equal(t, p.Get("state"), fixtureJSON(o).Get("pr_state"))
				}
				if tc.outcome == "merged" {
					require.Equal(t, objectOrEmpty(p.Get("base")).Get("ref"), fixtureJSON(o).Get("base_branch"))
				}
			}
		})
	}
}
func TestMergeReadErrors(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		code      int
		pages     bool
		want      string
	}{
		{"api", "", 1, false, "GitHub merge observation failed (exit 1)"},
		{"json", "{", 0, false, "GitHub merge observation returned malformed JSON"},
		{"pages_object", "{}", 0, true, "GitHub merge observation returned malformed JSON"},
		{"page_object", "[{}]", 0, true, "GitHub merge observation returned malformed JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewMockMergeGitHub(t)
			args := []string{"api", "--method", "GET", "endpoint"}
			if tc.pages {
				args = append(args, "--paginate", "--slurp")
			}
			g.EXPECT().Run(args).Return(gh.Result{Out: tc.out, Code: tc.code}).Once()
			_, e := (&MergeClient{GitHub: g}).read("endpoint", tc.pages)
			require.EqualError(t, e, tc.want)
		})
	}
}

// reconcile_once: only configured, enabled repositories may be observed.
func TestMergeDisabled(t *testing.T) {
	for _, repos := range []map[string]config.Repository{{}, {"o/r": {Enabled: false}}} {
		db := NewMockStore(t)
		o := NewMockMergeObserver(t)
		n := NewMockNotifier(t)
		db.EXPECT().ListMergeReconciliationRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{mergeRun()}), nil).Once()
		rows, e := ReconcileMerges(db, repos, o, n, &bytes.Buffer{})
		require.NoError(t, e)
		require.Empty(t, rows)
	}
}

// reconcile_once: complete before cleanup, with literal Python diagnostics.
func TestMergeReconciliation(t *testing.T) {
	for _, name := range []string{"complete", "cleanup_false", "cleanup_error", "cleanup_panic", "stale", "unverified", "runtime", "key", "type", "attribute", "unicode"} {
		t.Run(name, func(t *testing.T) {
			db, o, n := NewMockStore(t), NewMockMergeObserver(t), NewMockNotifier(t)
			run := mergeRun()
			done := run.Copy()
			done.Set("status", "done")
			ev := pyjson.O("outcome", "merged", "pr_number", 45)
			var obsErr error
			want := ""
			complete := true
			switch name {
			case "stale":
				want = "Merge reconciliation o/r#12: run changed; reobserve next pass\n"
			case "unverified":
				complete = false
				ev.Set("outcome", "ambiguous_pr")
				want = "Merge reconciliation o/r#12: ambiguous_pr\n"
			case "runtime":
				complete = false
				obsErr = runtimeError("API unavailable")
				want = "WARN: merge reconciliation o/r#12: API unavailable\n"
			case "key", "type", "attribute":
				complete = false
				class := map[string]string{"key": "KeyError", "type": "TypeError", "attribute": "AttributeError"}[name]
				obsErr = reviewprotocol.NewError(reviewprotocol.Class(class), "bad")
				want = "WARN: merge reconciliation o/r#12: malformed GitHub observation\n"
			case "unicode":
				complete = false
				obsErr = reviewprotocol.NewError(reviewprotocol.ClassUnicodeDecodeError, "bad")
			case "cleanup_false":
				want = "WARN: merged issue cleanup incomplete for o/r#12\n"
			case "cleanup_error", "cleanup_panic":
				want = "WARN: merged issue cleanup failed for o/r#12: RuntimeError\n"
			}
			db.EXPECT().ListMergeReconciliationRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
			o.EXPECT().ObserveMerge(fixtureMatch[*store.WatcherRun](run)).Return(fixtureAs[store.MergeObservation](ev), obsErr).Once()
			if complete {
				result := done
				if name == "stale" {
					result = nil
				}
				write := db.EXPECT().CompleteObservedMerge(fixtureMatch[*store.WatcherRun](run), 45, fixtureMatch[*store.MergeObservation](ev)).Return(fixtureAs[store.WatcherRun](result), nil).Once()
				if result != nil {
					call := n.EXPECT().Done(fixtureMatch[*store.WatcherRun](run))
					call.NotBefore(write).Once()
					switch name {
					case "cleanup_error":
						call.Return(false, runtimeError("offline"))
					case "cleanup_panic":
						call.Run(func(*store.WatcherRun) { panic("offline") }).Return(false, nil)
					default:
						call.Return(name != "cleanup_false", nil)
					}
				}
			}
			var logs bytes.Buffer
			rows, e := ReconcileMerges(db, map[string]config.Repository{"o/r": {Enabled: true}}, o, n, &logs)
			if name == "unicode" {
				require.Equal(t, "UnicodeDecodeError", watcherrors.Class(e))
			} else {
				require.NoError(t, e)
			}
			require.Equal(t, want, logs.String())
			if complete && name != "stale" {
				require.Equal(t, fixtureRows[store.WatcherRun]([]*pyjson.Object{done}), rows)
			} else {
				require.Empty(t, rows)
			}
		})
	}
}
