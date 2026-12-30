package prwatcher

import (
	"bytes"
	"errors"
	"math/big"
	"runtime"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runnotify"
	"github.com/uuta/sushisoup/internal/store"
)

// Full-list fixtures use only consumer-owned mockery mocks. No database,
// gateway, command, or ambient notifier is reachable.
func endFixture(t *testing.T) *ciTest {
	f := newCITest(t)
	fixtureSet(f.s.run, "pr_review_fix_rounds", 0)
	fixtureSet(f.s.run, "ci_fix_attempts", 0)
	fixtureSet(f.s.run, "ci_retry_attempts", 0)
	f.s.reality.RequiredChecks = nil
	f.s.reality.CIGreen = true
	f.s.reality.Mergeable = "MERGEABLE"
	f.s.commentValidator = NewMockCommentValidator(t)
	f.s.addressedVerifier = NewMockCommitVerifier(t)
	return f
}
func endRows(f *ciTest, before, after []*pyjson.Object) {
	f.binding()
	f.db.EXPECT().ListReviewComments(fixtureRunID).Return(fixtureRows[store.ReviewComment](before), nil).Once()
	f.db.EXPECT().ListReviewComments(fixtureRunID).Return(fixtureRows[store.ReviewComment](after), nil).Once()
}
func endRun(t *testing.T, f *ciTest, want *pyjson.Object) {
	t.Helper()
	row, err := f.s.reconcile()
	require.NoError(t, err)
	requireFixture(t, want, row)
	requireFixture(t, want, f.s.current)
}
func endReady(f *ciTest, check func(*pyjson.Object), optional int) *pyjson.Object {
	endVerifiedBase(f)
	row := endTransition(f, "ready_to_merge", check)
	f.n.EXPECT().Ready(fixtureMatch[*store.WatcherRun](row), mock.MatchedBy(func(n *big.Int) bool { return n.Cmp(big.NewInt(1)) == 0 }), optional).Run(func(rTyped *store.WatcherRun, _ *big.Int, _ int) {
		r := fixtureJSON(rTyped)
		require.Equal(f.t, "ready_to_merge", r.Get("status"))
		require.True(f.t, pyjson.Equal(objectOrEmpty(objectOrEmpty(r.Get("metadata")).Get("pr_watcher")).Get("ready_to_merge_entry_count"), 1))
	}).Return(true, nil).Once()
	return row
}

// endVerifiedBase reports a PR base whose foreign-commit check already passed;
// ready_to_merge requires one.
func endVerifiedBase(f *ciTest) {
	f.s.reality.BaseBranch = "main"
	f.db.EXPECT().ForeignCommitCheck(fixtureRunID, 45, f.s.reality.HeadSHA, "main").Return(fixtureAs[store.ForeignCommitObservation](cleanBaseCheck()), "", nil).Once()
}
func endComment(t *testing.T, c ReviewComment, verdict, resolution string) *pyjson.Object {
	t.Helper()
	id, err := c.GitHubCommentID()
	require.NoError(t, err)
	key, err := c.StableKey()
	require.NoError(t, err)
	row := reviewRow(id.Int64(), verdict, resolution)
	row.Set("comment_key", key)
	return row
}
func endUpsert(f *ciTest, c ReviewComment, verdict string, row *pyjson.Object) {
	id, err := c.GitHubCommentID()
	require.NoError(f.t, err)
	f.db.EXPECT().UpsertReviewComment(fixtureRunID, store.ReviewCommentFields{
		GithubCommentID: id, BodyHash: firstRunes(c.BodyHash(), 12), PRNumber: 45, Source: DBSource(c.Source), WatcherVerdict: verdict,
		OriginalBody: nullableReviewText(c.Body), OriginalPath: jsonString(c.Path), OriginalLine: reviewLine(c.Line), OriginalCommitSHA: nullableReviewText(c.CommitSHA), OriginalCreatedAt: nullableReviewText(c.CreatedAt),
	}).Return(fixtureAs[store.ReviewComment](row), nil).Once()
}
func endComments(md *pyjson.Object) *pyjson.Object {
	return objectOrEmpty(objectOrEmpty(md.Get("pr_watcher")).Get("review_comments"))
}

// Expected metadata is independent of the production partition builders.
// app.pr_watcher.reconcile_pr_run :3080-3106.
func endMetadata(f *ciTest, total int, overrides *pyjson.Object, count int) *pyjson.Object {
	comments := pyjson.O("total", total)
	for _, k := range []string{"must_fix_unresolved", "needs_user_judgment_unresolved", "needs_pm_validation_unresolved", "awaiting_durable_pm_decision", "escalated_to_user", "user_questions", "handed_off", "addressed", "rejected", "rejected_divergent", "rejected_unverifiable", "rejected_blocking", "addressed_divergent", "addressed_unverifiable"} {
		comments.Set(k, []any{})
	}
	comments = mergeObjects(comments, overrides)
	r := f.s.reality
	return pyjson.O("pr_watcher", pyjson.O("verified", true, "pr_number", 45, "head_branch", "feat/12", "ci_green", r.CIGreen, "merged", false, "closed", false, "ready_to_merge_entry_count", count, "review_comments", comments))
}
func endAssertMetadata(t *testing.T, want, got *pyjson.Object) {
	t.Helper()
	require.True(t, pyjson.Equal(want, got), "metadata: want %s, got %s", pyjson.Repr(want), pyjson.Repr(got))
}

// Part 10: TestPrWatcherTransitions' two fall-through rows, and Part 11's
// passive/mergeable/UNKNOWN outcomes reach the final review decision.
func TestReconcilePassiveEndToEnd(t *testing.T) {
	for _, name := range []string{"unmerged_no_cleanup", "nonblocked_no_comment", "pending_required", "mergeable_clears_marker", "unknown_mergeability", "unknown_preserves_marker", "stale_terminal"} {
		t.Run(name, func(t *testing.T) {
			f := endFixture(t)
			marker := pyjson.O("pr_number", 45, "head_sha", "oldsha", "base_branch", "main", "delivery_failures", 0)
			switch name {
			case "pending_required":
				f.s.reality.RequiredChecks = []RequiredCheck{{Name: "test", State: "PENDING", Bucket: "pending"}}
				f.s.reality.CIGreen = false
			case "mergeable_clears_marker", "unknown_preserves_marker":
				fixtureSet(f.s.run, "metadata", pyjson.O(conflictMarkerKey, marker))
			}
			if name == "unknown_mergeability" || name == "unknown_preserves_marker" {
				f.s.reality.Mergeable = "UNKNOWN"
			}
			endRows(f, nil, nil)
			count := 1
			status := "ready_to_merge"
			if name == "pending_required" {
				status, count = "pr_watching", 0
			}
			wantMD := endMetadata(f, 0, nil, count)
			if name == "mergeable_clears_marker" {
				wantMD.Set(conflictMarkerKey, pyjson.O())
			}
			check := func(md *pyjson.Object) { endAssertMetadata(t, wantMD, md) }
			var want *pyjson.Object
			if name == "stale_terminal" {
				endVerifiedBase(f)
				want = fixtureJSON(f.s.run).Copy()
				want.Set("status", "blocked")
				want.Set("block_reason", "concurrent validation threshold reached")
				f.db.EXPECT().UpdatePRFields(fixtureRunID, mock.Anything).Run(func(_ string, v store.PRFields) {
					check(fixtureJSON(v.Metadata))
					require.Equal(t, []string{"pr_watching"}, v.AllowedFromStatuses)
				}).Return(nil, runtimeError("stale")).Once()
				f.db.EXPECT().WatcherRun(fixtureRunID).Return(fixtureAs[store.WatcherRun](want), nil).Once()
			} else if status == "ready_to_merge" {
				want = endReady(f, check, 0)
			} else {
				want = endTransition(f, status, check)
			}
			endRun(t, f, want)
			require.Equal(t, status == "ready_to_merge" && name != "stale_terminal", pyjson.Equal(want.Get("status"), "ready_to_merge"))
			if name == "unknown_preserves_marker" {
				endAssertMetadata(t, marker, objectOrEmpty(objectOrEmpty(want.Get("metadata")).Get(conflictMarkerKey)))
				// The UNKNOWN pass must not authorize a second conflict delivery.
				next := newReconcileState(fixtureAs[store.WatcherRun](want), f.s.reality, f.db, f.h, f.n, f.s.stderr)
				next.reality.Mergeable = "CONFLICTING"
				next.reality.BaseBranch = ""
				f.s = next
				f.binding()
				reason := "PR #45 still CONFLICTING after a new push: base-branch recovery was handed off for head oldsha, the head is now abcdef1234567, and GitHub still reports CONFLICTING against base (unknown). The automated recovery has had its attempt; the run needs a decision on how the remaining conflict should resolve (see the PM's escalation on the issue for the conflicting files and sections)"
				blocked := endBlocked(f, reason, nil)
				endRun(t, f, blocked)
			}
		})
	}
}

