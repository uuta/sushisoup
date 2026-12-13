package prwatcher

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func TestJudgmentReplyEndToEnd(t *testing.T) {
	for _, mode := range []string{"owner_answer", "question_only", "runner_rejection", "earlier_reply", "missing_question", "answer_already_delivered", "legacy_resolved"} {
		t.Run(mode, func(t *testing.T) {
			f := endFixture(t)
			original := ReviewComment{CommentID: "1", Body: "Is this speed acceptable?", Source: "inline", Author: "uuta"}
			question := ReviewComment{CommentID: "2", Body: "Which speed should we use?", Source: "inline", Author: "uuta", InReplyToID: big.NewInt(1)}
			answer := ReviewComment{CommentID: "3", Body: "Use 250ms.\nKeep the existing easing.", Source: "inline", Author: "uuta", InReplyToID: big.NewInt(1)}
			row := endComment(t, original, "needs_pm_validation", "needs_user_judgment")
			key := pyjson.Str(row.Get("comment_key"))
			row.Set("initial_watcher_verdict", "needs_pm_validation")
			row.Set("pm_decision", "needs_user_judgment")
			row.Set("user_question", question.Body)
			row.Set("user_question_reply_id", big.NewInt(2))
			row.Set("runner_reply_ids", []any{big.NewInt(2)})
			row.Set("handed_off_at", "earlier validation")
			f.s.reality.ReviewComments = []ReviewComment{original, question, answer}
			ids := []*big.Int{big.NewInt(1), big.NewInt(2), big.NewInt(3)}
			switch mode {
			case "question_only":
				f.s.reality.ReviewComments = f.s.reality.ReviewComments[:2]
				ids = ids[:2]
			case "runner_rejection":
				row.Set("runner_reply_ids", []any{big.NewInt(2), big.NewInt(3)})
			case "earlier_reply":
				ids = []*big.Int{big.NewInt(1), big.NewInt(3), big.NewInt(2)}
			case "missing_question":
				ids = []*big.Int{big.NewInt(1), big.NewInt(3)}
				f.s.reality.ReviewComments = []ReviewComment{original, answer}
			case "legacy_resolved":
				row.Set("user_question_reply_id", nil)
			case "answer_already_delivered":
				fixtureSet(f.s.run, "metadata", pyjson.O(deliveryKey, pyjson.O("state", "delivered", "kind", "review_validation", "keys", []any{key}, "judgment_reply_ids", []any{"3"})))
			}
			f.s.reality.ReviewThreads = []ReviewThread{{ThreadID: "thread", CommentIDs: ids, IsResolved: mode == "legacy_resolved"}}
			endRows(f, []*pyjson.Object{row}, []*pyjson.Object{row})
			if mode != "legacy_resolved" {
				f.s.commentValidator.(*MockCommentValidator).EXPECT().ValidateComment(original).Return("needs_pm_validation", nil).Once()
			}
			verdict := "needs_pm_validation"
			if mode == "legacy_resolved" {
				verdict = "invalid"
			}
			endUpsert(f, original, verdict, row)
			if mode == "owner_answer" || mode == "legacy_resolved" {
				// Prepare the expected enriched handoff, then exercise the complete
				// reconciliation pipeline against the still-open GitHub thread.
				f.s.collectJudgmentReplies(fixtureRows[store.ReviewComment]([]*pyjson.Object{row}))
				prompt, err := testPrompts().BuildValidation(f.s.run, f.s.reality, []string{key})
				require.NoError(t, err)
				require.Contains(t, prompt, answer.Body)
				require.Contains(t, prompt, "resolve the matching thread")
				endDelivery(t, f, "review_validation", []string{key}, nil, nil, "3")
				want := endTransition(f, "fixing", func(md *pyjson.Object) {
					receipt := objectOrEmpty(md.Get(deliveryKey))
					require.Equal(t, []any{"3"}, receipt.Get("judgment_reply_ids"))
				})
				endRun(t, f, want)
				// PM's confirmed must-fix is re-armed later. Its fix prompt must
				// retain the full answer, even though the row is no longer escalated.
				f.s.run = fixtureAs[store.WatcherRun](want)
				row.Set("resolution_status", "unresolved")
				row.Set("pm_decision", "valid_must_fix")
				f.s.collectJudgmentReplies(fixtureRows[store.ReviewComment]([]*pyjson.Object{row}))
				fix, err := testPrompts().BuildFix(fixtureAs[store.WatcherRun](want), f.s.reality, []string{key})
				require.NoError(t, err)
				require.Contains(t, fix, answer.Body)
				// Re-arm and exercise the actual next fix handoff, including
				// receipt persistence, rather than only formatting a prompt.
				rearmed := want.Copy()
				rearmed.Set("status", "pr_open")
				f.s = newReconcileState(fixtureAs[store.WatcherRun](rearmed), f.s.reality, f.db, f.h, f.n, f.s.stderr)
				f.s.collectJudgmentReplies(fixtureRows[store.ReviewComment]([]*pyjson.Object{row}))
				endRows(f, []*pyjson.Object{row}, []*pyjson.Object{row})
				endUpsert(f, original, verdict, row)
				endDelivery(t, f, "review_fix", []string{key}, nil, nil, "3")
				fixed := endTransition(f, "fixing", func(md *pyjson.Object) {
					require.Equal(t, []any{"3"}, objectOrEmpty(md.Get(deliveryKey)).Get("judgment_reply_ids"))
				})
				endRun(t, f, fixed)
				fix, err = testPrompts().BuildFix(fixtureAs[store.WatcherRun](fixed), f.s.reality, []string{key})
				require.NoError(t, err)
				require.Contains(t, fix, answer.Body)
				// A later CI handoff can replace the latest delivery receipt;
				// accepted answer IDs remain available for the same stable key.
				fixedMetadata := objectOrEmpty(fixed.Get("metadata"))
				require.Equal(t, []any{"3"}, objectOrEmpty(fixedMetadata.Get(acceptedJudgmentsKey)).Get(key))
				fixedMetadata.Set(deliveryKey, pyjson.O("state", "delivered", "kind", "ci_classification", "keys", []any{"check-key"}))
				f.s.run = fixtureAs[store.WatcherRun](fixed)
				f.s.reality.ReviewThreads[0].IsResolved = false
				f.s.collectJudgmentReplies(fixtureRows[store.ReviewComment]([]*pyjson.Object{row}))
				fix, err = testPrompts().BuildFix(fixtureAs[store.WatcherRun](fixed), f.s.reality, []string{key})
				require.NoError(t, err)
				require.Contains(t, fix, answer.Body)
				return
			}
			reason := "PR review comments need user judgment before automated handling: " + key + ": " + question.Body +
				" Reply in the review thread. If automatic answer detection is unavailable (for example, a historical question without a recorded reply ID), resolve the thread after replying, then resume the run."
			if mode == "answer_already_delivered" {
				reason = "PR review comments were handed to the PM for validation, but the watcher was re-armed without a durable PM decision: " + key
			}
			endRun(t, f, endBlocked(f, reason, nil))
		})
	}
}

