package prwatcher

import (
	"bytes"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/config"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/store"
)

// check_once: observation starts before fetch, and a losing CAS makes no decisions.
func TestPassObservedAt(t *testing.T) {
	db, fetch := NewMockStore(t), NewMockRealityFetcher(t)
	run := reconcileRun()
	db.EXPECT().ListPRWatchRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
	now := time.Date(2026, 9, 10, 12, 0, 0, 123000000, time.UTC)
	earlier := store.PythonTimestamp(now)
	fetch.EXPECT().FetchPRReality("o/r", 45, 4).Run(func(string, int, int) { now = now.Add(time.Hour) }).Return(reconcileReality(), nil).Once()
	db.EXPECT().RecordIssueLabelProjectionObservation(fixtureRunID(12), "pr_watching", 45, "feat/12", earlier, fixturePredicate[store.IssueLabelProjection](func(o *pyjson.Object) bool { return o.Get("observed_at") == earlier && o.Get("head_sha") == "abc" })).Return(fixtureAs[store.WatcherRun](run), false, nil).Once()
	rows, e := CheckOnce(PassDependencies{DB: db, Fetch: fetch, Now: func() time.Time { return now }, Stderr: &bytes.Buffer{}})
	require.NoError(t, e)
	require.Empty(t, rows)
}

// attention_from_pr_reality: independent conditions and unknown review truth.
func TestAttention(t *testing.T) {
	r := reconcileReality()
	require.True(t, pyjson.Equal(fixtureJSON(Attention(r)), pyjson.O("attention:ci-failed", false, "attention:conflict", false, "attention:review", false)))
	r.Mergeable = "CONFLICTING"
	r.RequiredChecks = []RequiredCheck{{Bucket: "fail"}}
	r.ReviewThreadsError = "unavailable"
	require.True(t, pyjson.Equal(fixtureJSON(Attention(r)), pyjson.O("attention:ci-failed", true, "attention:conflict", true, "attention:review", nil)))
	r.MustFixReviewComments = true
	require.Equal(t, true, fixtureJSON(Attention(r)).Get("attention:review"))
	for _, kind := range []string{"absent", "merged", "closed"} {
		t.Run(kind, func(t *testing.T) {
			s := r
			switch kind {
			case "absent":
				s.Exists = false
			case "merged":
				s.Merged = true
			case "closed":
				s.Closed = true
			}
			require.True(t, pyjson.Equal(fixtureJSON(Attention(s)), pyjson.O("attention:ci-failed", false, "attention:conflict", false, "attention:review", false)))
		})
	}
}

// check_once: RuntimeError families defer; other exceptions abort.
func TestPassFetchErrors(t *testing.T) {
	for _, class := range []string{"RuntimeError", "AgentRunNotFound", "ServerAbsent", "UnicodeDecodeError", "KeyError"} {
		t.Run(class, func(t *testing.T) {
			db, f := NewMockStore(t), NewMockRealityFetcher(t)
			db.EXPECT().ListPRWatchRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{reconcileRun()}), nil).Once()
			e := reviewprotocol.NewError(reviewprotocol.Class(class), "fetch failed")
			f.EXPECT().FetchPRReality("o/r", 45, 4).Return(PRReality{}, e).Once()
			var logs bytes.Buffer
			rows, err := CheckOnce(PassDependencies{DB: db, Fetch: f, Stderr: &logs})
			require.Empty(t, rows)
			if runtimeFamily(e) {
				require.NoError(t, err)
				require.Equal(t, "WARN: deferring PR watch for o/r#12: fetch failed\n", logs.String())
			} else {
				require.Same(t, e, err)
				require.Empty(t, logs.String())
			}
		})
	}
}

// check_once: persistence errors always defer, including exceptions and panic.
func TestPassObservationFailure(t *testing.T) {
	for _, kind := range []string{"error", "panic"} {
		t.Run(kind, func(t *testing.T) {
			db, f := NewMockStore(t), NewMockRealityFetcher(t)
			run := reconcileRun()
			db.EXPECT().ListPRWatchRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
			f.EXPECT().FetchPRReality("o/r", 45, 4).Return(reconcileReality(), nil).Once()
			call := db.EXPECT().RecordIssueLabelProjectionObservation(fixtureRunID(12), "pr_watching", 45, "feat/12", mock.Anything, mock.Anything)
			class := "OperationalError"
			if kind == "panic" {
				class = "RuntimeError"
				call.Run(func(string, string, int, string, string, store.IssueLabelProjection) { panic("write failed") }).Return(nil, false, nil)
			} else {
				call.Return(nil, false, reviewprotocol.NewError(reviewprotocol.Class(class), "write failed"))
			}
			var logs bytes.Buffer
			rows, e := CheckOnce(PassDependencies{DB: db, Fetch: f, Stderr: &logs})
			require.NoError(t, e)
			require.Empty(t, rows)
			require.Equal(t, "WARN: deferring PR watch for o/r#12: could not persist verified label conditions ("+class+": write failed)\n", logs.String())
		})
	}
}