// TestReviewThreadGatedClassification: classify after observing thread reality;
// resolved threads cannot consume a fix round or deliver a prompt.
func TestReconcileThreadClassificationEndToEnd(t *testing.T) {
	for _, name := range []string{"validated_must_fix", "default_validation", "resolved", "all_resolved", "resolved_handed_off", "missing_thread", "outage_no_inline", "outage_nonblocking", "outage_escalated"} {
		t.Run(name, func(t *testing.T) {
			f := endFixture(t)
			c := ReviewComment{CommentID: "777", Source: "inline", Body: "Check this race", Path: "a.go", Line: 7}
			verdict, status := "invalid", "ready_to_merge"
			var before, after []*pyjson.Object
			overrides := pyjson.O()
			count, optional := 1, 1
			resolved := name == "resolved" || name == "all_resolved" || name == "resolved_handed_off"
			if name == "validated_must_fix" {
				verdict, status = "valid_must_fix", "fixing"
			}
			if name == "default_validation" || name == "missing_thread" {
				verdict, status = "needs_pm_validation", "fixing"
			}
			row := endComment(t, c, verdict, "unresolved")
			key := pyjson.Str(row.Get("comment_key"))
			if name == "resolved_handed_off" {
				row.Set("initial_watcher_verdict", "needs_user_judgment")
				row.Set("handed_off_at", "handed")
				before = []*pyjson.Object{row}
				overrides.Set("handed_off", []any{key})
			}
			if name == "all_resolved" {
				f.s.reality.CIGreen = false
				status, count = "pr_watching", 0
			}
			if name == "outage_no_inline" || name == "outage_nonblocking" || name == "outage_escalated" {
				f.s.reality.ReviewThreadsError = "502"
				optional = 0
				if name != "outage_no_inline" {
					row.Set("watcher_verdict", "valid_optional")
					if name == "outage_escalated" {
						row.Set("resolution_status", "needs_user_judgment")
						row.Set("user_question", "Choose compatibility policy?")
						status, count = "blocked", 0
						overrides.Set("escalated_to_user", []any{key})
						overrides.Set("user_questions", []any{pyjson.O("comment_key", key, "question", "Choose compatibility policy?")})
					} else {
						optional = 1
					}
					before, after = []*pyjson.Object{row}, []*pyjson.Object{row}
				}
			} else {
				f.s.reality.ReviewComments = []ReviewComment{c}
				if name != "missing_thread" {
					f.s.reality.ReviewThreads = []ReviewThread{{CommentIDs: []*big.Int{big.NewInt(777)}, IsResolved: resolved}}
				}
				if !resolved {
					if verdict == "needs_pm_validation" {
						f.s.commentValidator = nil
					} else {
						f.s.commentValidator.(*MockCommentValidator).EXPECT().ValidateComment(c).Return(verdict, nil).Once()
					}
				}
				endUpsert(f, c, verdict, row)
				after = []*pyjson.Object{row}
				if name == "all_resolved" {
					c2 := c
					c2.CommentID, c2.Body = "778", "second finding"
					row2 := endComment(t, c2, "invalid", "unresolved")
					f.s.reality.ReviewComments = append(f.s.reality.ReviewComments, c2)
					f.s.reality.ReviewThreads = append(f.s.reality.ReviewThreads, ReviewThread{CommentIDs: []*big.Int{big.NewInt(778)}, IsResolved: true})
					endUpsert(f, c2, "invalid", row2)
					after = append(after, row2)
				}
			}
			endRows(f, before, after)
			if verdict == "valid_must_fix" {
				overrides.Set("must_fix_unresolved", []any{key})
			}
			if verdict == "needs_pm_validation" {
				overrides.Set("needs_pm_validation_unresolved", []any{key})
			}
			if status == "fixing" {
				count = 0
			}
			wantMD := endMetadata(f, len(after), overrides, count)
			check := func(md *pyjson.Object) { endAssertMetadata(t, wantMD, md) }
			var want *pyjson.Object
			switch status {
			case "ready_to_merge":
				want = endReady(f, check, optional)
			case "pr_watching":
				want = endTransition(f, status, check)
			case "blocked":
				want = endBlocked(f, "PR review comments need user judgment before automated handling: "+key+": Choose compatibility policy?"+" Reply in the review thread. If automatic answer detection is unavailable (for example, a historical question without a recorded reply ID), resolve the thread after replying, then resume the run.", check)
			case "fixing":
				endDelivery(t, f, map[bool]string{true: "review_fix", false: "review_validation"}[verdict == "valid_must_fix"], []string{key}, nil, nil)
				if verdict == "needs_pm_validation" {
					overrides.Set("handed_off", []any{key})
				}
				wantMD = endMetadata(f, len(after), overrides, 0)
				want = endTransition(f, "fixing", func(md *pyjson.Object) {
					receipt := md.Get(deliveryKey)
					copy := md.Copy()
					copy.Delete(deliveryKey)
					endAssertMetadata(t, wantMD, copy)
					endAssertReceipt(t, f, receipt, map[bool]string{true: "review_fix", false: "review_validation"}[verdict == "valid_must_fix"], "delivered", []string{key})
				})
			}
			endRun(t, f, want)
		})
	}
}

func endAssertReceipt(t *testing.T, f *ciTest, raw any, kind, state string, keys []string, judgmentIDs ...any) {
	t.Helper()
	values := make([]any, len(keys))
	for i, k := range keys {
		values[i] = k
	}
	expected := pyjson.O("kind", kind, "state", state, "keys", values, "pr_number", 45, "head_sha", f.s.reality.HeadSHA, "orchestration_generation", objectOrEmpty(fixtureJSON(f.s.run).Get("metadata")).Get("orchestration_generation"))
	if len(judgmentIDs) > 0 {
		expected.Set("judgment_reply_ids", judgmentIDs)
	}
	endAssertMetadata(t, expected, objectOrEmpty(raw))
}

