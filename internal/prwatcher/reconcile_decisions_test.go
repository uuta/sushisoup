package prwatcher

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/prwatcher/internal/watcherrors"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func decisionFixture(t *testing.T) *ciTest {
	f := newCITest(t)
	fixtureSet(f.s.run, "pr_review_fix_rounds", 0)
	f.s.reality.CIGreen = true
	f.s.metadata = fixtureAs[store.WatcherMetadata](pyjson.O("pr_watcher", pyjson.O("ready_to_merge_entry_count", big.NewInt(0), "review_comments", pyjson.O("handed_off", []any{}))))
	return f
}
func decide(t *testing.T, f *ciTest, want *pyjson.Object) {
	t.Helper()
	row, stop, err := f.s.decisions()
	require.NoError(t, err)
	require.True(t, stop)
	requireFixture(t, want, row)
}

// reconcile_pr_run :3224-3244: claim/increment precedes delivery, only blocking keys are sent.
func TestDecisionsReviewFix(t *testing.T) {
	for _, kind := range []string{"validated", "changed_body", "mixed", "pm_confirmed", "legacy_rejected", "normalized", "not_delivered", "claim_refused"} {
		t.Run(kind, func(t *testing.T) {
			f := decisionFixture(t)
			row := reviewRow(111, "valid_must_fix", "unresolved")
			f.s.requiredReviewers = []string{"missing-reviewer"}
			if kind == "changed_body" {
				row.Set("comment_key", "111:new-body-hash")
			}
			if kind == "legacy_rejected" {
				row.Set("resolution_status", "rejected")
				f.s.rejectedBlocking = fixtureRows[store.ReviewComment]([]*pyjson.Object{row})
			}
			if kind == "pm_confirmed" {
				row.Set("initial_watcher_verdict", "needs_pm_validation")
				row.Set("pm_decision", "valid_must_fix")
			}
			if kind == "mixed" {
				f.s.validationFresh = fixtureRows[store.ReviewComment]([]*pyjson.Object{reviewRow(222, "needs_pm_validation", "unresolved")})
				f.s.escalated = fixtureRows[store.ReviewComment]([]*pyjson.Object{reviewRow(333, "needs_user_judgment", "needs_user_judgment")})
			}
			f.s.gateMustFix = fixtureRows[store.ReviewComment]([]*pyjson.Object{row})
			claimed := fixtureJSON(f.s.run).Copy()
			claimed.Set("status", "fixing")
			claimed.Set("pr_review_fix_rounds", 1)
			claim := f.db.EXPECT().MarkPRWatcherFixing(fixtureRunID(12), big.NewInt(45), mock.Anything).Run(func(_ string, _ *big.Int, v store.PRFields) {
				require.True(t, v.IncrementFixRounds)
				require.Equal(t, "pending", objectOrEmpty(fixtureJSON(v.Metadata).Get(deliveryKey)).Get("state"))
			})
			if kind == "claim_refused" {
				claimed.Set("status", "done")
				claim.Return(nil, runtimeError("race")).Once()
				f.db.EXPECT().WatcherRun(fixtureRunID(12)).Return(fixtureAs[store.WatcherRun](claimed), nil).Once()
				decide(t, f, claimed)
				return
			}
			claim.Return(fixtureAs[store.WatcherRun](claimed), nil).Once()
			var deliveryErr error
			if kind == "not_delivered" {
				deliveryErr = herdr.Failure(herdr.ClassAgentBlocked, "wait", pyjson.O())
			}
			f.h.EXPECT().ReviewFix(fixtureMatch[*store.WatcherRun](claimed), f.s.reality, []string{pyjson.Str(row.Get("comment_key"))}).Return(fixtureDelivery(pyjson.O()), deliveryErr).Once().NotBefore(claim.Call)
			var want *pyjson.Object
			if kind == "not_delivered" {
				// reconcile_pr_run :3235-3239, literal block reason.
				want = f.blocked("PR review fix round was recorded but its PM prompt was not sent; restore the pane and explicitly recover this attempt without granting another automatic fix round.", nil)
			} else {
				want = f.transition("fixing", func(md *pyjson.Object) {
					require.Equal(t, "delivered", objectOrEmpty(md.Get(deliveryKey)).Get("state"))
				})
			}
			decide(t, f, want)
			require.True(t, pyjson.Equal(1, claimed.Get("pr_review_fix_rounds")), "got %v", claimed.Get("pr_review_fix_rounds"))
		})
	}
}

