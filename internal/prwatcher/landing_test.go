package prwatcher

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

var landedTip = strings.Repeat("b", 40)
var landedEarlier = strings.Repeat("c", 40)
var landedBase = strings.Repeat("d", 40)

func landingFixture(method string) (map[string]any, []string) {
	prefix := "repos/o/r/commits/"
	commit := func(sha string, parents ...string) *pyjson.Object {
		ps := []any{}
		for _, p := range parents {
			ps = append(ps, pyjson.O("sha", p))
		}
		return pyjson.O("sha", sha, "parents", ps)
	}
	responses := map[string]any{}
	expected := []string{landedTip}
	if method == "merge" {
		responses[prefix+landedTip] = commit(landedTip, landedBase, strings.Repeat("a", 40))
		return responses, expected
	}
	parent := landedBase
	if method == "rebase" {
		parent = landedEarlier
		expected = []string{landedEarlier, landedTip}
	}
	responses[prefix+landedTip] = commit(landedTip, parent)
	responses[prefix+landedTip+"/pulls?per_page=100"] = []any{[]any{pyjson.O("number", 45)}}
	if method == "rebase" {
		responses[prefix+landedEarlier] = commit(landedEarlier, landedBase)
		responses[prefix+landedEarlier+"/pulls?per_page=100"] = []any{[]any{}, []any{pyjson.O("number", 45)}}
	}
	responses[prefix+landedBase] = commit(landedBase, strings.Repeat("e", 40))
	responses[prefix+landedBase+"/pulls?per_page=100"] = []any{[]any{pyjson.O("number", 44)}}
	return responses, expected
}
func landingFacts() *pyjson.Object {
	return pyjson.O("pr_number", 45, "merge_commit_sha", landedTip, "head_sha", strings.Repeat("a", 40), "base_branch", "main", "merged_at", "2026-11-07T01:00:00Z", "merged_by", "human")
}

func TestLandingBothPaths(t *testing.T) {
	for _, method := range []string{"merge", "squash", "rebase"} {
		for _, path := range []string{"watcher", "external"} {
			t.Run(method+"/"+path, func(t *testing.T) {
				fixtures, want := landingFixture(method)
				run := mergeRun()
				run.Set("has_work_record", true)
				var facts *pyjson.Object
				if path == "external" {
					g := NewMockMergeGitHub(t)
					pr := mergePull()
					pr.Set("merge_commit_sha", landedTip)
					pr.Set("merged_by", pyjson.O("login", "human"))
					expectMergeRead(t, g, "repos/o/r/pulls/45", false, pr)
					expectMergeRead(t, g, "repos/o/r/issues/12/timeline?per_page=100", true, []any{mergeTimeline()})
					for endpoint, v := range fixtures {
						expectMergeRead(t, g, endpoint, strings.Contains(endpoint, "/pulls?"), v)
					}
					observed, err := (&MergeClient{GitHub: g}).ObserveMerge(fixtureAs[store.WatcherRun](run))
					facts = fixtureJSON(observed)
					require.NoError(t, err)
				} else {
					c, g, _ := client(t)
					for endpoint, v := range fixtures {
						args := []string{"gh", "api", "--method", "GET", endpoint}
						if strings.Contains(endpoint, "/pulls?") {
							args = append(args, "--paginate", "--slurp")
						}
						expect(g, args, 0, jsonText(t, v), "")
					}
					db, n := NewMockStore(t), NewMockNotifier(t)
					r := reconcileReality()
					r.Merged = true
					r.MergeFacts = fixtureAs[store.MergeObservation](landingFacts())
					done := run.Copy()
					done.Set("status", "done")
					db.EXPECT().MarkDone("o/r", 12, mock.Anything, []string{"pr_watching"}).Run(func(_ string, _ int, mdTyped *store.WatcherMetadata, _ []string) {
						md := fixtureJSON(mdTyped)
						facts = objectOrEmpty(md.Get("merge_record"))
					}).Return(fixtureAs[store.WatcherRun](done), nil).Once()
					n.EXPECT().Done(fixtureMatch[*store.WatcherRun](run)).Return(true, nil).Once()
					s := newReconcileState(fixtureAs[store.WatcherRun](run), r, db, nil, n, &bytes.Buffer{})
					s.ciClient = *c
					_, _, err := s.merged()
					require.NoError(t, err)
				}
				require.Equal(t, method, facts.Get("merge_method"))
				require.Equal(t, want, fixtureAs[store.MergeObservation](facts).LandingSHAs)
				require.Equal(t, landedBase, facts.Get("base_sha"))
				require.Equal(t, "human", facts.Get("merged_by"))
			})
		}
	}
}

