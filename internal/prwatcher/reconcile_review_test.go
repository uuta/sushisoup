package prwatcher

import (
	"bytes"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func reviewRow(id int64, verdict, status string) *pyjson.Object {
	return pyjson.O("pr_number", 45, "github_comment_id", big.NewInt(id), "comment_key", "key-"+big.NewInt(id).String(), "source", "inline_review", "watcher_verdict", verdict, "initial_watcher_verdict", verdict, "resolution_status", status)
}
func reviewFixture(t *testing.T, before, after []*pyjson.Object) *ciTest {
	f := newCITest(t)
	f.s.reality.RequiredChecks = nil
	f.db.EXPECT().ListReviewComments(fixtureRunID(12)).Return(fixtureRows[store.ReviewComment](before), nil).Once()
	f.db.EXPECT().ListReviewComments(fixtureRunID(12)).Return(fixtureRows[store.ReviewComment](after), nil).Once()
	return f
}
func reviewPass(t *testing.T, f *ciTest, stop bool) {
	t.Helper()
	for _, step := range []func() (*store.WatcherRun, bool, error){f.s.reviewRefresh, f.s.reviewReconcile, f.s.threadHold, f.s.rejected} {
		_, halted, e := step()
		require.NoError(t, e)
		if halted {
			require.True(t, stop)
			return
		}
	}
	require.False(t, stop)
}
func TestReviewRefresh(t *testing.T) {
	for _, tc := range []struct {
		name              string
		resolved, missing bool
		verdict, want     string
	}{
		{"must_fix", false, false, "valid_must_fix", "valid_must_fix"},
		{"default", false, false, "", "needs_pm_validation"},
		{"resolved", true, false, "valid_must_fix", "invalid"},
		{"missing_thread", false, true, "valid_must_fix", "valid_must_fix"},
		{"unknown_verdict", false, false, "unknown", "needs_pm_validation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := ReviewComment{CommentID: "777", Source: "inline", Body: "must fix", Path: "a.go", Line: 7, CommitSHA: "sha", CreatedAt: "2026-01-01T00:00:00Z"}
			row := reviewRow(777, tc.want, "unresolved")
			f := reviewFixture(t, nil, []*pyjson.Object{row})
			f.s.reality.ReviewComments = []ReviewComment{c}
			if !tc.missing {
				f.s.reality.ReviewThreads = []ReviewThread{{CommentIDs: []*big.Int{big.NewInt(777)}, IsResolved: tc.resolved}}
			}
			v := NewMockCommentValidator(t)
			f.s.commentValidator = v
			if !tc.resolved && tc.verdict != "" {
				v.EXPECT().ValidateComment(c).Return(tc.verdict, nil).Once()
			} else if !tc.resolved {
				f.s.commentValidator = nil
			}
			f.db.EXPECT().UpsertReviewComment(fixtureRunID(12), mock.Anything).Run(func(_ string, v store.ReviewCommentFields) {
				require.Equal(t, store.ReviewCommentFields{GithubCommentID: big.NewInt(777), BodyHash: firstRunes(c.BodyHash(), 12), PRNumber: 45, Source: "inline_review", WatcherVerdict: tc.want, OriginalBody: &c.Body, OriginalPath: pointer("a.go"), OriginalLine: pointer(7), OriginalCommitSHA: pointer("sha"), OriginalCreatedAt: &c.CreatedAt}, v)
			}).Return(fixtureAs[store.ReviewComment](row), nil).Once()
			reviewPass(t, f, false)
			if tc.want == "valid_must_fix" {
				require.Equal(t, fixtureRows[store.ReviewComment]([]*pyjson.Object{row}), f.s.gateMustFix)
			}
		})
	}
}
func TestReviewThreadHold(t *testing.T) {
	for _, kind := range []string{"fresh", "durable_must_fix", "empty_fetch", "validation", "legacy", "pm_confirmed", "rejected", "nonblocking", "no_inline"} {
		t.Run(kind, func(t *testing.T) {
			row := reviewRow(777, "valid_must_fix", "unresolved")
			var rows []*pyjson.Object
			f := newCITest(t)
			f.s.reality.ReviewThreadsError = "502 Bad Gateway"
			hold := true
			switch kind {
			case "fresh":
				f.s.reality.ReviewComments = []ReviewComment{{CommentID: "777", Source: "inline", Body: "finding"}}
			case "durable_must_fix":
				rows = []*pyjson.Object{row}
				f.s.reality.ReviewComments = []ReviewComment{{CommentID: "777", Source: "inline"}}
			case "empty_fetch":
				rows = []*pyjson.Object{row}
			case "validation":
				row.Set("watcher_verdict", "needs_pm_validation")
				rows = []*pyjson.Object{row}
			case "legacy":
				row.Set("watcher_verdict", "invalid")
				row.Set("initial_watcher_verdict", "needs_pm_validation")
				row.Set("superseded_pm_decision", "invalid")
				rows = []*pyjson.Object{row}
			case "pm_confirmed":
				row.Set("watcher_verdict", "needs_pm_validation")
				row.Set("initial_watcher_verdict", "needs_pm_validation")
				row.Set("pm_decision", "valid_must_fix")
				rows = []*pyjson.Object{row}

			case "rejected":
				row.Set("resolution_status", "rejected")
				rows = []*pyjson.Object{row}
			case "nonblocking":
				row.Set("watcher_verdict", "valid_optional")
				rows = []*pyjson.Object{row}
				hold = false
			case "no_inline":
				hold = false
			}
			f.db.EXPECT().ListReviewComments(fixtureRunID(12)).Return(fixtureRows[store.ReviewComment](rows), nil).Twice()
			f.s.commentValidator = NewMockCommentValidator(t)
			if hold {
				f.transition("pr_watching", func(md *pyjson.Object) {
					h := objectOrEmpty(objectOrEmpty(objectOrEmpty(md.Get("pr_watcher")).Get("review_comments")).Get("thread_state_unavailable"))
					require.Equal(t, "502 Bad Gateway", h.Get("reason"))
				})
			}
			reviewPass(t, f, hold)
			if hold {
				require.Contains(t, f.s.stderr.(*bytes.Buffer).String(), "not advancing: review-thread state is unavailable for inline comment(s)")
			}
		})
	}
}