// reconcile_pr_run :3246-3280: exact prefixes, each partition's [:20], and joins.
func TestDecisionsRoundCap(t *testing.T) {
	for _, kind := range []string{"unresolved", "divergent", "rejected_must_fix", "rejected_judgment", "all", "issue139"} {
		t.Run(kind, func(t *testing.T) {
			f := decisionFixture(t)
			fixtureSet(f.s.run, "pr_review_fix_rounds", 1)
			parts := []string{}
			if kind == "unresolved" || kind == "all" {
				f.s.mustFixUnresolved = fixtureRows[store.ReviewComment]([]*pyjson.Object{reviewRow(111, "valid_must_fix", "unresolved"), reviewRow(112, "valid_must_fix", "unresolved")})
				parts = append(parts, "valid must-fix PR review comments remain after the automated fix attempt: key-111, key-112")
			}
			if kind == "divergent" || kind == "all" || kind == "issue139" {
				f.s.divergent = []reviewDiscrepancy{{fixtureAs[store.ReviewComment](reviewRow(222, "valid_must_fix", "addressed")), "open thread"}, {fixtureAs[store.ReviewComment](reviewRow(223, "valid_must_fix", "addressed")), "no fix commit"}}
				parts = append(parts, "PR review comments recorded as addressed are contradicted by GitHub: key-222 (open thread); key-223 (no fix commit)")
			}
			if strings.HasPrefix(kind, "rejected") || kind == "all" {
				verdict := "valid_must_fix"
				if kind == "rejected_judgment" {
					verdict = "needs_user_judgment"
				}
				f.s.rejectedBlocking = fixtureRows[store.ReviewComment]([]*pyjson.Object{reviewRow(333, verdict, "rejected")})
				parts = append(parts, "PR review comments the watcher judged blocking were rejected by the PM without a fix; they must be addressed or escalated to a human: key-333 ("+verdict+")")
			}
			f.s.gateMustFix = fixtureRows[store.ReviewComment]([]*pyjson.Object{reviewRow(1, "valid_must_fix", "unresolved")})
			// Later gates must not override the cap.
			f.s.escalated = fixtureRows[store.ReviewComment]([]*pyjson.Object{reviewRow(9, "needs_user_judgment", "needs_user_judgment")})
			want := f.blocked(strings.Join(parts, " | "), nil)
			decide(t, f, want)
		})
	}
}

// reconcile_pr_run :3285-3310: Python strip, missing questions, escalated-before-unresolved order.
func TestDecisionsJudgmentAndStale(t *testing.T) {
	for _, kind := range []string{"judgment", "escalated", "stale", "judgment_before_stale"} {
		t.Run(kind, func(t *testing.T) {
			f := decisionFixture(t)
			reason := ""
			if kind != "stale" {
				row := reviewRow(111, "needs_user_judgment", "needs_user_judgment")
				row.Set("user_question", "\u0085 Should legacy behavior stay?\u3000")
				if kind == "judgment" {
					row.Set("user_question", nil)
				} else {
					f.s.escalated = fixtureRows[store.ReviewComment]([]*pyjson.Object{row})
				}
				blank := reviewRow(222, "needs_user_judgment", "unresolved")
				blank.Set("user_question", " \u0085\u3000")
				f.s.judgmentUnresolved = fixtureRows[store.ReviewComment]([]*pyjson.Object{blank})
				detail := "key-111: Should legacy behavior stay?; "
				if kind == "judgment" {
					f.s.judgmentUnresolved = fixtureRows[store.ReviewComment]([]*pyjson.Object{row, blank})
					detail = "key-111: concrete question is missing; "
				}
				reason = "PR review comments need user judgment before automated handling: " + detail + "key-222: concrete question is missing" + " Reply in the review thread. If automatic answer detection is unavailable (for example, a historical question without a recorded reply ID), resolve the thread after replying, then resume the run."
			}
			if kind == "stale" || kind == "judgment_before_stale" {
				f.s.validationStale = fixtureRows[store.ReviewComment]([]*pyjson.Object{reviewRow(333, "needs_pm_validation", "unresolved"), reviewRow(334, "needs_pm_validation", "unresolved")})
				if kind == "stale" {
					reason = "PR review comments were handed to the PM for validation, but the watcher was re-armed without a durable PM decision: key-333, key-334"
				}
			}
			f.s.validationFresh = fixtureRows[store.ReviewComment]([]*pyjson.Object{reviewRow(444, "needs_pm_validation", "unresolved")})
			decide(t, f, f.blocked(reason, nil))
		})
	}
}