// check_once: use the winning row, reconcile unrelated reality without observation,
// and block absent or unregistered PRs via the same notifier seams.
func TestPassStructural(t *testing.T) {
	for _, name := range []string{"applied", "absent", "wrong_number", "wrong_branch", "no_pr"} {
		t.Run(name, func(t *testing.T) {
			db, f, n := NewMockStore(t), NewMockRealityFetcher(t), NewMockNotifier(t)
			run := reconcileRun()
			r := reconcileReality()
			r.Closed = true
			winner := run.Copy()
			winner.Set("status", "pr_open")
			source := "pr_watching"
			reason := "PR #45 is closed without being merged"
			switch name {
			case "absent":
				r.Exists = false
				reason = "PR #45 does not exist on GitHub"
			case "wrong_number":
				r.PRNumber = "99"
				reason = "GitHub returned PR #99; expected #45"
			case "wrong_branch":
				r.HeadBranch = "feat/other"
				reason = "PR #45 head branch 'feat/other' does not match 'feat/12'"
			case "no_pr":
				run.Set("pr_number", nil)
				reason = "PR watcher cannot verify a run without pr_number"
			}
			db.EXPECT().ListPRWatchRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
			if name != "no_pr" {
				f.EXPECT().FetchPRReality("o/r", 45, 4).Return(r, nil).Once()
			}
			var write *mock.Call
			if name == "applied" || name == "absent" {
				write = db.EXPECT().RecordIssueLabelProjectionObservation(fixtureRunID(12), "pr_watching", 45, "feat/12", mock.Anything, mock.Anything).Return(fixtureAs[store.WatcherRun](winner), true, nil).Once()
				source = "pr_open"
			}
			blocked := winner.Copy()
			blocked.Set("status", "blocked")
			transition := db.EXPECT().MarkBlocked(fixtureRunID(12), reason, mock.Anything, []string{source}).Return(fixtureAs[store.WatcherRun](blocked), nil).Once()
			if write != nil {
				transition.NotBefore(write)
			}
			n.EXPECT().Comment(fixtureMatch[*store.WatcherRun](blocked), reason).Return(nil).Once().NotBefore(transition)
			n.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](blocked), true).Return(nil).Once().NotBefore(transition)
			rows, e := CheckOnce(PassDependencies{DB: db, Fetch: f, Notifier: n, Stderr: &bytes.Buffer{}})
			require.NoError(t, e)
			require.Equal(t, fixtureRows[store.WatcherRun]([]*pyjson.Object{blocked}), rows)
		})
	}
}

func TestAttentionInline(t *testing.T) {
	r := reconcileReality()
	r.ReviewComments = []ReviewComment{{Source: "inline", CommentID: "7"}}
	require.Equal(t, true, fixtureJSON(Attention(r)).Get("attention:review"))
	r.ReviewThreads = []ReviewThread{{IsResolved: true, CommentIDs: []*big.Int{big.NewInt(7)}}}
	require.Equal(t, false, fixtureJSON(Attention(r)).Get("attention:review"))
	r.ReviewThreads[0].IsResolved = false
	require.Equal(t, true, fixtureJSON(Attention(r)).Get("attention:review"))
}