// TestAddressedReconciliation asserts reconcile_addressed_rows diagnostics.
func TestAddressedReconciliation(t *testing.T) {
	for _, tc := range []struct{ name, source, thread, errClass, div, unver string }{
		{name: "unresolved", thread: "open", div: "GitHub reports this review thread as still unresolved (isResolved=false, isOutdated=true), but the PM recorded it as addressed"},
		{name: "missing", div: "no GitHub review thread contains inline comment 777, so its 'addressed' resolution cannot be corroborated"},
		{name: "verified", thread: "resolved"},
		{name: "value_error", thread: "resolved", errClass: "ValueError", div: "bad commit"},
		{name: "unicode_error", thread: "resolved", errClass: "UnicodeDecodeError", div: "bad commit"},
		{name: "runtime_error", thread: "resolved", errClass: "RuntimeError", unver: "fix commit could not be re-checked on GitHub: bad commit"},
		{name: "thread_error", thread: "error", unver: "GitHub review-thread state is unavailable: 502"},
		{name: "top_level", source: "top_level"},
		{name: "review_body", source: "review_body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := reviewRow(777, "valid_must_fix", "addressed")
			if tc.source != "" {
				row.Set("source", tc.source)
			}
			row.Set("addressed_by_commit_sha", "abc")
			row.Set("original_created_at", "date")
			row.Set("original_path", "a.go")
			f := reviewFixture(t, nil, []*pyjson.Object{row})
			if tc.thread == "open" || tc.thread == "resolved" {
				f.s.reality.ReviewThreads = []ReviewThread{{CommentIDs: []*big.Int{big.NewInt(777)}, IsResolved: tc.thread == "resolved", IsOutdated: true}}
			}
			if tc.thread == "error" {
				f.s.reality.ReviewThreadsError = "502"
			}
			v := NewMockCommitVerifier(t)
			f.s.addressedVerifier = v
			if tc.thread == "resolved" || tc.source != "" {
				var e error
				if tc.errClass != "" {
					e = reviewprotocol.NewError(reviewprotocol.Class(tc.errClass), "bad commit")
				}
				v.EXPECT().VerifyAddressedCommit("o/r", 45, "abc", "date", "a.go").Return("sha", e).Once()
			}
			reviewPass(t, f, false) // Part 13 owns addressed hold/fix/block/ready decisions.
			if tc.div != "" {
				require.Equal(t, []reviewDiscrepancy{{fixtureAs[store.ReviewComment](row), tc.div}}, f.s.divergent)
				require.Equal(t, fixtureRows[store.ReviewComment]([]*pyjson.Object{row}), f.s.gateMustFix)
				md := objectOrEmpty(objectOrEmpty(fixtureJSON(f.s.metadata).Get("pr_watcher")).Get("review_comments"))
				require.True(t, pyjson.Equal([]any{pyjson.O("comment_key", "key-777", "reason", tc.div)}, md.Get("addressed_divergent")))
			} else {
				require.Empty(t, f.s.divergent)
			}
			if tc.unver != "" {
				require.Equal(t, []reviewDiscrepancy{{fixtureAs[store.ReviewComment](row), tc.unver}}, f.s.unverifiable)
				md := objectOrEmpty(objectOrEmpty(fixtureJSON(f.s.metadata).Get("pr_watcher")).Get("review_comments"))
				require.True(t, pyjson.Equal([]any{pyjson.O("comment_key", "key-777", "reason", tc.unver)}, md.Get("addressed_unverifiable")))
			} else {
				require.Empty(t, f.s.unverifiable)
			}
		})
	}
	t.Run("other_error_escapes", func(t *testing.T) {
		row := reviewRow(777, "valid_must_fix", "addressed")
		row.Set("source", "top_level")
		f := reviewFixture(t, nil, []*pyjson.Object{row})
		v := NewMockCommitVerifier(t)
		f.s.addressedVerifier = v
		expected := errors.New("unexpected verifier failure")
		v.EXPECT().VerifyAddressedCommit("o/r", 45, "", "", "").Return("", expected).Once()
		_, _, e := f.s.reviewRefresh()
		require.NoError(t, e)
		_, _, e = f.s.reviewReconcile()
		require.ErrorIs(t, e, expected)
	})
}