// reconcile_pr_run :3317-3323: delivery -> stamp every key -> persist delivered receipt.
func TestDecisionsFreshHandoff(t *testing.T) {
	for _, kind := range []string{"inline", "top_level", "review_summary", "review_decision", "follow_up", "not_delivered", "stamp_error"} {
		t.Run(kind, func(t *testing.T) {
			f := decisionFixture(t)
			a, b := reviewRow(222, "needs_pm_validation", "unresolved"), reviewRow(111, "needs_pm_validation", "unresolved")
			switch kind {
			case "top_level":
				a.Set("source", "comment")
			case "review_summary":
				a.Set("source", "review_body")
			case "review_decision":
				a.Set("source", "review_decision")
			case "follow_up":
				a.Set("in_reply_to_id", big.NewInt(123))
			}
			f.s.validationFresh = fixtureRows[store.ReviewComment]([]*pyjson.Object{a, b})
			comments := objectOrEmpty(objectOrEmpty(fixtureJSON(f.s.metadata).Get("pr_watcher")).Get("review_comments"))
			comments.Set("handed_off", []any{"key-999", "key-111"})
			f.s.metadata.Watcher.ReviewComments.HandedOff = []string{"key-999", "key-111"}
			claim := f.claim(true)
			var deliveryErr error
			if kind == "not_delivered" {
				deliveryErr = herdr.Failure(herdr.ClassAgentBlocked, "wait", pyjson.O())
			}
			send := f.h.EXPECT().ReviewValidation(fixtureMatch[*store.WatcherRun](claim), f.s.reality, []string{"key-222", "key-111"}).Return(fixtureDelivery(pyjson.O()), deliveryErr).Once()
			stamps := []string{}
			if kind != "not_delivered" {
				for _, key := range []string{"key-222", "key-111"} {
					var err error
					if kind == "stamp_error" {
						err = errors.New("stamp failed")
					}
					f.db.EXPECT().MarkReviewCommentHandedOff(fixtureRunID(12), key).Run(func(_ string, k string) { stamps = append(stamps, k) }).Return(nil, err).Once().NotBefore(send)
					if kind == "stamp_error" {
						break
					}
				}
			}
			if kind == "stamp_error" {
				_, _, err := f.s.decisions()
				require.EqualError(t, err, "stamp failed")
				return
			}
			status := "fixing"
			if kind == "not_delivered" {
				status = "pr_watching"
			}
			want := f.transition(status, func(md *pyjson.Object) {
				if kind == "not_delivered" {
					require.Empty(t, stamps)
					require.Equal(t, []any{"key-999", "key-111"}, comments.Get("handed_off"))
				} else {
					require.Equal(t, []string{"key-222", "key-111"}, stamps)
					require.Equal(t, []string{"key-111", "key-222", "key-999"}, f.s.metadata.Watcher.ReviewComments.HandedOff)
					require.Equal(t, "delivered", objectOrEmpty(md.Get(deliveryKey)).Get("state"))
				}
			})
			decide(t, f, want)
		})
	}
}

// reconcile_pr_run :3339-3353: unverifiable addressed rows and awaiting decisions hold.
func TestDecisionsHold(t *testing.T) {
	for _, kind := range []string{"unverifiable", "awaiting"} {
		t.Run(kind, func(t *testing.T) {
			f := decisionFixture(t)
			out := &bytes.Buffer{}
			f.s.stderr = out
			if kind == "unverifiable" {
				f.s.unverifiable = []reviewDiscrepancy{{fixtureAs[store.ReviewComment](reviewRow(111, "valid_must_fix", "addressed")), "API unavailable"}, {fixtureAs[store.ReviewComment](reviewRow(222, "valid_optional", "addressed")), "no verifier"}}
			} else {
				f.s.awaitingDurableRecordKeys = map[string]bool{"key-111": true}
			}
			decide(t, f, f.transition("pr_watching", nil))
			if kind == "unverifiable" {
				require.Equal(t, "WARN: o/r#12 (PR #45) not advancing: key-111: API unavailable; key-222: no verifier\n", out.String())
			} else {
				require.Empty(t, out.String())
			}
		})
	}
}