// _dispatch does no persistence after a successful send. The CALLER stamps
// handed_off_at before the transition commits a delivered receipt (:208).
func endDelivery(t *testing.T, f *ciTest, kind string, keys []string, evidence *pyjson.Object, deliveryErr error, judgmentIDs ...any) {
	t.Helper()
	claimed := fixtureJSON(f.s.current).Copy()
	claimed.Set("status", "fixing")
	claim := f.db.EXPECT().MarkPRWatcherFixing(fixtureRunID, big.NewInt(45), mock.Anything).RunAndReturn(func(_ string, _ *big.Int, v store.PRFields) (*store.WatcherRun, error) {
		require.Equal(t, kind == "review_fix", v.IncrementFixRounds)
		endAssertReceipt(t, f, fixtureJSON(v.Metadata).Get(deliveryKey), kind, "pending", keys, judgmentIDs...)
		for _, field := range fixtureJSON(f.s.current).Fields {
			claimed.Set(field.Key, field.Value)
		}
		claimed.Set("status", "fixing")
		claimed.Set("metadata", mergeObjects(objectOrEmpty(fixtureJSON(f.s.current).Get("metadata")), fixtureJSON(v.Metadata)))
		if kind == "review_fix" {
			claimed.Set("pr_review_fix_rounds", 1)
		}

		return fixtureAs[store.WatcherRun](claimed), nil
	}).Once()
	method := map[string]string{"review_fix": "ReviewFix", "review_validation": "ReviewValidation", "ci_classification": "CIClassification", "ci_fix": "CIFix", "conflict": "Conflict"}[kind]
	args := []any{fixtureMatch[*store.WatcherRun](claimed), f.s.reality}
	if kind != "conflict" {
		args = append(args, keys)
	}
	send := f.h.On(method, args...).Run(func(mock.Arguments) {
		endAssertReceipt(t, f, objectOrEmpty(claimed.Get("metadata")).Get(deliveryKey), kind, "pending", keys, judgmentIDs...)
	}).Return(fixtureDelivery(evidence), deliveryErr).Once().NotBefore(claim)
	if deliveryErr == nil && kind == "review_validation" {
		for _, key := range keys {
			f.db.EXPECT().MarkReviewCommentHandedOff(fixtureRunID, key).Return(fixtureAs[store.ReviewComment](pyjson.O("handed_off_at", "handed")), nil).Once().NotBefore(send)
		}
	}
}

// TestAddressedReconciliation's nine fall-through mappings, including the
// diagnostic-only row and verifier argument provenance.
func TestReconcileAddressedEndToEnd(t *testing.T) {
	for _, name := range []string{"unresolved_blocks", "diagnostic", "verified_ready", "invalid_commit_blocks", "missing_thread_blocks", "remaining_round_fixes", "top_level_ready", "transient_holds", "verifier_arguments"} {
		t.Run(name, func(t *testing.T) {
			f := endFixture(t)
			fixtureSet(f.s.run, "pr_review_fix_rounds", 1)
			row := reviewRow(777, "valid_must_fix", "addressed")
			row.Set("addressed_by_commit_sha", "b6cd1ad")
			row.Set("original_path", "lib/a.dart")
			row.Set("original_created_at", "2026-01-01T00:00:00Z")
			f.s.reality.ReviewThreads = []ReviewThread{{CommentIDs: []*big.Int{big.NewInt(777)}, IsResolved: true}}
			div, unver, status := "", "", "ready_to_merge"
			switch name {
			case "unresolved_blocks", "diagnostic", "remaining_round_fixes":
				f.s.reality.ReviewThreads[0].IsResolved = false
				div = "GitHub reports this review thread as still unresolved (isResolved=false, isOutdated=false), but the PM recorded it as addressed"
				status = "blocked"
				if name == "remaining_round_fixes" {
					fixtureSet(f.s.run, "pr_review_fix_rounds", 0)
					status = "fixing"
				}
			case "missing_thread_blocks":
				f.s.reality.ReviewThreads = nil
				div = "no GitHub review thread contains inline comment 777, so its 'addressed' resolution cannot be corroborated"
				status = "blocked"
			case "invalid_commit_blocks":
				div, status = "bad commit", "blocked"
			case "transient_holds":
				unver, status = "fix commit could not be re-checked on GitHub: gh api rate limited", "pr_watching"
			case "top_level_ready":
				row.Set("source", "top_level")
				f.s.reality.ReviewThreads = nil
			}
			if div == "" || name == "invalid_commit_blocks" {
				var err error
				if name == "invalid_commit_blocks" {
					err = reviewprotocol.NewError(reviewprotocol.ClassValueError, "bad commit")
				}
				if name == "transient_holds" {
					err = runtimeError("gh api rate limited")
				}
				f.s.addressedVerifier.(*MockCommitVerifier).EXPECT().VerifyAddressedCommit("o/r", 45, "b6cd1ad", "2026-01-01T00:00:00Z", "lib/a.dart").Return("b6cd1ad00000", err).Once()
			}
			endRows(f, []*pyjson.Object{row}, []*pyjson.Object{row})
			overrides := pyjson.O("addressed", []any{"key-777"})
			if div != "" {
				overrides.Set("addressed_divergent", []any{pyjson.O("comment_key", "key-777", "reason", div)})
			}
			if unver != "" {
				overrides.Set("addressed_unverifiable", []any{pyjson.O("comment_key", "key-777", "reason", unver)})
			}
			count := 0
			if status == "ready_to_merge" {
				count = 1
			}
			wantMD := endMetadata(f, 1, overrides, count)
			check := func(md *pyjson.Object) { endAssertMetadata(t, wantMD, md) }
			var want *pyjson.Object
			switch status {
			case "ready_to_merge":
				want = endReady(f, check, 0)
			case "blocked":
				reason := "PR review comments recorded as addressed are contradicted by GitHub: key-777 (" + div + ")"
				wantMD.Set("pr_review_fix_limit_reason", reason)
				want = endBlocked(f, reason, check)
			case "pr_watching":
				want = endTransition(f, status, check)
			case "fixing":
				endDelivery(t, f, "review_fix", []string{"key-777"}, nil, nil)
				want = endTransition(f, "fixing", func(md *pyjson.Object) {
					copy := md.Copy()
					copy.Delete(deliveryKey)
					check(copy)
					endAssertReceipt(t, f, md.Get(deliveryKey), "review_fix", "delivered", []string{"key-777"})
				})
			}
			endRun(t, f, want)
			if unver != "" {
				require.Equal(t, "WARN: o/r#12 (PR #45) not advancing: key-777: fix commit could not be re-checked on GitHub: gh api rate limited\n", f.s.stderr.(*bytes.Buffer).String())
			} else {
				require.Empty(t, f.s.stderr.(*bytes.Buffer).String())
			}
		})
	}
}

// Recorder window and legacy normalization are Store-owned. Supply the exact
// before/after rows and assert refresh writes without replicating Store logic.
func TestReconcileAwaitingEndToEnd(t *testing.T) {
	for _, judgment := range []bool{false, true} {
		t.Run(pyjson.Str(judgment), func(t *testing.T) {
			f := endFixture(t)
			c := ReviewComment{CommentID: "777", Source: "inline", Body: "finding"}
			parent := endComment(t, c, "needs_pm_validation", "unresolved")
			key := pyjson.Str(parent.Get("comment_key"))
			parent.Set("handed_off_at", "handed")
			reply := ReviewComment{CommentID: "778", Source: "inline", Body: "PM evidence", InReplyToID: big.NewInt(777)}
			replyRow := endComment(t, reply, "invalid", "unresolved")
			before := []*pyjson.Object{parent}
			after := []*pyjson.Object{parent, replyRow}
			f.s.reality.ReviewComments = []ReviewComment{c, reply}
			f.s.reality.ReviewThreads = []ReviewThread{{CommentIDs: []*big.Int{big.NewInt(777), big.NewInt(778)}, IsResolved: true}}
			endUpsert(f, reply, "invalid", replyRow)
			overrides := pyjson.O("handed_off", []any{key}, "needs_pm_validation_unresolved", []any{key}, "awaiting_durable_pm_decision", []any{key})
			if judgment {
				row := reviewRow(779, "needs_pm_validation", "needs_user_judgment")
				row.Set("source", "top_level")
				row.Set("user_question", "May we drop compatibility with runtime version 2?")
				before = append(before, row)
				after = append(after, row)
				overrides.Set("escalated_to_user", []any{"key-779"})
				overrides.Set("user_questions", []any{pyjson.O("comment_key", "key-779", "question", "May we drop compatibility with runtime version 2?")})
			}
			endRows(f, before, after)
			check := func(md *pyjson.Object) { endAssertMetadata(t, endMetadata(f, len(after), overrides, 0), md) }
			var want *pyjson.Object
			if judgment {
				want = endBlocked(f, "PR review comments need user judgment before automated handling: key-779: May we drop compatibility with runtime version 2?"+" Reply in the review thread. If automatic answer detection is unavailable (for example, a historical question without a recorded reply ID), resolve the thread after replying, then resume the run.", check)
			} else {
				want = endTransition(f, "pr_watching", check)
			}
			endRun(t, f, want)
			require.Nil(t, parent.Get("pm_decision"))
			require.Equal(t, "needs_pm_validation", parent.Get("watcher_verdict"))
			require.True(t, pyjson.Equal(0, want.Get("pr_review_fix_rounds")), "got %v", want.Get("pr_review_fix_rounds"))
		})
	}
}