// TestAwaitingResolvedRefresh covers the recorder-write window in
// reconcile_pr_run: the handed-off parent is not refreshed; the reply is.
func TestAwaitingResolvedRefresh(t *testing.T) {
	c := ReviewComment{CommentID: "777", Source: "inline", Body: "finding"}
	key, e := c.StableKey()
	require.NoError(t, e)
	parent := reviewRow(777, "needs_pm_validation", "unresolved")
	parent.Set("comment_key", key)
	parent.Set("handed_off_at", "handed")
	reply := ReviewComment{CommentID: "778", Source: "inline", Body: "PM evidence", InReplyToID: big.NewInt(777)}
	replyRow := reviewRow(778, "invalid", "unresolved")
	f := reviewFixture(t, []*pyjson.Object{parent}, []*pyjson.Object{parent, replyRow})
	f.s.commentValidator = NewMockCommentValidator(t)
	f.s.reality.ReviewComments = []ReviewComment{c, reply}
	f.s.reality.ReviewThreads = []ReviewThread{{CommentIDs: []*big.Int{big.NewInt(777), big.NewInt(778)}, IsResolved: true}}
	f.db.EXPECT().UpsertReviewComment(fixtureRunID(12), mock.MatchedBy(func(v store.ReviewCommentFields) bool {
		return pyjson.Equal(v.GithubCommentID, big.NewInt(778)) && v.WatcherVerdict == "invalid"
	})).Return(fixtureAs[store.ReviewComment](replyRow), nil).Once()
	reviewPass(t, f, false) // falls through: Part 13 awaiting durable decision hold.
	require.True(t, f.s.awaitingDurableRecordKeys[key])
	require.Empty(t, f.s.validationStale)
	require.Empty(t, f.s.validationFresh)
	require.Equal(t, fixtureRows[store.ReviewComment]([]*pyjson.Object{parent}), f.s.validationUnresolved)
	require.Equal(t, []any{key}, objectOrEmpty(objectOrEmpty(fixtureJSON(f.s.metadata).Get("pr_watcher")).Get("review_comments")).Get("awaiting_durable_pm_decision"))
}