// reconcile_pr_run :3196-3220, :3355-3386: configured reviewers, counters, committed-row notification.
func TestDecisionsReady(t *testing.T) {
	for _, tc := range []struct {
		name               string
		required, reviewed []string
		green              bool
		status             string
	}{
		{"missing", []string{"gemini-code-assist"}, nil, true, "pr_watching"},
		{"bot_login", []string{"gemini-code-assist"}, []string{"Gemini-Code-Assist[bot]"}, true, "ready_to_merge"},
		{"configured_bot", []string{" GEMINI-code-assist[BOT] "}, []string{"gemini-code-assist"}, true, "ready_to_merge"},
		{"case_insensitive", []string{"Octocat"}, []string{"octocat"}, true, "ready_to_merge"},
		{"none_required", nil, nil, true, "ready_to_merge"},
		{"second_missing", []string{"octocat", "gemini-code-assist"}, []string{"octocat"}, true, "pr_watching"},
		{"pending_ci", nil, nil, false, "pr_watching"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := decisionFixture(t)
			f.s.requiredReviewers, f.s.reality.ReviewedLogins, f.s.reality.CIGreen = tc.required, tc.reviewed, tc.green
			want := f.transition(tc.status, func(md *pyjson.Object) {
				count := int64(0)
				if tc.status == "ready_to_merge" {
					count = 1
				}
				require.Equal(t, big.NewInt(count), objectOrEmpty(md.Get("pr_watcher")).Get("ready_to_merge_entry_count"))
			})
			if tc.status == "ready_to_merge" {
				f.n.EXPECT().Ready(fixtureMatch[*store.WatcherRun](want), big.NewInt(1), 0).Return(true, nil).Once()
			}
			decide(t, f, want)
		})
	}
}

func TestDecisionsNonblocking(t *testing.T) {
	for _, kind := range []string{"invalid", "valid_optional", "addressed", "rejected", "legacy_rejected", "legacy_rejected_invalid"} {
		t.Run(kind, func(t *testing.T) {
			f := decisionFixture(t)
			n := 0
			row := reviewRow(111, "valid_optional", "unresolved")
			if kind == "invalid" || kind == "legacy_rejected_invalid" {
				row.Set("watcher_verdict", "invalid")
			}
			if kind == "invalid" || kind == "valid_optional" {
				f.s.unresolved = fixtureRows[store.ReviewComment]([]*pyjson.Object{row})
				n = 1
			} else if kind == "addressed" {
				row.Set("resolution_status", "addressed")
				f.s.addressedRows = fixtureRows[store.ReviewComment]([]*pyjson.Object{row})
			} else {
				row.Set("resolution_status", "rejected")
				f.s.rejectedRows = fixtureRows[store.ReviewComment]([]*pyjson.Object{row})
			}
			want := f.transition("ready_to_merge", nil)
			f.n.EXPECT().Ready(fixtureMatch[*store.WatcherRun](want), big.NewInt(1), n).Return(true, nil).Once()
			decide(t, f, want)
		})
	}
}