// check_once: reviewer gate, limits and addressed verifier survive into reconcile.
func TestPassPoliciesAndVerifier(t *testing.T) {
	db, f, n, v := NewMockStore(t), NewMockRealityFetcher(t), NewMockNotifier(t), NewMockCommitVerifier(t)
	run := reconcileRun()
	run.Set("pr_review_fix_rounds", 0)
	run.Set("ci_fix_attempts", 0)
	run.Set("ci_retry_attempts", 0)
	r := reconcileReality()
	r.CIGreen = true
	r.Mergeable = "MERGEABLE"
	row := reviewRow(777, "valid_must_fix", "addressed")
	row.Set("source", "top_level")
	row.Set("addressed_by_commit_sha", "sha")
	row.Set("original_created_at", "2026-01-01T00:00:00Z")
	db.EXPECT().ListPRWatchRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
	f.EXPECT().FetchPRReality("o/r", 45, 7).Return(r, nil).Once()
	observation := db.EXPECT().RecordIssueLabelProjectionObservation(fixtureRunID(12), "pr_watching", 45, "feat/12", mock.Anything, mock.Anything).Return(fixtureAs[store.WatcherRun](run), true, nil).Once()
	db.EXPECT().MarkRequiredCheckFailuresObsolete(fixtureRunID(12), 45, "abc").Return(nil, nil).Once().NotBefore(observation)
	db.EXPECT().PruneCIRetryValidationUnavailable(fixtureRunID(12), mock.Anything).Return(store.CIRetryMutation{Run: fixtureAs[store.WatcherRun](run), Applied: true}, nil).Once()
	db.EXPECT().ListReviewComments(fixtureRunID(12)).Return(fixtureRows[store.ReviewComment]([]*pyjson.Object{row}), nil).Times(2)
	v.EXPECT().VerifyAddressedCommit("o/r", 45, "sha", "2026-01-01T00:00:00Z", "").Return("full", nil).Once()
	result := run.Copy()
	result.Set("status", "pr_watching")
	db.EXPECT().UpdatePRFields(fixtureRunID(12), mock.MatchedBy(func(fields store.PRFields) bool { return fields.Status != nil && *fields.Status == "pr_watching" })).Return(fixtureAs[store.WatcherRun](result), nil).Once()
	rows, e := CheckOnce(PassDependencies{DB: db, Fetch: f, Notifier: n, Verifier: v, Repositories: map[string]config.Repository{"o/r": {RequiredReviewers: []string{"review-bot"}, ReviewImportanceThreshold: 7, CIFixMaxAttempts: 0, CIRetryMaxAttempts: 0}}, Stderr: &bytes.Buffer{}})
	require.NoError(t, e)
	require.Equal(t, fixtureRows[store.WatcherRun]([]*pyjson.Object{result}), rows)
}

// check_once: both handoffs flow through the observed winning row and receipts.
func TestPassHandoffs(t *testing.T) {
	for _, kind := range []string{"conflict", "review_validation"} {
		t.Run(kind, func(t *testing.T) {
			db, f, h := NewMockStore(t), NewMockRealityFetcher(t), NewMockHandoffs(t)
			run := reconcileRun()
			run.Set("pr_review_fix_rounds", 0)
			r := reconcileReality()
			r.Mergeable = "MERGEABLE"
			r.CIGreen = true
			if kind == "conflict" {
				r.Mergeable = "CONFLICTING"
				r.BaseBranch = "main"
				db.EXPECT().ForeignCommitCheck(fixtureRunID(12), 45, "abc", "main").Return(fixtureAs[store.ForeignCommitObservation](cleanBaseCheck()), "", nil).Once()
			}
			db.EXPECT().ListPRWatchRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()

			if kind == "review_validation" {
				c := ReviewComment{CommentID: "777", Source: "inline", Body: "review this"}
				r.ReviewComments = []ReviewComment{c}
			}
			f.EXPECT().FetchPRReality("o/r", 45, 4).Return(r, nil).Once()
			obs := db.EXPECT().RecordIssueLabelProjectionObservation(fixtureRunID(12), "pr_watching", 45, "feat/12", mock.Anything, fixturePredicate[store.IssueLabelProjection](func(o *pyjson.Object) bool {
				return pyjson.Equal(o.Get("attention"), fixtureJSON(Attention(r))) && o.Get("head_sha") == r.HeadSHA
			})).Return(fixtureAs[store.WatcherRun](run), true, nil).Once()
			db.EXPECT().MarkRequiredCheckFailuresObsolete(fixtureRunID(12), 45, "abc").Return(nil, nil).Once().NotBefore(obs)
			db.EXPECT().PruneCIRetryValidationUnavailable(fixtureRunID(12), mock.Anything).Return(store.CIRetryMutation{Run: fixtureAs[store.WatcherRun](run), Applied: true}, nil).Once()
			keys := []string{}
			if kind == "review_validation" {
				c := r.ReviewComments[0]
				key, _ := c.StableKey()
				keys = []string{key}
				row := endComment(t, c, "needs_pm_validation", "unresolved")
				db.EXPECT().ListReviewComments(fixtureRunID(12)).Return(nil, nil).Once()
				db.EXPECT().UpsertReviewComment(fixtureRunID(12), mock.Anything).Return(fixtureAs[store.ReviewComment](row), nil).Once()
				db.EXPECT().ListReviewComments(fixtureRunID(12)).Return(fixtureRows[store.ReviewComment]([]*pyjson.Object{row}), nil).Once()
				db.EXPECT().MarkReviewCommentHandedOff(fixtureRunID(12), key).Return(fixtureAs[store.ReviewComment](row), nil).Once()
			}
			fixing := run.Copy()
			fixing.Set("status", "fixing")
			claim := db.EXPECT().MarkPRWatcherFixing(fixtureRunID(12), mock.Anything, mock.Anything).Return(fixtureAs[store.WatcherRun](fixing), nil).Once()
			if kind == "conflict" {
				h.EXPECT().Conflict(fixtureMatch[*store.WatcherRun](fixing), r).Return(fixtureDelivery(pyjson.O()), nil).Once().NotBefore(claim)
			} else {
				h.EXPECT().ReviewValidation(fixtureMatch[*store.WatcherRun](fixing), r, keys).Return(fixtureDelivery(pyjson.O()), nil).Once().NotBefore(claim)
			}
			db.EXPECT().UpdatePRFields(fixtureRunID(12), mock.MatchedBy(func(v store.PRFields) bool {
				return pyjson.Equal(objectOrEmpty(fixtureJSON(v.Metadata).Get(deliveryKey)).Get("state"), "delivered")
			})).Return(fixtureAs[store.WatcherRun](fixing), nil).Once()
			rows, e := CheckOnce(PassDependencies{DB: db, Fetch: f, Handoffs: h, Stderr: &bytes.Buffer{}})
			require.NoError(t, e)
			require.Equal(t, fixtureRows[store.WatcherRun]([]*pyjson.Object{fixing}), rows)
		})
	}
}

