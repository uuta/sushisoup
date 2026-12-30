package prwatcher

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/prwatcher/cleanup"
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
					db.EXPECT().MarkDone(fixtureRunID(12), mock.Anything, []string{"pr_watching"}).Run(func(_ string, mdTyped *store.WatcherMetadata, _ []string) {
						md := fixtureJSON(mdTyped)
						facts = objectOrEmpty(md.Get("merge_record"))
					}).Return(fixtureAs[store.WatcherRun](done), nil).Once()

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
	db.EXPECT().MarkDone(fixtureRunID(12), mock.Anything, []string{"pr_watching"}).Return(fixtureAs[store.WatcherRun](done), nil).Once()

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
			db.EXPECT().RecordIssueLabelProjectionObservation(fixtureRunID(12), "pr_watching", 45, "feat/12", mock.Anything, mock.Anything).Return(fixtureAs[store.WatcherRun](run), true, nil).Once()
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
				db.EXPECT().MarkDone(fixtureRunID(12), mock.Anything, []string{"pr_watching"}).Run(func(_ string, mdTyped *store.WatcherMetadata, _ []string) {
					md := fixtureJSON(mdTyped)
					facts := objectOrEmpty(md.Get("merge_record"))
					require.Equal(t, "merge", facts.Get("merge_method"))
					require.Equal(t, shas, fixtureAs[store.MergeObservation](facts).LandingSHAs)
					require.Equal(t, landedBase, facts.Get("base_sha"))
				}).Return(fixtureAs[store.WatcherRun](want), nil).Once().NotBefore(acknowledged)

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

func TestExternalMergeAndCleanupUseOnlyWorkPR(t *testing.T) {
	root := t.TempDir()
	repo := config.Repository{Enabled: true, WorkspaceRoot: root, DefaultBranch: "main", MainCheckoutPath: filepath.Join(root, "main")}
	require.NoError(t, os.Mkdir(repo.MainCheckout(), 0755))
	git := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", repo.MainCheckout()}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	git("init", "-b", "main")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "--allow-empty", "-m", "base")
	tree := filepath.Join(root, ".worktrees", "run-external")
	git("worktree", "add", "-b", "feat/run-external", tree)
	head := git("rev-parse", "HEAD")
	id := fixtureRunID(12)
	run := mergeRun()
	run.Set("status", "blocked")
	run.Set("source_repository", "upstream/tool")
	run.Set("has_work_record", true)
	run.Set("worktree_basename", "run-external")
	run.Set("branch_name", "feat/run-external")
	pr := mergePull()
	pr.Set("url", "https://api.github.com/repos/O/R/pulls/45")
	pr.Set("merge_commit_sha", landedTip)
	objectOrEmpty(pr.Get("head")).Set("sha", head)
	objectOrEmpty(pr.Get("head")).Set("ref", "feat/run-external")
	for _, key := range []string{"head", "base"} {
		objectOrEmpty(pr.Get(key)).Set("repo", pyjson.O("full_name", "O/R"))
	}
	commit := pyjson.O("sha", landedTip, "parents", []any{pyjson.O("sha", landedBase), pyjson.O("sha", head)})
	g := NewMockMergeGitHub(t)
	for range 2 {
		expectMergeRead(t, g, "repos/o/r/pulls/45", false, pr)
		expectMergeRead(t, g, "repos/o/r/commits/"+landedTip, false, commit)
	}
	observer := &MergeClient{GitHub: g}
	repos := map[string]config.Repository{"o/r": repo}
	row := fixtureAs[store.WatcherRun](run)
	done := *row
	done.Status = "done"
	done.Metadata.WorkspaceClose = &store.WorkspaceClose{State: "closed"}
	db := NewMockStore(t)
	db.EXPECT().ListMergeReconciliationRuns().Return([]*store.WatcherRun{row}, nil).Once()
	db.EXPECT().CompleteObservedMerge(row, 45, mock.MatchedBy(func(facts *store.MergeObservation) bool {
		return facts.Outcome == "merged" && facts.HeadSHA == head && facts.BaseBranch == "main"
	})).Return(&done, nil).Once()
	rows, err := ReconcileMerges(db, repos, observer, nil, &bytes.Buffer{})
	require.NoError(t, err)
	require.Equal(t, []*store.WatcherRun{&done}, rows)
	require.Equal(t, id, done.RunID)
	clean := NewMockCleanupStore(t)
	clean.EXPECT().ListWorktreeCleanupRuns().Return(rows, nil).Once()
	clean.EXPECT().CleanupFinishedWorktree(&done, mock.Anything).RunAndReturn(func(current *store.WatcherRun, prepare func(*store.WatcherRun) (store.WorktreeCleanup, func() store.WorktreeCleanup)) error {
		_, action := prepare(current)
		require.NotNil(t, action)
		actual := action()
		require.Equal(t, "removed", actual.Outcome, actual.Reason)
		return nil
	}).Once()
	cleanup.SweepFinishedWorktrees(t.Context(), clean, repos, observer, &bytes.Buffer{}, nil)
	require.NoDirExists(t, tree)
	require.Len(t, g.Calls, 4, "both observations must use only the work PR and its landing commit")
}