func TestMergeFactsRetry(t *testing.T) {
	run := mergeRun()
	run.Set("has_work_record", true)
	db, n := NewMockStore(t), NewMockNotifier(t)
	c, g, _ := client(t)
	args := []string{"gh", "api", "--method", "GET", "repos/o/r/commits/" + landedTip}
	expect(g, args, 1, "", "temporary")
	r := reconcileReality()
	r.Merged = true
	r.MergeFacts = fixtureAs[store.MergeObservation](landingFacts())
	var warnings bytes.Buffer
	s := newReconcileState(fixtureAs[store.WatcherRun](run), r, db, nil, n, &warnings)
	s.ciClient = *c
	row, stop, err := s.merged()
	require.NoError(t, err)
	require.True(t, stop)
	requireFixture(t, run, row)
	require.Contains(t, warnings.String(), "WARN:")
	fixtures, _ := landingFixture("merge")
	expect(g, args, 0, jsonText(t, fixtures[args[4]]), "")
	done := run.Copy()
	done.Set("status", "done")
	db.EXPECT().MarkDone("o/r", 12, mock.Anything, []string{"pr_watching"}).Return(fixtureAs[store.WatcherRun](done), nil).Once()
	n.EXPECT().Done(fixtureMatch[*store.WatcherRun](run)).Return(true, nil).Once()
	row, _, err = s.merged()
	require.NoError(t, err)
	require.Equal(t, "done", fixtureJSON(row).Get("status"))
}

func TestUnlinkedLandedTipWarning(t *testing.T) {
	f := landingFacts()
	fixtures, _ := landingFixture("squash")
	fixtures["repos/o/r/commits/"+landedTip+"/pulls?per_page=100"] = []any{[]any{}}
	var warnings bytes.Buffer
	facts := fixtureAs[store.MergeObservation](f)
	err := fillLandingFacts(facts, func(endpoint string, pages bool) (any, error) {
		v := fixtures[endpoint]
		if pages {
			return flattenMergePages(v)
		}
		return v, nil
	}, "o/r", &warnings)
	require.NoError(t, err)
	require.Equal(t, []string{landedTip}, facts.LandingSHAs)
	require.Contains(t, warnings.String(), "no longer links")
}

func TestExternalMergeFactsRetry(t *testing.T) {
	run := mergeRun()
	run.Set("has_work_record", true)
	g := NewMockMergeGitHub(t)
	db := NewMockStore(t)
	n := NewMockNotifier(t)
	observer := &MergeClient{GitHub: g}
	db.EXPECT().ListMergeReconciliationRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Twice()
	pull := mergePull()
	pull.Set("merge_commit_sha", landedTip)
	for range 2 {
		expectMergeRead(t, g, "repos/o/r/pulls/45", false, pull)
		expectMergeRead(t, g, "repos/o/r/issues/12/timeline?per_page=100", true, []any{mergeTimeline()})
	}
	g.EXPECT().Run([]string{"api", "--method", "GET", "repos/o/r/commits/" + landedTip}).Return(gh.Result{Code: 1}).Once()
	var warnings bytes.Buffer
	repos := map[string]config.Repository{"o/r": {Enabled: true}}
	completed, err := ReconcileMerges(db, repos, observer, n, &warnings)
	require.NoError(t, err)
	require.Empty(t, completed)
	require.Contains(t, warnings.String(), "WARN:")
	fixtures, _ := landingFixture("merge")
	for endpoint, v := range fixtures {
		expectMergeRead(t, g, endpoint, false, v)
	}
	done := run.Copy()
	done.Set("status", "done")
	db.EXPECT().CompleteObservedMerge(fixtureMatch[*store.WatcherRun](run), 45, fixturePredicate[*store.MergeObservation](func(f *pyjson.Object) bool {
		return pyjson.Equal(f.Get("landing_shas"), []string{landedTip}) && pyjson.Equal(f.Get("merge_method"), "merge")
	})).Return(fixtureAs[store.WatcherRun](done), nil).Once()
	n.EXPECT().Done(fixtureMatch[*store.WatcherRun](run)).Return(true, nil).Once()
	completed, err = ReconcileMerges(db, repos, observer, n, &warnings)
	require.NoError(t, err)
	require.Len(t, completed, 1)
}