// TestPmValidationDecisionFlow: evidence-backed rejections (including page two
// input), pre-006 normalization, and premature reply normalization.
func TestReconcilePMRejectionEndToEnd(t *testing.T) {
	for _, mode := range []string{"evidence", "page_two", "legacy_actor", "premature_reply", "missing_reply"} {
		t.Run(mode, func(t *testing.T) {
			passes := 1
			if mode == "premature_reply" {
				passes = 5
			}
			for pass := 0; pass < passes; pass++ {
				f := endFixture(t)
				c := ReviewComment{CommentID: "777", Source: "inline", Body: "The API requires a custom fallback", Path: "app/a.py", Line: 9}
				reply := ReviewComment{CommentID: "778", Source: "inline", Body: "Official docs disprove the finding", Author: "pm-user", InReplyToID: big.NewInt(777)}
				parent := endComment(t, c, "needs_pm_validation", "rejected")
				key := pyjson.Str(parent.Get("comment_key"))
				parent.Set("pm_decision", "invalid")
				parent.Set("rejection_reply_id", big.NewInt(778))
				parent.Set("rejection_reply_body_hash", firstRunes(reply.BodyHash(), 12))
				parent.Set("rejection_reply_author_login", "pm-user")
				parent.Set("verification_refs", []any{"https://docs.example/api"})
				before := []*pyjson.Object{parent}
				after := []*pyjson.Object{parent}
				f.s.reality.ReviewComments = []ReviewComment{c, reply}
				f.s.reality.ReviewThreads = []ReviewThread{{CommentIDs: []*big.Int{big.NewInt(777), big.NewInt(778)}, IsResolved: true}}
				overrides := pyjson.O("rejected", []any{key})
				replyRow := endComment(t, reply, "invalid", "unresolved")
				if mode == "premature_reply" {
					replyRow.Set("initial_watcher_verdict", "needs_pm_validation")
					priorReply := replyRow.Copy()
					priorReply.Set("watcher_verdict", "needs_pm_validation")
					before = append(before, priorReply)
				}
				count := 1
				if mode == "legacy_actor" {
					parent.Set("rejection_reply_author_login", nil)
					parent.Set("handed_off_at", "handed")
					normalized := parent.Copy()
					normalized.Set("resolution_status", "unresolved")
					normalized.Set("pm_decision", nil)
					normalized.Set("superseded_pm_decision", "invalid")
					normalized.Set("watcher_verdict", "invalid")
					after = []*pyjson.Object{normalized}
					f.s.reality.ReviewComments = []ReviewComment{c}
					endUpsert(f, c, "invalid", normalized)
					overrides = pyjson.O("handed_off", []any{key}, "needs_pm_validation_unresolved", []any{key})
					count = 0
				} else {
					endUpsert(f, c, "invalid", parent)
					if mode == "missing_reply" {
						f.s.reality.ReviewComments = []ReviewComment{c}
						count = 0
						overrides.Set("rejected_divergent", []any{pyjson.O("comment_key", key, "reason", "recorded GitHub rejection reply is missing, edited, has the wrong parent, or was not authored by the verified PM actor")})
					} else {
						endUpsert(f, reply, "invalid", replyRow)
						after = append(after, replyRow)
					}
				}
				endRows(f, before, after)
				check := func(md *pyjson.Object) { endAssertMetadata(t, endMetadata(f, len(after), overrides, count), md) }
				var want *pyjson.Object
				if mode == "legacy_actor" {
					want = endBlocked(f, "PR review comments were handed to the PM for validation, but the watcher was re-armed without a durable PM decision: "+key, check)
				} else if mode == "missing_reply" {
					want = endBlocked(f, "PM-rejected inline review comments lack the required matching GitHub reply/resolved-thread state: "+key+" (recorded GitHub rejection reply is missing, edited, has the wrong parent, or was not authored by the verified PM actor)", check)
				} else {
					want = endReady(f, check, 1)
				}
				endRun(t, f, want)
				require.True(t, pyjson.Equal(0, want.Get("pr_review_fix_rounds")), "got %v", want.Get("pr_review_fix_rounds"))
			}
		})
	}
}

func TestReconcileEditedIdentityEndToEnd(t *testing.T) {
	f := endFixture(t)
	old := ReviewComment{CommentID: "top:1", Source: "comment", Body: "old claim"}
	edited := old
	edited.Body = "edited claim"
	prior := endComment(t, old, "needs_pm_validation", "rejected")
	prior.Set("source", "top_level")
	prior.Set("pm_decision", "invalid")
	fresh := endComment(t, edited, "needs_pm_validation", "unresolved")
	fresh.Set("source", "top_level")
	key := pyjson.Str(fresh.Get("comment_key"))
	oldKey := pyjson.Str(prior.Get("comment_key"))
	require.NotEqual(t, oldKey, key)
	f.s.reality.ReviewComments = []ReviewComment{edited}
	f.s.commentValidator = nil
	endRows(f, []*pyjson.Object{prior}, []*pyjson.Object{prior, fresh})
	endUpsert(f, edited, "needs_pm_validation", fresh)
	endDelivery(t, f, "review_validation", []string{key}, nil, nil)
	want := endTransition(f, "fixing", func(md *pyjson.Object) {
		f.db.AssertNumberOfCalls(t, "MarkReviewCommentHandedOff", 1)
		copy := md.Copy()
		copy.Delete(deliveryKey)
		endAssertMetadata(t, endMetadata(f, 2, pyjson.O("rejected", []any{oldKey}, "needs_pm_validation_unresolved", []any{key}, "handed_off", []any{key}), 0), copy)
		endAssertReceipt(t, f, md.Get(deliveryKey), "review_validation", "delivered", []string{key})
	})
	endRun(t, f, want)
	require.Equal(t, "rejected", prior.Get("resolution_status"))
	require.True(t, pyjson.Equal(0, want.Get("pr_review_fix_rounds")), "got %v", want.Get("pr_review_fix_rounds"))
}