func TestJudgmentThreadEvidenceRequired(t *testing.T) {
	for _, mode := range []string{"unavailable", "other_thread", "blank_answer"} {
		t.Run(mode, func(t *testing.T) {
			f := endFixture(t)
			row := reviewRow(1, "needs_pm_validation", "needs_user_judgment")
			row.Set("user_question_reply_id", 2)
			row.Set("runner_reply_ids", []any{2})
			answer := ReviewComment{CommentID: "3", Body: "use 250ms", Source: "inline", Author: "proxy"}
			f.s.reality.ReviewComments = []ReviewComment{answer}
			f.s.reality.ReviewThreads = []ReviewThread{{CommentIDs: []*big.Int{big.NewInt(1), big.NewInt(2), big.NewInt(3)}}}
			switch mode {
			case "unavailable":
				f.s.reality.ReviewThreadsError = "GitHub unavailable"
			case "other_thread":
				f.s.reality.ReviewThreads[0].CommentIDs = f.s.reality.ReviewThreads[0].CommentIDs[:2]
			case "blank_answer":
				f.s.reality.ReviewComments[0].Body = " \n "
			}
			f.s.collectJudgmentReplies(fixtureRows[store.ReviewComment]([]*pyjson.Object{row}))
			require.Empty(t, f.s.reality.ReviewJudgments)
		})
	}
}

func TestAcceptedLegacyAnswerIsBoundToCommentAndQuestion(t *testing.T) {
	for _, mode := range []string{"other_comment", "new_question", "unconfirmed_delivery"} {
		t.Run(mode, func(t *testing.T) {
			f := endFixture(t)
			row := reviewRow(1, "needs_pm_validation", "unresolved")
			row.Set("pm_decision", "valid_must_fix")
			key := pyjson.Str(row.Get("comment_key"))
			receipt := pyjson.O("state", "delivered", "kind", "review_validation", "keys", []any{key}, "judgment_reply_ids", []any{"3"})
			f.s.reality.ReviewComments = []ReviewComment{{CommentID: "3", Source: "inline", Body: "old answer"}}
			f.s.reality.ReviewThreads = []ReviewThread{{CommentIDs: []*big.Int{big.NewInt(1), big.NewInt(3), big.NewInt(5)}}}
			switch mode {
			case "other_comment":
				receipt.Set("keys", []any{"other-key"})
			case "new_question":
				row.Set("user_question_reply_id", 5)
			case "unconfirmed_delivery":
				receipt.Set("state", "pending")
			}
			fixtureSet(f.s.run, "metadata", pyjson.O(deliveryKey, receipt))
			f.s.collectJudgmentReplies(fixtureRows[store.ReviewComment]([]*pyjson.Object{row}))
			require.Empty(t, f.s.reality.ReviewJudgments)
		})
	}
}