func rejectedFixture(t *testing.T, mode string) (*ciTest, *pyjson.Object, string) {
	t.Helper()
	reply := ReviewComment{CommentID: "778", Source: "inline", Body: "Official docs disprove the finding", Author: "PM-ſ", InReplyToID: big.NewInt(777)}
	row := reviewRow(777, "needs_pm_validation", "rejected")
	row.Set("rejection_reply_id", big.NewInt(778))
	row.Set("rejection_reply_body_hash", firstRunes(reply.BodyHash(), 12))
	row.Set("rejection_reply_author_login", "pm-s")
	f := newCITest(t)
	f.s.reality.ReviewComments = []ReviewComment{reply}
	f.s.reality.ReviewThreads = []ReviewThread{{CommentIDs: []*big.Int{big.NewInt(777), big.NewInt(778)}, IsResolved: true}}
	reason := ""
	switch mode {
	case "missing":
		f.s.reality.ReviewComments = nil
	case "edited":
		f.s.reality.ReviewComments[0].Body = "edited"
	case "wrong_parent":
		f.s.reality.ReviewComments[0].InReplyToID = big.NewInt(779)
	case "wrong_author":
		f.s.reality.ReviewComments[0].Author = "reviewer"
	case "blank_actor":
		row.Set("rejection_reply_author_login", nil)
	case "different_thread":
		f.s.reality.ReviewThreads[0].CommentIDs = []*big.Int{big.NewInt(777)}
	case "no_thread":
		f.s.reality.ReviewThreads = nil
	case "reopened":
		f.s.reality.ReviewThreads[0].IsResolved = false
	case "outage":
		f.s.reality.ReviewThreadsError = "502"
	}
	switch mode {
	case "missing", "edited", "wrong_parent", "wrong_author", "blank_actor":
		reason = "recorded GitHub rejection reply is missing, edited, has the wrong parent, or was not authored by the verified PM actor"
	case "different_thread", "no_thread":
		reason = "rejection reply is not in the original GitHub review thread"
	case "reopened":
		reason = "GitHub reports the rejected review thread as unresolved"
	}
	return f, row, reason
}

// Texts below are literal expectations from reconcile_rejected_rows and
// reconcile_pr_run's rejected branch, rather than strings derived from Go output.
func TestRejectedReconciliation(t *testing.T) {
	for _, mode := range []string{"verified", "missing", "edited", "wrong_parent", "wrong_author", "blank_actor", "different_thread", "no_thread", "reopened", "outage"} {
		t.Run(mode, func(t *testing.T) {
			f, row, reason := rejectedFixture(t, mode)
			// Run reconciliation without refresh here: evidence identity is rechecked
			// from the fixed GitHub observation independently of watcher upserts.
			f.s.durable = fixtureRows[store.ReviewComment]([]*pyjson.Object{row})
			_, stop, e := f.s.reviewReconcile()
			require.NoError(t, e)
			require.False(t, stop)
			if mode == "outage" {
				require.Equal(t, []reviewDiscrepancy{{fixtureAs[store.ReviewComment](row), "GitHub review-thread state is unavailable: 502"}}, f.s.rejectedUnverifiable)
				f.transition("pr_watching", nil)
			} else if reason != "" {
				require.Equal(t, []reviewDiscrepancy{{fixtureAs[store.ReviewComment](row), reason}}, f.s.rejectedDivergent)
				f.blocked("PM-rejected inline review comments lack the required matching GitHub reply/resolved-thread state: key-777 ("+reason+")", nil)
			}
			_, stop, e = f.s.rejected()
			require.NoError(t, e)
			require.Equal(t, mode != "verified", stop)
		})
	}
}

// TestPMReplyRefresh covers recorded evidence precedence even on an open thread,
// and a premature reply row retaining its immutable initial signal.
func TestPMReplyRefresh(t *testing.T) {
	for _, mode := range []string{"verified", "reviewer", "unresolved_parent"} {
		t.Run(mode, func(t *testing.T) {
			f, parent, _ := rejectedFixture(t, "verified")
			f.s.reality.ReviewThreads[0].IsResolved = false
			reply := f.s.reality.ReviewComments[0]
			verdict := "invalid"
			if mode == "reviewer" {
				reply.Author = "reviewer"
				verdict = "needs_pm_validation"
			}
			if mode == "unresolved_parent" {
				parent.Set("resolution_status", "unresolved")
				verdict = "needs_pm_validation"
			}
			f.db.EXPECT().ListReviewComments(fixtureRunID(12)).Return(fixtureRows[store.ReviewComment]([]*pyjson.Object{parent}), nil).Twice()
			f.s.reality.ReviewComments = []ReviewComment{reply}
			v := NewMockCommentValidator(t)
			f.s.commentValidator = v
			if verdict != "invalid" {
				v.EXPECT().ValidateComment(reply).Return(verdict, nil).Once()
			}
			f.db.EXPECT().UpsertReviewComment(fixtureRunID(12), mock.MatchedBy(func(v store.ReviewCommentFields) bool { return v.WatcherVerdict == verdict })).Return(fixtureAs[store.ReviewComment](pyjson.O()), nil).Once()
			_, stop, e := f.s.reviewRefresh()
			require.NoError(t, e)
			require.False(t, stop)
		})
	}
}