// check_once: repository allowances reach the fenced store spend, including
// defaults for an unconfigured repository. Stop at that consumer boundary.
func TestPassCILimits(t *testing.T) {
	for _, configured := range []bool{false, true} {
		for _, kind := range []string{"fix", "retry"} {
			t.Run(fmt.Sprintf("%t/%s", configured, kind), func(t *testing.T) {
				db, f, v := NewMockStore(t), NewMockRealityFetcher(t), NewMockCIRetryValidator(t)
				run := reconcileRun()
				r := reconcileReality()
				c := RequiredCheck{Name: "test", URL: "https://github.com/o/r/actions/runs/10/job/20", State: "FAILURE", Bucket: "fail"}
				r.RequiredChecks = []RequiredCheck{c}
				key := c.FailureKey(r.HeadSHA)
				class := "valid_must_fix"
				if kind == "retry" {
					class = "retryable_external"
				}
				record := pyjson.O("failure_key", key, "classification", class, "resolution_status", "open", "head_sha", "abc", "pr_number", 45, "attempt_count", 0)
				db.EXPECT().ListPRWatchRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
				f.EXPECT().FetchPRReality("o/r", 45, 4).Return(r, nil).Once()
				db.EXPECT().RecordIssueLabelProjectionObservation(fixtureRunID(12), "pr_watching", 45, "feat/12", mock.Anything, mock.Anything).Return(fixtureAs[store.WatcherRun](run), true, nil).Once()
				db.EXPECT().MarkRequiredCheckFailuresObsolete(fixtureRunID(12), 45, "abc").Return(nil, nil).Once()
				db.EXPECT().PruneCIRetryValidationUnavailable(fixtureRunID(12), mock.Anything).Return(store.CIRetryMutation{Run: fixtureAs[store.WatcherRun](run), Applied: true}, nil).Once()
				db.EXPECT().UpsertRequiredCheckFailure(fixtureRunID(12), mock.Anything).Return(fixtureAs[store.CIFailure](record), nil).Once()
				db.EXPECT().ReadCIFailures(fixtureRunID(12)).Return(fixtureRows[store.CIFailure]([]*pyjson.Object{record}), nil).Once()
				limit := 2
				if kind == "retry" {
					limit = 1
					o := &ActionsJobObservation{State: AssociatedComplete}
					v.EXPECT().ValidateCIRetry(fixtureMatch[*store.WatcherRun](run), r, c).Return(o, nil).Once()
				}
				repos := map[string]config.Repository{}
				if configured {
					limit = 0
					repos["o/r"] = config.Repository{ReviewImportanceThreshold: 4, CIFixMaxAttempts: 0, CIRetryMaxAttempts: 0}
				}
				stop := reviewprotocol.NewError(reviewprotocol.ClassOperationalError, "spend boundary")
				db.EXPECT().BeginCIRemediation(fixtureRunID(12), []string{key}, kind, limit).Return(nil, stop).Once()
				_, e := CheckOnce(PassDependencies{DB: db, Fetch: f, CIRetry: v, Repositories: repos, Stderr: &bytes.Buffer{}})
				require.Same(t, stop, e)
			})
		}
	}
}