func TestDecisionsReadyCountAndFailures(t *testing.T) {
	for _, kind := range []string{"entry", "silent_while_sitting", "reentry", "error", "panic", "updated_not_ready", "updated_ready"} {
		t.Run(kind, func(t *testing.T) {
			f := decisionFixture(t)
			f.s.priorEntryCount = new(big.Int).Lsh(big.NewInt(1), 100)
			prior := new(big.Int).Set(f.s.priorEntryCount)
			if kind == "silent_while_sitting" {
				fixtureSet(f.s.run, "status", "ready_to_merge")
			}
			count := new(big.Int).Set(prior)
			if kind != "silent_while_sitting" {
				count.Add(count, big.NewInt(1))
			}
			if kind == "updated_ready" {
				f.s.reality.CIGreen = false
				count.Set(prior)
			}
			status := "ready_to_merge"
			if kind == "updated_not_ready" {
				status = "pr_watching"
			}
			out := &bytes.Buffer{}
			f.s.stderr = out
			committed := false
			want := fixtureJSON(f.s.run).Copy()
			want.Set("status", status)
			f.db.EXPECT().UpdatePRFields(fixtureRunID(12), mock.Anything).Run(func(_ string, v store.PRFields) {
				require.Equal(t, count, objectOrEmpty(fixtureJSON(v.Metadata).Get("pr_watcher")).Get("ready_to_merge_entry_count"))
				committed = true
			}).Return(fixtureAs[store.WatcherRun](want), nil).Once()
			if status == "ready_to_merge" {
				var err error
				if kind == "error" {
					err = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "notify failed")
				}
				f.n.EXPECT().Ready(fixtureMatch[*store.WatcherRun](want), count, 2).Run(func(rowTyped *store.WatcherRun, _ *big.Int, n int) {
					row := fixtureJSON(rowTyped)
					require.True(t, committed)
					requireFixture(t, want, row)
					if kind == "panic" {
						panic("notify panic")
					}
				}).Return(false, err).Once()
			}
			f.s.unresolved = fixtureRows[store.ReviewComment]([]*pyjson.Object{reviewRow(1, "valid_optional", "unresolved"), reviewRow(2, "invalid", "unresolved"), reviewRow(3, "needs_pm_validation", "unresolved")})
			decide(t, f, want)
			require.Equal(t, prior, f.s.priorEntryCount)
			if kind == "error" {
				require.Equal(t, "WARN: ready_to_merge Slack notify raised for o/r#12 (PR #45): RuntimeError: notify failed\n", out.String())
			} else if kind == "panic" {
				require.Equal(t, "WARN: ready_to_merge Slack notify raised for o/r#12 (PR #45): RuntimeError: notify panic\n", out.String())
			} else {
				require.Empty(t, out.String())
			}
		})
	}
}

// Every independently bounded reason partition must stop at 20, preserving order.
func TestDecisionsReasonLimits(t *testing.T) {
	for _, kind := range []string{"must_fix", "divergent", "rejected", "judgment", "stale", "unverifiable"} {
		t.Run(kind, func(t *testing.T) {
			f := decisionFixture(t)
			details := []string{}
			for i := 1; i <= 21; i++ {
				row := reviewRow(int64(i), "valid_must_fix", "unresolved")
				item := fmt.Sprintf("key-%d", i)
				switch kind {
				case "must_fix":
					f.s.mustFixUnresolved = append(f.s.mustFixUnresolved, fixtureAs[store.ReviewComment](row))
				case "divergent":
					f.s.divergent = append(f.s.divergent, reviewDiscrepancy{fixtureAs[store.ReviewComment](row), "open"})
					item += " (open)"
				case "rejected":
					f.s.rejectedBlocking = append(f.s.rejectedBlocking, fixtureAs[store.ReviewComment](row))
					item += " (valid_must_fix)"
				case "judgment":
					f.s.escalated = append(f.s.escalated, fixtureAs[store.ReviewComment](row))
					item += ": concrete question is missing"
				case "stale":
					f.s.validationStale = append(f.s.validationStale, fixtureAs[store.ReviewComment](row))
				case "unverifiable":
					f.s.unverifiable = append(f.s.unverifiable, reviewDiscrepancy{fixtureAs[store.ReviewComment](row), "API"})
					item += ": API"
				}
				if i <= 20 {
					details = append(details, item)
				}
			}
			prefix, join := "", ", "
			switch kind {
			case "must_fix":
				prefix = "valid must-fix PR review comments remain after the automated fix attempt: "
			case "divergent":
				prefix, join = "PR review comments recorded as addressed are contradicted by GitHub: ", "; "
			case "rejected":
				prefix = "PR review comments the watcher judged blocking were rejected by the PM without a fix; they must be addressed or escalated to a human: "
			case "judgment":
				prefix, join = "PR review comments need user judgment before automated handling: ", "; "
			case "stale":
				prefix = "PR review comments were handed to the PM for validation, but the watcher was re-armed without a durable PM decision: "
			case "unverifiable":
				prefix, join = "WARN: o/r#12 (PR #45) not advancing: ", "; "
			}
			if kind == "must_fix" || kind == "divergent" || kind == "rejected" {
				fixtureSet(f.s.run, "pr_review_fix_rounds", 1)
				f.s.gateMustFix = fixtureRows[store.ReviewComment]([]*pyjson.Object{reviewRow(1, "valid_must_fix", "unresolved")})
			}
			reason := prefix + strings.Join(details, join)
			if kind == "judgment" {
				reason += " Reply in the review thread. If automatic answer detection is unavailable (for example, a historical question without a recorded reply ID), resolve the thread after replying, then resume the run."
			}
			if kind == "unverifiable" {
				out := &bytes.Buffer{}
				f.s.stderr = out
				decide(t, f, f.transition("pr_watching", nil))
				require.Equal(t, reason+"\n", out.String())
			} else {
				decide(t, f, f.blocked(reason, nil))
			}
		})
	}
}