func TestEscalatedThreadOutageSlackOnly(t *testing.T) {
	for _, mode := range []string{"escalated_in_fetch", "escalated_with_other", "judgment", "stale", "question_whitespace", "default_question"} {
		t.Run(mode, func(t *testing.T) {
			row := reviewRow(777, "needs_user_judgment", "needs_user_judgment")
			row.Set("user_question", "  Choose compatibility policy?  ")
			if mode == "judgment" {
				row.Set("resolution_status", "unresolved")
			}
			if mode == "question_whitespace" {
				row.Set("user_question", " 　 ")
			}
			if mode == "default_question" {
				row.Set("user_question", nil)
			}
			rows := []*pyjson.Object{row}
			f := newCITest(t)
			f.s.reality.ReviewThreadsError = "502"
			if mode == "escalated_in_fetch" {
				f.s.reality.ReviewComments = []ReviewComment{{CommentID: "777", Source: "inline"}}
			} else {
				rows = append(rows, reviewRow(778, "valid_must_fix", "unresolved"))
			}
			f.db.EXPECT().ListReviewComments(fixtureRunID(12)).Return(fixtureRows[store.ReviewComment](rows), nil).Twice()
			reason := "PR review comments need user judgment before automated handling: key-777: Choose compatibility policy?" + " Reply in the review thread. If automatic answer detection is unavailable (for example, a historical question without a recorded reply ID), resolve the thread after replying, then resume the run."
			if mode == "question_whitespace" {
				reason = "PR review comments need user judgment before automated handling: key-777: " + " Reply in the review thread. If automatic answer detection is unavailable (for example, a historical question without a recorded reply ID), resolve the thread after replying, then resume the run."
			}
			if mode == "default_question" {
				reason = "PR review comments need user judgment before automated handling: key-777: concrete question is missing" + " Reply in the review thread. If automatic answer detection is unavailable (for example, a historical question without a recorded reply ID), resolve the thread after replying, then resume the run."
			}
			updated := fixtureJSON(f.s.current).Copy()
			updated.Set("status", "blocked")
			write := f.db.EXPECT().MarkBlocked(fixtureRunID(12), reason, mock.Anything, []string{"pr_watching"}).Once()
			if mode == "stale" {
				write.Return(nil, runtimeError("stale"))
				f.db.EXPECT().WatcherRun(fixtureRunID(12)).Return(fixtureAs[store.WatcherRun](updated), nil).Once()
			} else {
				write.Return(fixtureAs[store.WatcherRun](updated), nil)
				f.n.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](updated), true).Return(nil).Once().NotBefore(write)
			}
			reviewPass(t, f, true) // no Notifier.Comment or Handoffs expectation is permitted.
			requireFixture(t, updated, f.s.current)
		})
	}
}