// check_once: a merged PR completes without touching any terminal.
func TestPassDoneCleanup(t *testing.T) {
	db, f, n := NewMockStore(t), NewMockRealityFetcher(t), NewMockNotifier(t)
	run := reconcileRun()
	r := reconcileReality()
	r.Merged = true
	r.Closed = true
	db.EXPECT().ListPRWatchRuns().Return(fixtureRows[store.WatcherRun]([]*pyjson.Object{run}), nil).Once()
	f.EXPECT().FetchPRReality("o/r", 45, 4).Return(r, nil).Once()
	obs := db.EXPECT().RecordIssueLabelProjectionObservation(fixtureRunID(12), "pr_watching", 45, "feat/12", mock.Anything, mock.Anything).Return(fixtureAs[store.WatcherRun](run), true, nil).Once()
	done := run.Copy()
	done.Set("status", "done")
	db.EXPECT().MarkDone(fixtureRunID(12), mock.Anything, []string{"pr_watching"}).Return(fixtureAs[store.WatcherRun](done), nil).Once().NotBefore(obs)

	rows, e := CheckOnce(PassDependencies{DB: db, Fetch: f, Notifier: n, Stderr: &bytes.Buffer{}})
	require.NoError(t, e)
	require.Equal(t, fixtureRows[store.WatcherRun]([]*pyjson.Object{done}), rows)
}

func TestCheckOncePreservesQueuedRunFirstClaim(t *testing.T) {
	db, fetch, notifier := NewMockStore(t), NewMockRealityFetcher(t), NewMockNotifier(t)
	ci, github, _ := client(t)
	listed := fixtureAs[store.WatcherRun](reconcileRun())
	listed.CreatedAt = "2026-11-15T07:00:00Z"
	listed.ParentBranch = "release"
	projected := *listed
	listed.FirstClaimAt = claimedAt
	contract := projected
	contract.Metadata.ReviewContract = &store.PRReviewContract{CommentPending: true}
	acknowledged := projected
	reality := reconcileReality()
	reality.HeadSHA, reality.BaseBranch = "abcdef1234567", "release"
	db.EXPECT().ListPRWatchRuns().Return([]*store.WatcherRun{listed}, nil).Once()
	fetch.EXPECT().FetchPRReality("o/r", 45, 4).Return(reality, nil).Once()
	projection := db.EXPECT().RecordIssueLabelProjectionObservation(fixtureRunID(12), "pr_watching", 45, "feat/12", mock.Anything, mock.Anything).
		Return(&projected, true, nil).Once()
	edited := "2026-11-15T10:00:00Z"
	reset := db.EXPECT().ResetPRReviewContract(&projected, "updated contract", edited).Return(&contract, nil).Once().NotBefore(projection)
	notifier.EXPECT().ContractReset(&contract, contractResetMessage).Return(nil).Once().NotBefore(reset)
	ack := db.EXPECT().AcknowledgePRReviewContractComment(&contract).Return(&acknowledged, nil).Once()
	db.EXPECT().ForeignCommitCheck(fixtureRunID(12), 45, reality.HeadSHA, "release").Return(nil, "", nil).Once().NotBefore(ack)
	expectPRCommits(t, github, "release",
		prCommit("during-queue", "2026-11-15T08:30:00Z", 1),
		prCommit("after-claim", "2026-11-15T09:30:00Z", 1))
	observation := &store.ForeignCommitObservation{
		PRNumber: 45, HeadSHA: reality.HeadSHA, BaseBranch: "release", ParentBranch: "release",
		RunCreatedAt: "2026-11-15T09:00:00+00:00", PRCommitCount: 2,
		ForeignCommitCount: 1, ForeignCommitSHAs: []string{"during-queue"},
	}
	record := db.EXPECT().RecordRunNotification(fixtureRunID(12), store.RunEventForeignCommitCheck, observation).Return(true, nil).Once()
	reason := foreignCommitsReason(observation, fixtureRunID(12))
	blocked := projected
	blocked.Status = "blocked"
	block := db.EXPECT().MarkBlocked(fixtureRunID(12), reason, mock.Anything, []string{"pr_watching"}).Return(&blocked, nil).Once().NotBefore(record)
	notifier.EXPECT().Comment(&blocked, reason).Return(nil).Once().NotBefore(block)
	notifier.EXPECT().Blocked(&blocked, true).Return(nil).Once().NotBefore(block)
	rows, err := CheckOnce(PassDependencies{
		DB: db, Fetch: fetch, Notifier: notifier, CIClient: *ci, Stderr: &bytes.Buffer{},
		FetchIssueContract: func(string, int) (string, string, error) { return "updated contract", edited, nil },
	})
	require.NoError(t, err)
	require.Equal(t, []*store.WatcherRun{&blocked}, rows)
}