// All five handoff kinds enter through reconcile. Permanent identity errors,
// uncertain delivery, inspection blockers, and successful caller persistence
// share the claim-before-send invariant, but keep their own budget semantics.
func TestReconcileHandoffSafetyEndToEnd(t *testing.T) {
	for _, kind := range []string{"review_validation", "review_fix", "ci_classification", "ci_fix", "conflict"} {
		for _, outcome := range []string{"success", "LegacyIdentity", "MissingAgent", "ReplacedAgent", "DeliveryUncertain", "RuntimeError", "inspection", "slack_failure", "claim_refused", "pending_restart"} {
			t.Run(kind+"/"+outcome, func(t *testing.T) {
				f := endFixture(t)
				if outcome == "MissingAgent" || outcome == "ReplacedAgent" {
					for k, v := range map[string]string{"session": "dedicated", "workspace_id": "workspace", "pane_id": "pane", "agent_name": "engineer-12", "terminal_id": "terminal"} {
						fixtureSet(f.s.run, "herdr_"+k, v)
					}
				}
				keys := []string{}
				var review *pyjson.Object
				var ci *pyjson.Object
				if kind == "conflict" {
					f.s.reality.Mergeable = "CONFLICTING"
					f.s.reality.BaseBranch = "main"
					// A pending receipt stops the pass before the base check.
					if outcome != "pending_restart" {
						endVerifiedBase(f)
					}
				}
				if kind == "ci_classification" || kind == "ci_fix" {
					f.s.reality.CIGreen = false
					f.s.reality.RequiredChecks = []RequiredCheck{{Name: "test", URL: "https://github.com/o/r/actions/runs/10/job/20", State: "FAILURE", Bucket: "fail"}}
					ci = f.record(nil)
					if kind == "ci_fix" {
						ci.Set("classification", "valid_must_fix")
					}
					keys = []string{pyjson.Str(ci.Get("failure_key"))}
				}
				if kind == "review_fix" || kind == "review_validation" {
					verdict := "needs_pm_validation"
					if kind == "review_fix" {
						verdict = "valid_must_fix"
					}
					review = reviewRow(777, verdict, "unresolved")
					keys = []string{"key-777"}
				}
				if outcome == "pending_restart" {
					fixtureSet(f.s.run, "metadata", pyjson.O(deliveryKey, pyjson.O("state", "pending", "kind", kind)))
					want := endBlocked(f, "PR #45 has an unconfirmed PM handoff ("+kind+"); automatic resend is forbidden. Inspect the prior delivery/writer before explicitly recovering the DB receipt; changing the label or HEAD is not confirmation.", nil)
					endRun(t, f, want)
					return
				}
				if review != nil {
					endRows(f, []*pyjson.Object{review}, []*pyjson.Object{review})
				} else {
					f.binding()
				}
				if ci != nil {
					f.records(ci)
					if kind == "ci_classification" {
						f.db.EXPECT().RecordRequiredCheckHandoffAttempt(fixtureRunID, keys[0], false).Return(fixtureAs[store.CIFailure](pyjson.O("handoff_attempts", 1)), nil).Once()
					}
					if kind == "ci_fix" {
						spent := fixtureJSON(f.s.current).Copy()
						spent.Set("ci_fix_attempts", 1)
						f.db.EXPECT().BeginCIRemediation(fixtureRunID, keys, "fix", 2).Return(fixtureAs[store.WatcherRun](spent), nil).Once()
					}
				}
				if outcome == "claim_refused" {
					durable := fixtureJSON(f.s.run).Copy()
					durable.Set("status", "fixing")
					if kind == "review_fix" {
						durable.Set("pr_review_fix_rounds", 1)
					}
					if kind == "ci_fix" {
						durable.Set("ci_fix_attempts", 1)
					}
					durable.Set("metadata", pyjson.O(deliveryKey, pyjson.O("state", "uncertain", "kind", kind)))
					f.db.EXPECT().MarkPRWatcherFixing(fixtureRunID, big.NewInt(45), mock.Anything).Return(nil, runtimeError("claim refused")).Once()
					f.db.EXPECT().WatcherRun(fixtureRunID).Return(fixtureAs[store.WatcherRun](durable), nil).Once()
					endRun(t, f, durable)
					return
				}
				evidence := pyjson.O("precheck", pyjson.O("status", "idle"), "submit", pyjson.O("status", "submitted"))
				var sendErr error
				switch outcome {
				case "LegacyIdentity", "MissingAgent", "ReplacedAgent":
					sendErr = herdr.Failure(reviewprotocol.Class(outcome), "original Engineer unavailable", evidence)
				case "DeliveryUncertain":
					sendErr = herdr.Failure(reviewprotocol.Class(outcome), "ack lost", evidence)
				case "RuntimeError":
					sendErr = runtimeError("unexpected")
				case "inspection", "slack_failure":
					evidence.Set("inspection_blocker", "Engineer blocked after submission; inspect dialog")
				}
				endDelivery(t, f, kind, keys, evidence, sendErr)
				if sendErr == nil && kind == "ci_classification" {
					f.db.EXPECT().RecordRequiredCheckHandoffAttempt(fixtureRunID, keys[0], true).Return(fixtureAs[store.CIFailure](ci), nil).Once()
				}
				var want *pyjson.Object
				check := func(md *pyjson.Object) {
					receipt := objectOrEmpty(md.Get(deliveryKey))
					require.Equal(t, kind, receipt.Get("kind"))
					require.True(t, pyjson.Equal(receipt.Get("keys"), func() []any {
						v := []any{}
						for _, k := range keys {
							v = append(v, k)
						}
						return v
					}()))
					require.Equal(t, f.s.reality.HeadSHA, receipt.Get("head_sha"))
					require.True(t, pyjson.Equal(receipt.Get("pr_number"), 45))
					require.Equal(t, "g", receipt.Get("orchestration_generation"))
					if outcome != "RuntimeError" {
						endAssertMetadata(t, objectOrEmpty(evidence.Get("precheck")), objectOrEmpty(receipt.Get("precheck")))
						endAssertMetadata(t, objectOrEmpty(evidence.Get("submit")), objectOrEmpty(receipt.Get("submit")))
					}
					if sendErr == nil {
						require.Equal(t, "delivered", receipt.Get("state"))
						if kind == "review_validation" {
							f.db.AssertNumberOfCalls(t, "MarkReviewCommentHandedOff", 1)
						}
						if kind == "ci_classification" {
							f.db.AssertNumberOfCalls(t, "RecordRequiredCheckHandoffAttempt", 2)
						}
					} else if outcome == "LegacyIdentity" || outcome == "MissingAgent" || outcome == "ReplacedAgent" {
						require.Equal(t, "not_attempted", receipt.Get("state"))
						require.Equal(t, sendErr.(*herdr.Error).Code, receipt.Get("terminal_error"))
						require.Len(t, objectOrEmpty(receipt.Get("identity")).Fields, 5)
					} else {
						require.Equal(t, "uncertain", receipt.Get("state"))
					}
				}
				reason := ""
				switch outcome {
				case "LegacyIdentity", "MissingAgent", "ReplacedAgent":
					action := "Inspect the stored identity and live dedicated session manually; do not restart, adopt or prompt a replacement."
					if outcome == "LegacyIdentity" {
						action = "Finish or cancel the legacy Engineer run manually; do not adopt it."
					}
					code := map[string]string{"LegacyIdentity": "legacy_run", "MissingAgent": "missing_agent", "ReplacedAgent": "replaced_agent"}[outcome]
					// reconcile_pr_run._dispatch permanent-identity branch.
					identity := "{'session': None, 'workspace_id': None, 'pane_id': None, 'agent_name': None, 'terminal_id': None}"
					if outcome != "LegacyIdentity" {
						identity = "{'session': 'dedicated', 'workspace_id': 'workspace', 'pane_id': 'pane', 'agent_name': 'engineer-12', 'terminal_id': 'terminal'}"
					}
					reason = "PR #45 " + kind + " delivery stopped (" + code + "): original Engineer unavailable. Stored Herdr identity: " + identity + ". " + action
				case "DeliveryUncertain", "RuntimeError":
					reason = "PR #45 " + kind + " delivery is uncertain (" + outcome + "); do not automatically resend. Confirm whether the PM accepted the prompt and whether its writer is still active before explicitly recovering the receipt."
				case "inspection", "slack_failure":
					reason = "Engineer blocked after submission; inspect dialog; prompt delivered. Inspect the dialog; do not resend or blindly answer it."
				}
				if reason != "" {
					want = endBlocked(f, reason, check)
					if outcome == "slack_failure" {
						f.n.ExpectedCalls[len(f.n.ExpectedCalls)-1].Return(runtimeError("slack down"))
					}
				} else {
					want = endTransition(f, "fixing", check)
				}
				endRun(t, f, want)
				require.True(t, pyjson.Equal(map[bool]int{true: 1, false: 0}[kind == "review_fix"], want.Get("pr_review_fix_rounds")), "got %v", want.Get("pr_review_fix_rounds"))
				require.True(t, pyjson.Equal(map[bool]int{true: 1, false: 0}[kind == "ci_fix"], want.Get("ci_fix_attempts")), "got %v", want.Get("ci_fix_attempts"))
				require.True(t, pyjson.Equal(0, want.Get("ci_retry_attempts")), "got %v", want.Get("ci_retry_attempts"))
				if reason != "" {
					// Restart with only durable receipt state. Both sitting and status-only
					// re-arm must refuse replay; merge reality still takes precedence.
					for _, phase := range []string{"blocked", "pr_open"} {
						run := want.Copy()
						run.Set("status", phase)
						next := newReconcileState(fixtureAs[store.WatcherRun](run), f.s.reality, f.db, f.h, f.n, f.s.stderr)
						f.s = next
						receipt := objectOrEmpty(objectOrEmpty(run.Get("metadata")).Get(deliveryKey))
						if receipt.Get("state") == "not_attempted" && phase == "blocked" {
							endRun(t, f, run)
							continue
						}
						why := reason
						if receipt.Get("state") == "uncertain" {
							why = "PR #45 has an unconfirmed PM handoff (" + kind + "); automatic resend is forbidden. Inspect the prior delivery/writer before explicitly recovering the DB receipt; changing the label or HEAD is not confirmation."
						}
						if receipt.Get("state") == "delivered" {
							why = "Engineer blocked after submission; inspect dialog; prompt already delivered. Inspect the dialog; automatic resend is forbidden. Explicitly recover the receipt after inspection."
						}
						blocked := endBlocked(f, why, nil)
						endRun(t, f, blocked)
					}
					merged := fixtureJSON(f.s.run).Copy()
					merged.Set("status", "pr_open")
					f.s = newReconcileState(fixtureAs[store.WatcherRun](merged), f.s.reality, f.db, f.h, f.n, f.s.stderr)
					f.s.reality.Merged = true
					done := merged.Copy()
					done.Set("status", "done")
					write := f.db.EXPECT().MarkDone(fixtureRunID, mock.Anything, []string{"pr_open"}).Return(fixtureAs[store.WatcherRun](done), nil).Once()
					f.n.EXPECT().Done(fixtureMatch[*store.WatcherRun](merged)).Return(true, nil).Once().NotBefore(write)
					endRun(t, f, done)
				}
			})
		}
	}
}