func TestReviewPartitionsAndMetadata(t *testing.T) {
	// reconcile_pr_run :3105–3106 clears only the marker for this PR.
	for _, tc := range []struct {
		name      string
		marker    *pyjson.Object
		wantClear bool
	}{
		{name: "no_marker"},
		{name: "other_pr_marker", marker: pyjson.O("pr_number", 46)},
		{name: "this_pr_marker", marker: pyjson.O("pr_number", 45), wantClear: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCITest(t)
			f.s.priorEntryCount = big.NewInt(9)
			must := reviewRow(9, "valid_must_fix", "unresolved")
			pm := reviewRow(3, "invalid", "unresolved")
			pm.Set("initial_watcher_verdict", "needs_pm_validation")
			pm.Set("pm_decision", "valid_must_fix")
			legacy := reviewRow(7, "invalid", "unresolved")
			legacy.Set("initial_watcher_verdict", "needs_pm_validation")
			legacy.Set("superseded_pm_decision", "valid_optional")
			legacy.Set("rejection_reply_author_login", "　")
			legacy.Set("handed_off_at", "handed")
			fresh := reviewRow(5, "needs_pm_validation", "unresolved")
			stale := reviewRow(2, "needs_pm_validation", "unresolved")
			stale.Set("handed_off_at", "handed")
			awaiting := reviewRow(1, "needs_pm_validation", "unresolved")
			awaiting.Set("handed_off_at", "handed")
			judgment := reviewRow(6, "needs_user_judgment", "unresolved")
			escalated := reviewRow(8, "invalid", "needs_user_judgment")
			escalated.Set("user_question", "question")
			rejected := reviewRow(4, "valid_must_fix", "rejected")
			addressed := reviewRow(10, "valid_must_fix", "addressed")
			addressed.Set("source", "top_level")
			addressed.Set("first_seen_at", "fallback")
			optional := reviewRow(11, "valid_optional", "unresolved")
			f.s.durable = fixtureRows[store.ReviewComment]([]*pyjson.Object{must, pm, legacy, fresh, stale, awaiting, judgment, escalated, rejected, addressed, optional})
			f.s.awaitingDurableRecordKeys = map[string]bool{"key-2": true, "key-1": true}
			v := NewMockCommitVerifier(t)
			f.s.addressedVerifier = v
			v.EXPECT().VerifyAddressedCommit("o/r", 45, "", "fallback", "").Return("sha", nil).Once()
			if tc.marker != nil {
				fixtureSet(f.s.run, "metadata", pyjson.O(conflictMarkerKey, tc.marker))
			}
			f.s.reality.Mergeable = "MERGEABLE"
			_, stop, e := f.s.reviewReconcile()
			require.NoError(t, e)
			require.False(t, stop)
			require.Equal(t, fixtureRows[store.ReviewComment]([]*pyjson.Object{must, pm, rejected}), f.s.gateMustFix)
			require.Equal(t, fixtureRows[store.ReviewComment]([]*pyjson.Object{fresh}), f.s.validationFresh)
			require.Equal(t, fixtureRows[store.ReviewComment]([]*pyjson.Object{legacy}), f.s.validationStale)
			// reconcile_pr_run metadata :3035–3094: all fields and list ordering.
			expected := pyjson.O("verified", true, "pr_number", big.NewInt(45), "head_branch", f.s.reality.HeadBranch, "ci_green", f.s.reality.CIGreen, "merged", false, "closed", false, "ready_to_merge_entry_count", big.NewInt(9), "review_comments",
				pyjson.O("total", 11, "must_fix_unresolved", []any{"key-9", "key-3"}, "needs_user_judgment_unresolved", []any{"key-6"}, "needs_pm_validation_unresolved", []any{"key-7", "key-5", "key-2", "key-1"}, "awaiting_durable_pm_decision", []any{"key-1", "key-2"}, "escalated_to_user", []any{"key-8"}, "user_questions", []any{pyjson.O("comment_key", "key-8", "question", "question")}, "handed_off", []any{"key-7", "key-2", "key-1"}, "addressed", []any{"key-10"}, "rejected", []any{"key-4"}, "rejected_divergent", []any{}, "rejected_unverifiable", []any{}, "rejected_blocking", []any{"key-4"}, "addressed_divergent", []any{}, "addressed_unverifiable", []any{}))
			expectedMetadata := pyjson.O("pr_watcher", expected)
			if tc.wantClear {
				expectedMetadata.Set(conflictMarkerKey, pyjson.O())
			}
			actual := fixtureJSON(f.s.metadata)
			require.True(t, pyjson.Equal(expectedMetadata, actual), "metadata: %s", pyjson.Repr(actual))
		})
	}
}

func TestHoldKeysAndWarning(t *testing.T) {
	f := newCITest(t)
	f.s.reality.ReviewThreadsError = "502"
	f.s.metadata = fixtureAs[store.WatcherMetadata](pyjson.O("pr_watcher", pyjson.O("review_comments", pyjson.O())))
	keys := []any{}
	texts := []string{}
	for i := int64(1); i <= 23; i++ {
		row := reviewRow(i, "valid_must_fix", "unresolved")
		f.s.durable = append(f.s.durable, fixtureAs[store.ReviewComment](row))
		if i <= 20 {
			keys = append(keys, row.Get("comment_key"))
			texts = append(texts, pyjson.Str(row.Get("comment_key")))
		}
	}
	f.transition("pr_watching", func(md *pyjson.Object) {
		require.True(t, pyjson.Equal(pyjson.O("comment_keys", keys, "reason", "502"), objectOrEmpty(objectOrEmpty(md.Get("pr_watcher")).Get("review_comments")).Get("thread_state_unavailable")))
	})
	_, stop, e := f.s.threadHold()
	require.NoError(t, e)
	require.True(t, stop)
	// reconcile_pr_run warning :3174–3178.
	require.Equal(t, "WARN: o/r#12 (PR #45) not advancing: review-thread state is unavailable for inline comment(s) "+strings.Join(texts, ", ")+": 502\n", f.s.stderr.(*bytes.Buffer).String())
}