// A negative review round is invalid. The database column is an integer.
func TestDecisionsRoundValues(t *testing.T) {
	for _, value := range []int{-1, 1} {
		t.Run(pyjson.Str(value), func(t *testing.T) {
			f := decisionFixture(t)
			f.s.run.PRReviewFixRounds = value
			if value < 0 {
				_, _, err := f.s.decisions()
				require.Equal(t, "ValueError", watcherrors.Class(err))
				return
			}
			f.s.gateMustFix = fixtureRows[store.ReviewComment]([]*pyjson.Object{reviewRow(111, "valid_must_fix", "unresolved")})
			f.s.mustFixUnresolved = f.s.gateMustFix
			decide(t, f, f.blocked("valid must-fix PR review comments remain after the automated fix attempt: key-111", nil))
		})
	}
}

func TestDecisionsTransitionFailure(t *testing.T) {
	f := decisionFixture(t)
	f.db.EXPECT().UpdatePRFields(fixtureRunID(12), mock.Anything).Return(nil, errors.New("write failed")).Once()
	_, stop, err := f.s.decisions()
	require.True(t, stop)
	require.EqualError(t, err, "write failed")
	// No Ready expectation: notification requires a committed transition.
}

func TestDecisionsFreshClaimRefused(t *testing.T) {
	f := decisionFixture(t)
	f.s.validationFresh = fixtureRows[store.ReviewComment]([]*pyjson.Object{reviewRow(111, "needs_pm_validation", "unresolved")})
	durable := fixtureJSON(f.s.run).Copy()
	durable.Set("status", "done")
	f.db.EXPECT().MarkPRWatcherFixing(fixtureRunID(12), big.NewInt(45), mock.Anything).Return(nil, runtimeError("race")).Once()
	f.db.EXPECT().WatcherRun(fixtureRunID(12)).Return(fixtureAs[store.WatcherRun](durable), nil).Once()
	decide(t, f, durable)
}

func TestConfiguredPRReviewFixRounds(t *testing.T) {
	for _, maximum := range []int{0, 1, 3} {
		t.Run(fmt.Sprint(maximum), func(t *testing.T) {
			for rounds := 0; rounds <= maximum+1; rounds++ {
				f := decisionFixture(t)
				f.s.prReviewFixMaximum = maximum
				fixtureSet(f.s.run, "pr_review_fix_rounds", rounds)
				f.s.gateMustFix = fixtureRows[store.ReviewComment]([]*pyjson.Object{reviewRow(111, "valid_must_fix", "unresolved")})
				f.s.mustFixUnresolved = f.s.gateMustFix
				if rounds >= maximum {
					decide(t, f, f.blocked("valid must-fix PR review comments remain after the automated fix attempt: key-111", nil))
					require.Equal(t, "valid must-fix PR review comments remain after the automated fix attempt: key-111", fixtureJSON(f.s.metadata).Get("pr_review_fix_limit_reason"))
					continue
				}
				claimed := fixtureJSON(f.s.run).Copy()
				claimed.Set("status", "fixing")
				claimed.Set("pr_review_fix_rounds", rounds+1)
				f.db.EXPECT().MarkPRWatcherFixing(fixtureRunID(12), big.NewInt(45), mock.Anything).Run(func(_ string, _ *big.Int, fields store.PRFields) { require.True(t, fields.IncrementFixRounds) }).Return(fixtureAs[store.WatcherRun](claimed), nil).Once()
				f.h.EXPECT().ReviewFix(fixtureMatch[*store.WatcherRun](claimed), f.s.reality, []string{"key-111"}).Return(fixtureDelivery(pyjson.O()), nil).Once()
				decide(t, f, f.transition("fixing", nil))
			}
		})
	}
}