// TestReArmBlackboxFlow :3889/:3929/:3955: actual first-pass detection and
// handoff precede the independently persisted PM resolution/re-arm observation.
func TestReconcileReArmEndToEnd(t *testing.T) {
	for _, mode := range []string{"addressed", "no_resolution", "empty_fetch"} {
		t.Run(mode, func(t *testing.T) {
			f := endFixture(t)
			c := ReviewComment{CommentID: "777", Source: "inline", Body: "guard context.mounted", Path: "a.dart", Line: 1}
			row := endComment(t, c, "needs_pm_validation", "unresolved")
			key := pyjson.Str(row.Get("comment_key"))
			f.s.reality.ReviewComments = []ReviewComment{c}
			f.s.commentValidator = nil
			endRows(f, nil, []*pyjson.Object{row})
			endUpsert(f, c, "needs_pm_validation", row)
			endDelivery(t, f, "review_validation", []string{key}, nil, nil)
			first := endTransition(f, "fixing", func(md *pyjson.Object) {
				f.db.AssertNumberOfCalls(t, "MarkReviewCommentHandedOff", 1)
				require.Equal(t, "delivered", objectOrEmpty(md.Get(deliveryKey)).Get("state"))
			})
			endRun(t, f, first)
			run := first.Copy()
			run.Set("status", "pr_open")
			reality := f.s.reality
			f.s = newReconcileState(fixtureAs[store.WatcherRun](run), reality, f.db, f.h, f.n, f.s.stderr)
			f.s.commentValidator = NewMockCommentValidator(t)
			f.s.addressedVerifier = NewMockCommitVerifier(t)
			row = row.Copy()
			row.Set("handed_off_at", "handed")
			reason := "PR review comments were handed to the PM for validation, but the watcher was re-armed without a durable PM decision: " + key
			if mode == "addressed" {
				row.Set("resolution_status", "addressed")
				row.Set("pm_decision", "valid_must_fix")
				row.Set("addressed_by_commit_sha", "b6cd1ad")
				row.Set("original_path", "a.dart")
				f.s.reality.ReviewThreads = []ReviewThread{{CommentIDs: []*big.Int{big.NewInt(777)}, IsResolved: true}}
				f.s.addressedVerifier.(*MockCommitVerifier).EXPECT().VerifyAddressedCommit("o/r", 45, "b6cd1ad", "", "a.dart").Return("b6cd1ad00000", nil).Once()
				endUpsert(f, c, "invalid", row)
			} else if mode == "empty_fetch" {
				f.s.reality.ReviewComments = nil
			} else {
				f.s.commentValidator.(*MockCommentValidator).EXPECT().ValidateComment(c).Return("needs_pm_validation", nil).Once()
				endUpsert(f, c, "needs_pm_validation", row)
			}
			endRows(f, []*pyjson.Object{row}, []*pyjson.Object{row})
			var want *pyjson.Object
			if mode == "addressed" {
				want = endReady(f, nil, 0)
			} else {
				want = endBlocked(f, reason, nil)
			}
			endRun(t, f, want)
			require.True(t, pyjson.Equal(0, want.Get("pr_review_fix_rounds")), "got %v", want.Get("pr_review_fix_rounds"))
		})
	}
}

// Drive the real notifier with a recording poster through the full step list.
// TestReadyToMergeNotifyEndToEnd: committed transition precedes Ready, one post
// per entry count, silent sitting, re-entry after re-arm/closed structural block.
func TestReadyToMergeNotifyEndToEnd(t *testing.T) {
	for _, mode := range []string{"sitting", "reentry", "closed_reopened", "webhook_unset", "slack_failure"} {
		t.Run(mode, func(t *testing.T) {
			f := endFixture(t)
			posts := 0
			durable := f.s.run
			var notificationEvents []*pyjson.Object
			f.db.EXPECT().RunEventRecorded(fixtureRunID, "slack_ready_to_merge_notified", mock.Anything).RunAndReturn(func(_ string, _ string, payloadTyped store.WatcherEvent) (bool, error) {
				payload := fixtureJSON(payloadTyped)
				for _, event := range notificationEvents {
					if pyjson.Equal(event, payload) {
						return true, nil
					}
				}
				return false, nil
			}).Maybe()
			n := &LiveNotifier{Store: f.db, Notifications: runnotify.Notifier{Err: f.s.stderr, Get: func(string) string {
				if mode == "webhook_unset" {
					return ""
				}
				return "webhook"
			}, Post: func(url, message string) error {
				require.Equal(t, "ready_to_merge", fixtureJSON(durable).Get("status"), "notification must follow committed transition")
				require.Equal(t, "webhook", url)
				require.Equal(t, "sushisoup PR ready to merge\no/r#12 -> PR #45\nhttps://github.com/o/r/pull/45\nready to merge — no unresolved non-blocking comments", message)
				posts++
				if mode == "slack_failure" {
					return errors.New("slack down")
				}
				return nil
			}}}
			// Ready uses the real notifier; structural block side channels remain mocks.
			for pass := 0; pass < 2; pass++ {
				run := fixtureJSON(durable).Copy()
				if pass == 1 && (mode == "reentry" || mode == "closed_reopened") {
					run.Set("status", "pr_open")
				}
				f.s = newReconcileState(fixtureAs[store.WatcherRun](run), reconcileReality(), f.db, f.h, n, f.s.stderr)
				f.s.reality.CIGreen = true
				f.s.requiredReviewers = []string{"gemini-code-assist"}
				f.s.reality.ReviewedLogins = []string{"gemini-code-assist[bot]"}
				endRows(f, nil, nil)
				endVerifiedBase(f)
				entry := 1
				if pass == 1 && (mode == "reentry" || mode == "closed_reopened") {
					entry = 2
				}
				want := endTransition(f, "ready_to_merge", func(md *pyjson.Object) {
					require.True(t, pyjson.Equal(objectOrEmpty(md.Get("pr_watcher")).Get("ready_to_merge_entry_count"), entry))
				})
				// Observe the committed row through the Store mock, before the real poster.
				call := f.db.ExpectedCalls[len(f.db.ExpectedCalls)-1]
				originalRun := call.RunFn
				call.RunFn = func(args mock.Arguments) {
					originalRun(args)
					fields := args.Get(1).(store.PRFields)
					require.Equal(t, "ready_to_merge", *fields.Status)
					require.Equal(t, []string{pyjson.Str(run.Get("status"))}, fields.AllowedFromStatuses)
					require.True(t, pyjson.Equal(objectOrEmpty(fixtureJSON(fields.Metadata).Get("pr_watcher")).Get("ready_to_merge_entry_count"), entry))
					want.Set("metadata", mergeObjects(objectOrEmpty(run.Get("metadata")), fixtureJSON(fields.Metadata)))
					durable = fixtureAs[store.WatcherRun](want)
				}
				expectPost := mode != "webhook_unset" && (pass == 0 || mode == "reentry" || mode == "closed_reopened" || mode == "slack_failure")
				if expectPost && mode != "slack_failure" {
					f.db.EXPECT().RecordRunNotification(fixtureRunID, "slack_ready_to_merge_notified", mock.Anything).Run(func(_ string, _ string, mdTyped store.WatcherEvent) {
						md := fixtureJSON(mdTyped)
						require.Equal(t, pass+1, posts)
						require.True(t, pyjson.Equal(pyjson.O("pr_number", 45, "entry_count", entry), md))
						notificationEvents = append(notificationEvents, md)
					}).Return(true, nil).Once()
				}
				endRun(t, f, want)
				require.Equal(t, "ready_to_merge", fixtureJSON(durable).Get("status"))
				if mode == "closed_reopened" && pass == 0 {
					closed := newReconcileState(durable, f.s.reality, f.db, f.h, f.n, f.s.stderr)
					closed.reality.Closed = true
					f.s = closed
					blocked := endBlocked(f, "PR #45 is closed without being merged", func(md *pyjson.Object) {
						require.True(t, pyjson.Equal(objectOrEmpty(md.Get("pr_watcher")).Get("ready_to_merge_entry_count"), 1))
					})
					endRun(t, f, blocked)
					durable = fixtureAs[store.WatcherRun](blocked)
					require.Len(t, notificationEvents, 1)
				}
			}
			expected := 1
			if mode == "reentry" || mode == "closed_reopened" || mode == "slack_failure" {
				expected = 2
			}
			if mode == "webhook_unset" {
				expected = 0
			}
			require.Equal(t, expected, posts)
		})
	}
}