func TestReviewRefreshNullsAndPRFilter(t *testing.T) {
	f := reviewFixture(t, []*pyjson.Object{pyjson.O("pr_number", 46)}, []*pyjson.Object{pyjson.O("pr_number", 46)})
	c := ReviewComment{CommentID: "comment:1", Source: "comment"}
	f.s.reality.ReviewComments = []ReviewComment{c}
	f.db.EXPECT().UpsertReviewComment(fixtureRunID(12), mock.Anything).Run(func(_ string, v store.ReviewCommentFields) {
		require.Nil(t, v.OriginalBody)
		require.Nil(t, v.OriginalCommitSHA)
		require.Nil(t, v.OriginalCreatedAt)
		require.Nil(t, v.OriginalPath)
		require.Nil(t, v.OriginalLine)
		require.Equal(t, "top_level", v.Source)
		require.Equal(t, "valid_optional", v.WatcherVerdict)
	}).Return(fixtureAs[store.ReviewComment](pyjson.O()), nil).Once()
	reviewPass(t, f, false)
	require.Empty(t, f.s.durable)
}

// TestReviewPipelineOutage drives the ordered reconcile list: no classifier,
// handoff, budget increment, or ready transition may precede the outage hold.
func TestReviewPipelineOutage(t *testing.T) {
	f := reviewFixture(t, nil, nil)
	f.s.reality.ReviewThreadsError = "502"
	f.s.reality.ReviewComments = []ReviewComment{{CommentID: "777", Source: "inline", Body: "finding"}}
	f.s.commentValidator = NewMockCommentValidator(t)
	f.binding()
	want := f.transition("pr_watching", func(md *pyjson.Object) {
		comments := objectOrEmpty(objectOrEmpty(md.Get("pr_watcher")).Get("review_comments"))
		require.True(t, pyjson.Equal(0, comments.Get("total")), "got %v", comments.Get("total"))
		hold := objectOrEmpty(comments.Get("thread_state_unavailable"))
		require.Equal(t, "502", hold.Get("reason"))
	})
	got, e := f.s.reconcile()
	require.NoError(t, e)
	requireFixture(t, want, got)
}

func TestAddressedVerifierOtherPythonClass(t *testing.T) {
	row := reviewRow(777, "valid_must_fix", "addressed")
	row.Set("source", "top_level")
	f := reviewFixture(t, nil, []*pyjson.Object{row})
	v := NewMockCommitVerifier(t)
	f.s.addressedVerifier = v
	expected := reviewprotocol.NewError(reviewprotocol.ClassKeyError, "unexpected verifier failure")
	v.EXPECT().VerifyAddressedCommit("o/r", 45, "", "", "").Return("", expected).Once()
	_, _, e := f.s.reviewRefresh()
	require.NoError(t, e)
	_, _, e = f.s.reviewReconcile()
	require.Same(t, expected, e)
}

func TestAddressedMissingVerifierDiagnostic(t *testing.T) {
	row := reviewRow(777, "valid_must_fix", "addressed")
	row.Set("source", "top_level")
	divergent, unverifiable, e := reconcileAddressedRows("o/r", reconcileReality(), fixtureRows[store.ReviewComment]([]*pyjson.Object{row}), nil)
	require.NoError(t, e)
	require.Empty(t, divergent)
	// reconcile_addressed_rows: unreachable from the production default adapter,
	// but the pure helper retains this diagnostic rather than assuming success.
	require.Equal(t, []reviewDiscrepancy{{fixtureAs[store.ReviewComment](row), "no 'addressed' commit verifier is wired, so the recorded fix commit could not be re-checked against GitHub"}}, unverifiable)
}