// Recovery can acknowledge a pending reset comment after the PR has merged.
// The replacement row must still require merge facts before completion.
func TestPassPendingContractCommentOnMergedPR(t *testing.T) {
	for _, available := range []bool{false, true} {
		name := "missing_facts"
		if available {
			name = "complete_facts"
		}
		t.Run(name, func(t *testing.T) {
			db, fetch, n := NewMockStore(t), NewMockRealityFetcher(t), NewMockNotifier(t)
			run := reconcileRun()
			run.Set("has_work_record", true)
			objectOrEmpty(run.Get("metadata")).Set("pr_review_contract", pyjson.O("comment_pending", true))
			r := reconcileReality()
			r.Merged = true
			r.Closed = true
			if available {
				r.MergeFacts = fixtureAs[store.MergeObservation](landingFacts())
			}
			db.EXPECT().ListPRWatchRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
			fetch.EXPECT().FetchPRReality("o/r", 45, 4).Return(r, nil).Once()
			db.EXPECT().RecordIssueLabelProjectionObservation("o/r", 12, "pr_watching", 45, "feat/12", mock.Anything, mock.Anything).Return(fixtureAs[store.WatcherRun](run), true, nil).Once()
			sent := n.EXPECT().ContractReset(fixtureMatch[*store.WatcherRun](run), contractResetMessage).Return(nil).Once()
			ack := run.Copy()
			md := objectOrEmpty(run.Get("metadata")).Copy()
			md.Set("pr_review_contract", pyjson.O("comment_pending", false))
			ack.Set("metadata", md)
			acknowledged := db.EXPECT().AcknowledgePRReviewContractComment(fixtureMatch[*store.WatcherRun](run)).Return(fixtureAs[store.WatcherRun](ack), nil).Once().NotBefore(sent)
			c, g, _ := client(t)
			want := ack
			if available {
				fixtures, shas := landingFixture("merge")
				expect(g, []string{"gh", "api", "--method", "GET", "repos/o/r/commits/" + landedTip}, 0, jsonText(t, fixtures["repos/o/r/commits/"+landedTip]), "")
				want = ack.Copy()
				want.Set("status", "done")
				written := db.EXPECT().MarkDone("o/r", 12, mock.Anything, []string{"pr_watching"}).Run(func(_ string, _ int, mdTyped *store.WatcherMetadata, _ []string) {
					md := fixtureJSON(mdTyped)
					facts := objectOrEmpty(md.Get("merge_record"))
					require.Equal(t, "merge", facts.Get("merge_method"))
					require.Equal(t, shas, fixtureAs[store.MergeObservation](facts).LandingSHAs)
					require.Equal(t, landedBase, facts.Get("base_sha"))
				}).Return(fixtureAs[store.WatcherRun](want), nil).Once().NotBefore(acknowledged)
				n.EXPECT().Done(fixtureMatch[*store.WatcherRun](ack)).Return(true, nil).Once().NotBefore(written)
			}
			var warnings bytes.Buffer
			rows, err := CheckOnce(PassDependencies{DB: db, Fetch: fetch, Notifier: n, CIClient: *c, Stderr: &warnings})
			require.NoError(t, err)
			require.Equal(t, fixtureRows[store.WatcherRun]([]*pyjson.Object{want}), rows)
			if !available {
				require.Contains(t, warnings.String(), "merge facts unavailable")
			}
		})
	}
}