// Reuse existing expectation helpers, refreshing caller-owned budget fields at
// execution time rather than freezing the pre-claim row during setup.
func endTransition(f *ciTest, status string, check func(*pyjson.Object)) *pyjson.Object {
	row := f.transition(status, func(md *pyjson.Object) {
		if check != nil {
			check(md)
		}
	})
	call := f.db.ExpectedCalls[len(f.db.ExpectedCalls)-1]
	run := call.RunFn
	call.RunFn = func(args mock.Arguments) {
		if len(args) == 2 {
			require.Equal(f.t, 45, *args.Get(1).(store.PRFields).PRNumber)
		}
		for _, field := range fixtureJSON(f.s.current).Fields {
			row.Set(field.Key, field.Value)
		}
		row.Set("status", status)
		run(args)
	}
	return row
}
func endBlocked(f *ciTest, reason string, check func(*pyjson.Object)) *pyjson.Object {
	row := f.blocked(reason, check)
	call := f.db.ExpectedCalls[len(f.db.ExpectedCalls)-1]
	run := call.RunFn
	call.RunFn = func(args mock.Arguments) {
		for _, field := range fixtureJSON(f.s.current).Fields {
			row.Set(field.Key, field.Value)
		}
		row.Set("status", "blocked")
		row.Set("block_reason", reason)
		run(args)
	}
	return row
}

// Part 11's superseded and conflict+red rows: the entire first action, optional
// HeadAdvanced deferral, then a new-head green observation through decisions.
func TestReconcileCISupersessionEndToEnd(t *testing.T) {
	for _, mode := range []string{"superseded", "head_advanced", "conflict_red"} {
		t.Run(mode, func(t *testing.T) {
			f := endFixture(t)
			check := RequiredCheck{Name: "test", URL: "https://github.com/o/r/actions/runs/10/job/20", State: "FAILURE", Bucket: "fail"}
			f.s.reality.RequiredChecks = []RequiredCheck{check}
			f.s.reality.CIGreen = false
			record := f.record(nil)
			keys := []string{pyjson.Str(record.Get("failure_key"))}
			kind := "ci_classification"
			if mode == "conflict_red" {
				kind = "conflict"
				f.s.reality.Mergeable = "CONFLICTING"
				endVerifiedBase(f)
			}
			f.binding()
			if kind == "ci_classification" {
				f.records(record)
				f.db.EXPECT().RecordRequiredCheckHandoffAttempt(fixtureRunID, keys[0], false).Return(fixtureAs[store.CIFailure](pyjson.O("handoff_attempts", 1)), nil).Once()
			} else {
				keys = []string{}
			}
			endDelivery(t, f, kind, keys, nil, nil)
			if kind == "ci_classification" {
				f.db.EXPECT().RecordRequiredCheckHandoffAttempt(fixtureRunID, keys[0], true).Return(fixtureAs[store.CIFailure](record), nil).Once()
			}
			first := endTransition(f, "fixing", func(md *pyjson.Object) {
				// Binding MUST have written red evidence before conflict/classification.
				f.db.AssertNumberOfCalls(t, "UpsertRequiredCheckFailure", 1)
				endAssertReceipt(t, f, md.Get(deliveryKey), kind, "delivered", keys)
			})
			endRun(t, f, first)
			if mode == "head_advanced" {
				run := first.Copy()
				run.Set("status", "pr_open")
				f.s = newReconcileState(fixtureAs[store.WatcherRun](run), f.s.reality, f.db, f.h, f.n, f.s.stderr)
				f.s.ciValidator = f.v
				f.s.ciRerunner = f.retry
				record.Set("classification", "retryable_external")
				f.binding()
				f.records(record)
				observation := &ActionsJobObservation{State: HeadAdvanced, Target: &ActionsJobRef{RunID: "10"}}
				f.v.EXPECT().ValidateCIRetry(fixtureMatch[*store.WatcherRun](run), f.s.reality, check).Return(observation, nil).Once()
				f.db.EXPECT().ClearCIRetryValidationUnavailable(fixtureRunID, 45, f.s.reality.HeadSHA, "10").Return(fixtureAs[store.WatcherRun](run), nil).Once()
				deferred := endTransition(f, "pr_watching", func(md *pyjson.Object) { require.Equal(t, false, objectOrEmpty(md.Get("pr_watcher")).Get("ci_green")) })
				endRun(t, f, deferred)
				first = deferred
				require.True(t, pyjson.Equal(0, first.Get("ci_retry_attempts")), "got %v", first.Get("ci_retry_attempts"))
				require.True(t, pyjson.Equal(0, record.Get("attempt_count")), "got %v", record.Get("attempt_count"))
			}
			run := first.Copy()
			run.Set("status", "pr_open")
			reality := f.s.reality
			reality.HeadSHA = "newsha"
			reality.Mergeable = "MERGEABLE"
			reality.CIGreen = true
			reality.RequiredChecks = []RequiredCheck{{Name: "test", State: "SUCCESS", Bucket: "pass"}}
			f.s = newReconcileState(fixtureAs[store.WatcherRun](run), reality, f.db, f.h, f.n, f.s.stderr)
			// Obsolescence itself is Store-owned; require the exact new-head command
			// before the final transition and return its durable obsolete row.
			record.Set("resolution_status", "obsolete")
			record.Set("classification", "obsolete")
			obsolete := f.db.EXPECT().MarkRequiredCheckFailuresObsolete(fixtureRunID, 45, "newsha").Return(fixtureRows[store.CIFailure]([]*pyjson.Object{record}), nil).Once()
			f.db.EXPECT().PruneCIRetryValidationUnavailable(fixtureRunID, mock.Anything).Return(store.CIRetryMutation{Run: fixtureAs[store.WatcherRun](run), Applied: true}, nil).Once().NotBefore(obsolete)
			f.db.EXPECT().ListReviewComments(fixtureRunID).Return(nil, nil).Twice()
			expected := endMetadata(f, 0, nil, 1)
			if mode == "conflict_red" {
				expected.Set(conflictMarkerKey, pyjson.O())
			}
			want := endReady(f, func(md *pyjson.Object) { endAssertMetadata(t, expected, md) }, 0)
			endRun(t, f, want)
			require.True(t, pyjson.Equal(0, want.Get("ci_fix_attempts")), "got %v", want.Get("ci_fix_attempts"))
			require.True(t, pyjson.Equal(0, want.Get("ci_retry_attempts")), "got %v", want.Get("ci_retry_attempts"))
			require.True(t, pyjson.Equal(0, want.Get("pr_review_fix_rounds")), "got %v", want.Get("pr_review_fix_rounds"))
		})
	}
}