func TestExternalChecksObservation(t *testing.T) {
	for _, scenario := range []string{"starting", "late", "absent", "unverified"} {
		t.Run(scenario, func(t *testing.T) {
			run := reconcileRun()
			run.Set("source_repository", "upstream/tool")
			db, fetch := NewMockStore(t), NewMockRealityFetcher(t)
			client, g, _ := client(t)
			row := fixtureAs[store.WatcherRun](run)
			now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
			r := reconcileReality()
			r.CreatedAt = now.Add(-14 * time.Minute).Format(time.RFC3339)
			r.RequiredChecks = nil
			r.CIGreen = false
			r.BaseBranch = "main"
			r.Mergeable = "MERGEABLE"
			first, second := "no required checks reported on the 'feat/12' branch", "no checks reported on the 'feat/12' branch"
			code, raw := 1, ""
			var currentRollup any
			switch scenario {
			case "late":
				code, raw, second, currentRollup = 0, rawCheck("pass"), "", rollup()
			case "unverified":
				first, second = "temporary network error", "temporary network error"
			}
			if scenario != "starting" {
				now = now.Add(2 * time.Minute)
			}
			expect(g, checkArgs(true), 1, "", first)
			expect(g, checkArgs(false), code, raw, second)
			checks, verified, err := client.fetchRequiredChecks("o/r", 45, currentRollup, r.HeadSHA)
			require.NoError(t, err)
			r.RequiredChecks, r.ChecksReadFailed, r.CIGreen = checks, !verified, len(checks) > 0
			db.EXPECT().ListPRWatchRuns().Return([]*store.WatcherRun{row}, nil).Once()
			fetch.EXPECT().FetchPRReality("o/r", 45, 4).Return(r, nil).Once()
			n := &LiveNotifier{Notifications: runnotify.Notifier{Get: func(string) string { return "" }, GH: func(args []string) gh.Result {
				t.Fatalf("unexpected issue call %q", args)
				return gh.Result{}
			}}}
			switch scenario {
			case "absent":
				blocked := *row
				blocked.Status = "blocked"
				db.EXPECT().MarkBlocked(row.RunID, mock.MatchedBy(func(reason string) bool {
					return strings.Contains(reason, "No CI checks reported within 15 minutes")
				}), (*store.WatcherMetadata)(nil), []string{"pr_watching"}).Return(&blocked, nil).Once()
			case "late", "starting":
				db.EXPECT().ForeignCommitCheck(row.RunID, 45, "abc", "main").Return(fixtureAs[store.ForeignCommitObservation](cleanBaseCheck()), "", nil).Once()
				db.EXPECT().MarkRequiredCheckFailuresObsolete(row.RunID, 45, "abc").Return(nil, nil).Once()
				db.EXPECT().PruneCIRetryValidationUnavailable(row.RunID, mock.Anything).Return(store.CIRetryMutation{Run: row, Applied: true}, nil).Once()
				db.EXPECT().ListReviewComments(row.RunID).Return(nil, nil).Times(2)
				to := "pr_watching"
				if scenario == "late" {
					to = "ready_to_merge"
				}
				updated := *row
				updated.Status = to
				db.EXPECT().UpdatePRFields(row.RunID, mock.MatchedBy(func(fields store.PRFields) bool {
					return fields.Status != nil && *fields.Status == to
				})).Return(&updated, nil).Once()
			}
			results, err := CheckOnce(PassDependencies{DB: db, Fetch: fetch, Notifier: n, Now: func() time.Time { return now }, Stderr: &bytes.Buffer{}})
			require.NoError(t, err)
			if scenario == "unverified" {
				require.Empty(t, results, "do not reconcile or prune retry evidence on a failed checks read")
			} else {
				require.Len(t, results, 1)
			}
			require.Len(t, g.Calls, 2)
		})
	}
}