// TestPrHandoffSafety's proven-no-send cases and the watcher half of
// test_pr_delivery_claim_and_uncertainty_are_durable. No DB is opened here.
func TestReconcileDeliveryRecoveryEndToEnd(t *testing.T) {
	for _, firstError := range []string{"DeliveryNotAttempted", "AgentBlocked", "AgentUnknown", "ServerAbsent", "uncertain_after_retry"} {
		t.Run(firstError, func(t *testing.T) {
			f := endFixture(t)
			row := reviewRow(777, "needs_pm_validation", "unresolved")
			run := f.s.run
			for pass := 0; pass < 3; pass++ {
				if pass == 2 && firstError != "uncertain_after_retry" {
					break
				}
				f.s = newReconcileState(run, f.s.reality, f.db, f.h, f.n, f.s.stderr)
				if pass == 2 {
					rearmed := fixtureJSON(run).Copy()
					rearmed.Set("status", "pr_open")
					f.s = newReconcileState(fixtureAs[store.WatcherRun](rearmed), f.s.reality, f.db, f.h, f.n, f.s.stderr)
					blocked := endBlocked(f, "PR #45 has an unconfirmed PM handoff (review_validation); automatic resend is forbidden. Inspect the prior delivery/writer before explicitly recovering the DB receipt; changing the label or HEAD is not confirmation.", nil)
					endRun(t, f, blocked)
					break
				}
				endRows(f, []*pyjson.Object{row}, []*pyjson.Object{row})
				var err error
				if pass == 0 {
					class := firstError
					if class == "uncertain_after_retry" {
						class = "DeliveryNotAttempted"
					}
					err = herdr.Failure(reviewprotocol.Class(class), "busy", nil)
				}
				if pass == 1 && firstError == "uncertain_after_retry" {
					err = herdr.Failure(herdr.ClassDeliveryUncertain, "ack lost", pyjson.O("submit", "lost"))
				}
				endDelivery(t, f, "review_validation", []string{"key-777"}, nil, err)
				var want *pyjson.Object
				if pass == 0 {
					want = endTransition(f, "pr_watching", func(md *pyjson.Object) {
						require.Equal(t, "not_attempted", objectOrEmpty(md.Get(deliveryKey)).Get("state"))
					})
				} else if err != nil {
					want = endBlocked(f, "PR #45 review_validation delivery is uncertain (DeliveryUncertain); do not automatically resend. Confirm whether the PM accepted the prompt and whether its writer is still active before explicitly recovering the receipt.", func(md *pyjson.Object) {
						require.Equal(t, "uncertain", objectOrEmpty(md.Get(deliveryKey)).Get("state"))
					})
				} else {
					want = endTransition(f, "fixing", func(md *pyjson.Object) {
						f.db.AssertNumberOfCalls(t, "MarkReviewCommentHandedOff", 1)
						require.Equal(t, "delivered", objectOrEmpty(md.Get(deliveryKey)).Get("state"))
					})
				}
				endRun(t, f, want)
				run = fixtureAs[store.WatcherRun](want)
				require.True(t, pyjson.Equal(0, want.Get("pr_review_fix_rounds")), "got %v", want.Get("pr_review_fix_rounds"))
			}
		})
	}
}

// Post-send DB failure leaves the committed pending receipt. A new watcher
// refuses to replay it; failed pre-send persistence never invokes Handoffs.
func TestReconcilePersistenceFailureEndToEnd(t *testing.T) {
	for _, mode := range []string{"pre_send", "post_send", "process_loss", "stale_pending", "stale_uncertain"} {
		t.Run(mode, func(t *testing.T) {
			f := endFixture(t)
			row := reviewRow(777, "needs_pm_validation", "unresolved")
			endRows(f, []*pyjson.Object{row}, []*pyjson.Object{row})
			pending := fixtureJSON(f.s.run).Copy()
			pending.Set("status", "fixing")
			pending.Set("metadata", pyjson.O(deliveryKey, pyjson.O("state", "pending", "kind", "review_validation")))
			if mode == "pre_send" {
				f.db.EXPECT().MarkPRWatcherFixing(fixtureRunID, big.NewInt(45), mock.Anything).Return(nil, runtimeError("DB unavailable")).Once()
				f.db.EXPECT().WatcherRun(fixtureRunID).Return(f.s.run, nil).Once()
				_, err := f.s.reconcile()
				require.EqualError(t, err, "DB unavailable")
				return
			}
			if mode == "stale_pending" || mode == "stale_uncertain" {
				pending.Set("status", "pr_watching")
				if mode == "stale_uncertain" {
					objectOrEmpty(objectOrEmpty(pending.Get("metadata")).Get(deliveryKey)).Set("state", "uncertain")
				}
				f.db.EXPECT().MarkPRWatcherFixing(fixtureRunID, big.NewInt(45), mock.Anything).Return(nil, runtimeError("receipt refuses claim")).Once()
				f.db.EXPECT().WatcherRun(fixtureRunID).Return(fixtureAs[store.WatcherRun](pending), nil).Once()
				endRun(t, f, pending)
				return
			}
			f.db.EXPECT().MarkPRWatcherFixing(fixtureRunID, big.NewInt(45), mock.Anything).Return(fixtureAs[store.WatcherRun](pending), nil).Once()
			if mode == "process_loss" {
				// Goexit models loss of the caller without returning through
				// dispatch's error handler, just as Python's SystemExit does.
				f.h.EXPECT().ReviewValidation(fixtureMatch[*store.WatcherRun](pending), f.s.reality, []string{"key-777"}).Run(func(*store.WatcherRun, PRReality, []string) {
					require.Equal(t, "pending", objectOrEmpty(objectOrEmpty(pending.Get("metadata")).Get(deliveryKey)).Get("state"))
					runtime.Goexit()
				}).Return(fixtureDelivery(nil), nil).Once()
				exited := make(chan struct{})
				go func() { defer close(exited); _, _ = f.s.reconcile() }()
				<-exited
			} else {
				f.h.EXPECT().ReviewValidation(fixtureMatch[*store.WatcherRun](pending), f.s.reality, []string{"key-777"}).Return(fixtureDelivery(pyjson.O("submit", "sent")), nil).Once()
				f.db.EXPECT().MarkReviewCommentHandedOff(fixtureRunID, "key-777").Return(nil, errors.New("DB unavailable")).Once()
				_, err := f.s.reconcile()
				require.EqualError(t, err, "DB unavailable")
			}

			require.Equal(t, "pending", objectOrEmpty(objectOrEmpty(pending.Get("metadata")).Get(deliveryKey)).Get("state"))
			rearmed := pending.Copy()
			rearmed.Set("status", "pr_open")
			f.s = newReconcileState(fixtureAs[store.WatcherRun](rearmed), f.s.reality, f.db, f.h, f.n, f.s.stderr)
			blocked := endBlocked(f, "PR #45 has an unconfirmed PM handoff (review_validation); automatic resend is forbidden. Inspect the prior delivery/writer before explicitly recovering the DB receipt; changing the label or HEAD is not confirmation.", nil)
			endRun(t, f, blocked)
		})
	}
}
