package prwatcher

import (
	"bytes"
	"errors"
	"math/big"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func reconcileRun() *pyjson.Object {
	return pyjson.O("repository_full_name", "o/r", "github_issue_number", 12, "pr_number", 45, "branch_name", "feat/12", "status", "pr_watching", "metadata", pyjson.O("orchestration_generation", "g"))
}
func reconcileReality() PRReality {
	return PRReality{Exists: true, PRNumber: "45", HeadBranch: "feat/12", HeadSHA: "abc"}
}

// reconcile_pr_run._dispatch: every kind has the same claim-before-send funnel.
func TestDispatchFunnel(t *testing.T) {
	for _, kind := range []string{"review_validation", "review_fix", "ci_classification", "ci_fix", "conflict"} {
		for _, outcome := range []string{"claim_refused", "not_attempted", "legacy", "missing", "replaced", "uncertain", "builder_error", "generic_error", "panic", "success"} {
			t.Run(kind+"/"+outcome, func(t *testing.T) {
				db, h, n := NewMockStore(t), NewMockHandoffs(t), NewMockNotifier(t)
				run := reconcileRun()
				current := run.Copy()
				current.Set("status", "fixing")
				md := &store.WatcherMetadata{FixLimitReason: pointer("caller-owned")}
				s := newReconcileState(fixtureAs[store.WatcherRun](run), reconcileReality(), db, h, n, &bytes.Buffer{})
				claimed := false
				claim := db.EXPECT().MarkPRWatcherFixing(fixtureRunID, mock.Anything, mock.Anything).Run(func(_ string, _ *big.Int, f store.PRFields) {
					require.True(t, f.IncrementFixRounds)
					require.True(t, pyjson.Equal(fixtureJSON(f.Metadata).Get(deliveryKey), pyjson.O("kind", kind, "state", "pending", "keys", []any{"k"}, "pr_number", 45, "head_sha", "abc", "orchestration_generation", "g")))
					claimed = true
				})
				if outcome == "claim_refused" {
					current.Set("status", "done")
					claim.Return(nil, runtimeError("stale")).Once()
					db.EXPECT().WatcherRun(fixtureRunID).Return(fixtureAs[store.WatcherRun](current), nil)
				} else {
					claim.Return(fixtureAs[store.WatcherRun](current), nil).Once()
					var err error
					evidence := pyjson.O("submit", "evidence")
					switch outcome {
					case "not_attempted":
						err = herdr.Failure(herdr.ClassAgentBlocked, "wait", evidence)
					case "legacy":
						err = herdr.Failure(herdr.ClassLegacyIdentity, "wait", evidence)
					case "missing":
						err = herdr.Failure(herdr.ClassMissingAgent, "wait", evidence)
					case "replaced":
						err = herdr.Failure(herdr.ClassReplacedAgent, "wait", evidence)
					case "uncertain":
						err = herdr.Failure(herdr.ClassDeliveryUncertain, "wait", evidence)
					case "builder_error":
						err = reviewprotocol.NewError(reviewprotocol.ClassValueError, "builder failed")
					case "generic_error":
						err = errors.New("unknown failure")
					}
					method := map[string]string{"review_validation": "ReviewValidation", "review_fix": "ReviewFix", "ci_classification": "CIClassification", "ci_fix": "CIFix", "conflict": "Conflict"}[kind]
					args := []any{fixtureMatch[*store.WatcherRun](current), s.reality}
					if kind != "conflict" {
						args = append(args, []string{"k"})
					}
					call := h.On(method, args...).Run(func(mock.Arguments) {
						require.True(t, claimed)
						if outcome == "panic" {
							panic("builder panic")
						}
					})
					call.Return(fixtureDelivery(evidence), err).Once()
					if outcome != "success" && outcome != "not_attempted" {
						blocked := current.Copy()
						blocked.Set("status", "blocked")
						class := map[string]string{"uncertain": "DeliveryUncertain", "builder_error": "ValueError", "generic_error": "*errors.errorString", "panic": "RuntimeError"}[outcome]
						reason := "PR #45 " + kind + " delivery is uncertain (" + class + "); do not automatically resend. Confirm whether the PM accepted the prompt and whether its writer is still active before explicitly recovering the receipt."
						if outcome == "legacy" || outcome == "missing" || outcome == "replaced" {
							code := map[string]string{"legacy": "legacy_run", "missing": "missing_agent", "replaced": "replaced_agent"}[outcome]
							action := "Inspect the stored identity and live dedicated session manually; do not restart, adopt or prompt a replacement."
							if outcome == "legacy" {
								action = "Finish or cancel the legacy Engineer run manually; do not adopt it."
							}
							reason = "PR #45 " + kind + " delivery stopped (" + code + "): wait. Stored Herdr identity: {'session': None, 'workspace_id': None, 'pane_id': None, 'agent_name': None, 'terminal_id': None}. " + action
						}
						write := db.EXPECT().MarkBlocked(fixtureRunID, reason, mock.MatchedBy(func(v *store.WatcherMetadata) bool { return v == md }), []string{"fixing"}).Return(fixtureAs[store.WatcherRun](blocked), nil).Once()
						comment := n.EXPECT().Comment(fixtureMatch[*store.WatcherRun](blocked), reason).Return(nil).Once().NotBefore(write)
						n.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](blocked), true).Return(nil).Once().NotBefore(comment)
					}
				}
				delivered, stop, err := s.dispatch(kind, []string{"k"}, md, true)
				require.NoError(t, err)
				receipt := objectOrEmpty(fixtureJSON(md).Get(deliveryKey))
				switch outcome {
				case "success":
					require.True(t, delivered)
					require.False(t, stop)
					require.Equal(t, "delivered", receipt.Get("state"))
					require.Equal(t, "evidence", receipt.Get("submit"))
					require.Equal(t, "caller-owned", valueOrZero(md.FixLimitReason))
				case "not_attempted":
					require.False(t, delivered)
					require.False(t, stop)
					require.Equal(t, "not_attempted", receipt.Get("state"))
					require.Equal(t, "blocked", receipt.Get("terminal_error"))
					require.Equal(t, "wait", receipt.Get("reason"))
					require.Equal(t, "evidence", receipt.Get("submit"))
				case "claim_refused":
					require.True(t, stop)
					h.AssertNotCalled(t, "Conflict", mock.Anything, mock.Anything)
				default:
					require.True(t, stop)
					if outcome == "legacy" || outcome == "missing" || outcome == "replaced" {
						require.Equal(t, "not_attempted", receipt.Get("state"))
						require.Equal(t, []string{"session", "workspace_id", "pane_id", "agent_name", "terminal_id"}, objectOrEmpty(receipt.Get("identity")).Keys())
					} else {
						require.Equal(t, "uncertain", receipt.Get("state"))
					}
				}
			})
		}
	}
}

// reconcile_pr_run structural reasons and metadata at :2251-2292.
func TestStructuralStep(t *testing.T) {
	for _, tc := range []struct {
		name, reason     string
		change           func(*pyjson.Object, *PRReality)
		verified, closed bool
	}{
		{"missing_pr", "PR #45 does not exist on GitHub", func(_ *pyjson.Object, r *PRReality) { r.Exists = false }, false, false},
		{"wrong_pr", "GitHub returned PR #46; expected #45", func(_ *pyjson.Object, r *PRReality) { r.PRNumber = "46" }, false, false},
		{"head_branch", "PR #45 head branch 'feat/other' does not match 'feat/12'", func(_ *pyjson.Object, r *PRReality) { r.HeadBranch = "feat/other" }, false, false},
		{"closed", "PR #45 is closed without being merged", func(_ *pyjson.Object, r *PRReality) { r.Closed = true }, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, n := NewMockStore(t), NewMockNotifier(t)
			run := reconcileRun()
			r := reconcileReality()
			tc.change(run, &r)
			run.Set("metadata", pyjson.O("pr_watcher", pyjson.O("ready_to_merge_entry_count", 7)))
			row := run.Copy()
			row.Set("status", "blocked")
			watcher := pyjson.O("verified", tc.verified)
			if tc.closed {
				watcher.Set("closed", true)
			}
			watcher.Set("ready_to_merge_entry_count", 7)
			write := db.EXPECT().MarkBlocked(fixtureRunID, tc.reason, fixturePredicate[*store.WatcherMetadata](func(md *pyjson.Object) bool { return pyjson.Equal(md, pyjson.O("pr_watcher", watcher)) }), []string{"pr_watching"}).Return(fixtureAs[store.WatcherRun](row), nil).Once()
			comment := n.EXPECT().Comment(fixtureMatch[*store.WatcherRun](row), tc.reason).Return(nil).Once().NotBefore(write)
			n.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](row), true).Return(nil).Once().NotBefore(comment)
			s := newReconcileState(fixtureAs[store.WatcherRun](run), r, db, nil, n, &bytes.Buffer{})
			got, stop, e := s.structural()
			require.NoError(t, e)
			require.True(t, stop)
			requireFixture(t, row, got)
		})
	}
}

func TestFallsThroughSteps(t *testing.T) {
	// Later review/CI decisions (Parts 11-13) must have no writes so far.
	for _, tc := range []string{"green", "pending_ci", "review_comment", "must_fix_cap", "unmerged_no_cleanup", "nonblocked_no_comment"} {
		t.Run(tc, func(t *testing.T) {
			db, n := NewMockStore(t), NewMockNotifier(t)
			run := reconcileRun()
			r := reconcileReality()
			if tc == "green" {
				r.CIGreen = true
			}
			if tc == "review_comment" || tc == "must_fix_cap" {
				r.MustFixReviewComments = true
				r.ReviewComments = []ReviewComment{{Body: "must fix"}}
			}
			s := newReconcileState(fixtureAs[store.WatcherRun](run), r, db, nil, n, &bytes.Buffer{})
			for _, step := range []func() (*store.WatcherRun, bool, error){s.structural, s.merged, s.receipts} {
				row, stop, e := step()
				require.NoError(t, e)
				require.False(t, stop)
				requireFixture(t, run, row)
			}
		})
	}
}

func TestMergedStep(t *testing.T) {
	for _, outcome := range []string{"success", "incomplete", "error", "panic", "stale"} {
		t.Run(outcome, func(t *testing.T) {
			db, n := NewMockStore(t), NewMockNotifier(t)
			run := reconcileRun()
			r := reconcileReality()
			r.Merged = true
			r.Closed = true
			// Merged wins over pending receipts and user-judgment/reconciliation data.
			run.Set("metadata", pyjson.O(deliveryKey, pyjson.O("state", "pending"), "pr_watcher", pyjson.O("ready_to_merge_entry_count", 7)))
			row := run.Copy()
			row.Set("status", "done")
			var buf bytes.Buffer
			write := db.EXPECT().MarkDone(fixtureRunID, fixturePredicate[*store.WatcherMetadata](func(md *pyjson.Object) bool {
				return pyjson.Equal(md, pyjson.O("pr_watcher", pyjson.O("verified", true, "merged", true)))
			}), []string{"pr_watching"}).Once()
			if outcome == "stale" {
				write.Return(nil, runtimeError("stale"))
				db.EXPECT().WatcherRun(fixtureRunID).Return(fixtureAs[store.WatcherRun](row), nil).Once()
			} else {
				write.Return(fixtureAs[store.WatcherRun](row), nil)
				call := n.EXPECT().Done(fixtureMatch[*store.WatcherRun](run)).Once().NotBefore(write)
				switch outcome {
				case "success":
					call.Return(true, nil)
				case "incomplete":
					call.Return(false, nil)
				case "error":
					call.Return(false, runtimeError("gh exploded"))
				case "panic":
					call.Run(func(mock.Arguments) { panic("gh exploded") }).Return(false, nil)
				}
			}
			s := newReconcileState(fixtureAs[store.WatcherRun](run), r, db, nil, n, &buf)
			got, e := s.reconcile()
			require.NoError(t, e)
			requireFixture(t, row, got)
			switch outcome {
			case "incomplete":
				require.Equal(t, "WARN: done GitHub cleanup incomplete for o/r#12; the issue may still be open or labeled\n", buf.String())
			case "error", "panic":
				require.Equal(t, "WARN: done GitHub cleanup raised for o/r#12: RuntimeError: gh exploded\n", buf.String())
			default:
				require.Empty(t, buf.String())
			}
		})
	}
}

func TestReceiptStep(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		receipt              any
		reason               string
		alreadyBlocked, stop bool
	}{
		{"pending", pyjson.O("state", "pending", "kind", "ci_fix"), "PR #45 has an unconfirmed PM handoff (ci_fix); automatic resend is forbidden. Inspect the prior delivery/writer before explicitly recovering the DB receipt; changing the label or HEAD is not confirmation.", false, true},
		{"uncertain", pyjson.O("state", "uncertain"), "PR #45 has an unconfirmed PM handoff (unknown); automatic resend is forbidden. Inspect the prior delivery/writer before explicitly recovering the DB receipt; changing the label or HEAD is not confirmation.", false, true},
		{"inspection", pyjson.O("state", "delivered", "inspection_blocker", "inspect"), "inspect; prompt already delivered. Inspect the dialog; automatic resend is forbidden. Explicitly recover the receipt after inspection.", false, true},
		{"terminal", pyjson.O("state", "not_attempted", "terminal_error", "missing_agent", "reason", "gone", "identity", pyjson.O("session", nil)), "Engineer delivery stopped (missing_agent): gone. Stored Herdr identity: {'session': None}. Inspect/finish the original Engineer manually; do not adopt or restart a replacement.", false, true},
		{"saved_reason", pyjson.O("state", "not_attempted", "terminal_error", "replaced_agent", "block_reason", "saved"), "saved", false, true},
		{"already_blocked", pyjson.O("state", "not_attempted", "terminal_error", "legacy_run"), "", true, true},
		{"nonterminal", pyjson.O("state", "not_attempted", "terminal_error", "blocked"), "", false, false},
		{"delivered", pyjson.O("state", "delivered"), "", false, false},
		{"malformed", []any{"pending"}, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, n := NewMockStore(t), NewMockNotifier(t)
			run := reconcileRun()
			run.Set("metadata", pyjson.O(deliveryKey, tc.receipt))
			if tc.alreadyBlocked {
				run.Set("status", "blocked")
			}
			row := run
			if tc.reason != "" {
				row = run.Copy()
				row.Set("status", "blocked")
				write := db.EXPECT().MarkBlocked(fixtureRunID, tc.reason, fixturePredicate[*store.WatcherMetadata](func(md *pyjson.Object) bool { return pyjson.Equal(md, pyjson.O(deliveryKey, tc.receipt)) }), []string{"pr_watching"}).Return(fixtureAs[store.WatcherRun](row), nil).Once()
				comment := n.EXPECT().Comment(fixtureMatch[*store.WatcherRun](row), tc.reason).Return(nil).Once().NotBefore(write)
				n.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](row), true).Return(nil).Once().NotBefore(comment)
			}
			s := newReconcileState(fixtureAs[store.WatcherRun](run), reconcileReality(), db, nil, n, &bytes.Buffer{})
			got, stop, e := s.receipts()
			require.NoError(t, e)
			require.Equal(t, tc.stop, stop)
			requireFixture(t, row, got)
		})
	}
}

// _blocked refuses stale effects: an already-blocked durable row gets Slack
// marker retry only; done/cancelled rows get neither side channel.
func TestBlockedStalePass(t *testing.T) {
	for _, status := range []string{"blocked", "done", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			db, n := NewMockStore(t), NewMockNotifier(t)
			run := reconcileRun()
			row := run.Copy()
			row.Set("status", status)
			db.EXPECT().MarkBlocked(fixtureRunID, "why", mock.Anything, []string{"pr_watching"}).Return(nil, runtimeError("stale")).Once()
			db.EXPECT().WatcherRun(fixtureRunID).Return(fixtureAs[store.WatcherRun](row), nil).Once()
			if status == "blocked" {
				n.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](row), true).Return(nil).Once()
			}
			s := newReconcileState(fixtureAs[store.WatcherRun](run), reconcileReality(), db, nil, n, &bytes.Buffer{})
			got, e := s.blocked("why", fixtureAs[store.WatcherMetadata](pyjson.O()))
			require.NoError(t, e)
			requireFixture(t, row, got)
		})
	}
}

func TestBlockedNotificationFailures(t *testing.T) {
	for _, entering := range []bool{true, false} {
		for _, kind := range []string{"comment_error", "comment_panic", "slack_error", "slack_panic", "success"} {
			t.Run(kind+"/"+pyjson.Str(entering), func(t *testing.T) {
				db, n := NewMockStore(t), NewMockNotifier(t)
				run := reconcileRun()
				if !entering {
					run.Set("status", "blocked")
				}
				row := run.Copy()
				row.Set("status", "blocked")
				write := db.EXPECT().MarkBlocked(fixtureRunID, "caller reason", mock.Anything, []string{pyjson.Str(run.Get("status"))}).Return(fixtureAs[store.WatcherRun](row), nil).Once()
				comment := n.EXPECT().Comment(fixtureMatch[*store.WatcherRun](row), "caller reason").Return(nil).Once().NotBefore(write)
				slack := n.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](row), entering).Return(nil).Once().NotBefore(comment)
				switch kind {
				case "comment_error":
					comment.Return(runtimeError("gh exploded"))
				case "comment_panic":
					comment.Run(func(mock.Arguments) { panic("gh exploded") })
				case "slack_error":
					slack.Return(runtimeError("slack exploded"))
				case "slack_panic":
					slack.Run(func(mock.Arguments) { panic("slack exploded") })
				}
				var buf bytes.Buffer
				s := newReconcileState(fixtureAs[store.WatcherRun](run), reconcileReality(), db, nil, n, &buf)
				got, e := s.blocked("caller reason", fixtureAs[store.WatcherMetadata](pyjson.O()))
				require.NoError(t, e)
				requireFixture(t, row, got)
				switch kind {
				case "comment_error", "comment_panic":
					require.Equal(t, "WARN: blocked GitHub notification raised for o/r#12: RuntimeError: gh exploded\n", buf.String())
				case "slack_error", "slack_panic":
					require.Equal(t, "WARN: blocked Slack notification raised for o/r#12: RuntimeError: slack exploded\n", buf.String())
				default:
					require.Empty(t, buf.String())
				}
			})
		}
	}
}

func TestGuardedUpdateDispatch(t *testing.T) {
	for _, tc := range []struct{ source, target, method string }{
		{"pr_watching", "blocked", "blocked"}, {"pr_watching", "done", "done"}, {"pr_watching", "fixing", "claim"}, {"fixing", "fixing", "fields"}, {"pr_open", "pr_watching", "fields"},
	} {
		t.Run(tc.source+"/"+tc.target, func(t *testing.T) {
			db := NewMockStore(t)
			run := reconcileRun()
			run.Set("status", tc.source)
			row := run.Copy()
			row.Set("status", tc.target)
			md := pyjson.O("m", 1)
			reason := ""
			check := mock.MatchedBy(func(f store.PRFields) bool {
				requireFixture(t, md, f.Metadata)
				require.True(t, f.IncrementFixRounds)
				require.True(t, f.ClearLease)
				require.Equal(t, &reason, f.BlockReason)
				if tc.method == "fields" {
					require.Equal(t, []string{tc.source}, f.AllowedFromStatuses)
					require.Equal(t, 45, *f.PRNumber)
					if tc.target == "fixing" {
						require.Nil(t, f.Status)
					} else {
						require.Equal(t, tc.target, *f.Status)
					}
				}
				return true
			})
			switch tc.method {
			case "blocked":
				db.EXPECT().MarkBlocked(fixtureRunID, "PR watcher blocked without a reason", fixtureMatch[*store.WatcherMetadata](md), []string{tc.source}).Return(fixtureAs[store.WatcherRun](row), nil).Once()
			case "done":
				db.EXPECT().MarkDone(fixtureRunID, fixtureMatch[*store.WatcherMetadata](md), []string{tc.source}).Return(fixtureAs[store.WatcherRun](row), nil).Once()
			case "claim":
				db.EXPECT().MarkPRWatcherFixing(fixtureRunID, mock.MatchedBy(func(v any) bool { return pyjson.Equal(v, 45) }), check).Return(fixtureAs[store.WatcherRun](row), nil).Once()
			case "fields":
				db.EXPECT().UpdatePRFields(fixtureRunID, check).Return(fixtureAs[store.WatcherRun](row), nil).Once()
			}
			s := newReconcileState(fixtureAs[store.WatcherRun](run), reconcileReality(), db, nil, nil, &bytes.Buffer{})
			got, applied, e := s.guardedUpdate(tc.target, fixtureAs[store.WatcherMetadata](md), true, &reason, true)
			require.NoError(t, e)
			require.True(t, applied)
			requireFixture(t, row, got)
		})
	}
}
func TestGuardedUpdateErrors(t *testing.T) {
	for _, tc := range []struct {
		name, source, target, durable, receipt string
		writeErr, readErr                      error
		refused                                bool
	}{
		{name: "unchanged_reraises", source: "pr_open", target: "fixing", durable: "pr_open", writeErr: runtimeError("claim failed")},
		{name: "pending_refuses", source: "pr_open", target: "fixing", durable: "pr_open", receipt: "pending", writeErr: runtimeError("claim failed"), refused: true},
		{name: "uncertain_refuses", source: "pr_open", target: "fixing", durable: "pr_open", receipt: "uncertain", writeErr: herdr.Failure(herdr.ClassMissingAgent, "claim failed", nil), refused: true},
		{name: "fixing_same_status_reraises", source: "fixing", target: "fixing", durable: "fixing", receipt: "pending", writeErr: runtimeError("write failed")},
		{name: "different_status_refuses", source: "pr_open", target: "fixing", durable: "done", writeErr: reviewprotocol.NewError(reviewprotocol.ClassAgentRunNotFound, "gone"), refused: true},
		{name: "read_failure_escapes", source: "pr_open", target: "fixing", writeErr: runtimeError("claim failed"), readErr: reviewprotocol.NewError(reviewprotocol.ClassOperationalError, "read failed")},
		{name: "driver_error_escapes", source: "pr_open", target: "fixing", writeErr: reviewprotocol.NewError(reviewprotocol.ClassOperationalError, "write failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := NewMockStore(t)
			run := reconcileRun()
			run.Set("status", tc.source)
			durable := run.Copy()
			durable.Set("status", tc.durable)
			durable.Set("metadata", pyjson.O(deliveryKey, pyjson.O("state", tc.receipt)))
			if tc.source == "fixing" {
				db.EXPECT().UpdatePRFields(fixtureRunID, mock.Anything).Return(nil, tc.writeErr).Once()
			} else {
				db.EXPECT().MarkPRWatcherFixing(fixtureRunID, mock.Anything, mock.Anything).Return(nil, tc.writeErr).Once()
			}
			if runtimeFamily(tc.writeErr) {
				db.EXPECT().WatcherRun(fixtureRunID).Return(fixtureAs[store.WatcherRun](durable), tc.readErr).Once()
			}
			s := newReconcileState(fixtureAs[store.WatcherRun](run), reconcileReality(), db, nil, nil, &bytes.Buffer{})
			got, applied, e := s.guardedUpdate(tc.target, fixtureAs[store.WatcherMetadata](pyjson.O()), false, nil, false)
			require.False(t, applied)
			if tc.refused {
				require.NoError(t, e)
				requireFixture(t, durable, got)
			} else if tc.readErr != nil {
				require.ErrorIs(t, e, tc.readErr)
			} else {
				require.ErrorIs(t, e, tc.writeErr)
			}
		})
	}
}
func TestRefreshCurrentRun(t *testing.T) {
	for _, class := range []string{"", "AttributeError", "RuntimeError", "AgentRunNotFound", "MissingAgent", "OperationalError", "ValueError"} {
		t.Run(class, func(t *testing.T) {
			db := NewMockStore(t)
			run := reconcileRun()
			row := run.Copy()
			row.Set("status", "done")
			var err error
			if class != "" {
				err = reviewprotocol.NewError(reviewprotocol.Class(class), "read failed")
			}
			if class == "MissingAgent" {
				err = herdr.Failure(reviewprotocol.Class(class), "missing", nil)
			}
			db.EXPECT().WatcherRun(fixtureRunID).Return(fixtureAs[store.WatcherRun](row), err).Once()
			s := newReconcileState(fixtureAs[store.WatcherRun](run), reconcileReality(), db, nil, nil, &bytes.Buffer{})
			got, e := s.refreshCurrentRun()
			if class == "OperationalError" || class == "ValueError" {
				require.ErrorIs(t, e, err)
				requireFixture(t, run, s.current)
			} else {
				require.NoError(t, e)
				if class == "" {
					requireFixture(t, row, got)
				} else {
					requireFixture(t, run, got)
				}
			}
		})
	}
}
func TestFixingDeliveredInspectionBlocker(t *testing.T) {
	db, n := NewMockStore(t), NewMockNotifier(t)
	run := reconcileRun()
	md := pyjson.O(deliveryKey, pyjson.O("state", "delivered", "inspection_blocker", "dialog"))
	row := run.Copy()
	row.Set("status", "blocked")
	reason := "dialog; prompt delivered. Inspect the dialog; do not resend or blindly answer it."
	db.EXPECT().MarkBlocked(fixtureRunID, reason, fixtureMatch[*store.WatcherMetadata](md), []string{"pr_watching"}).Return(fixtureAs[store.WatcherRun](row), nil).Once()
	n.EXPECT().Comment(fixtureMatch[*store.WatcherRun](row), reason).Return(nil).Once()
	n.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](row), true).Return(nil).Once()
	s := newReconcileState(fixtureAs[store.WatcherRun](run), reconcileReality(), db, nil, n, &bytes.Buffer{})
	got, e := s.transition("fixing", fixtureAs[store.WatcherMetadata](md), false)
	require.NoError(t, e)
	requireFixture(t, row, got)
}
func TestPriorEntryCounter(t *testing.T) {
	for _, raw := range []any{nil, true, -1, 1.0, "7", pyjson.O(), 7} {
		run := reconcileRun()
		run.Set("metadata", pyjson.O("pr_watcher", pyjson.O("ready_to_merge_entry_count", raw)))
		s := newReconcileState(fixtureAs[store.WatcherRun](run), reconcileReality(), nil, nil, nil, &bytes.Buffer{})
		want := 0
		if n, ok := raw.(int); ok && n >= 0 {
			want = n
		}
		require.True(t, pyjson.Equal(s.priorEntryCount, want))
	}
}

// Store tests cover the atomic event/receipt commit. Each handoff must pass its
// complete delivery evidence to that store boundary, including inspection blocks.
func TestSessionReceiptPersistenceFunnel(t *testing.T) {
	for _, kind := range []string{"review_validation", "review_fix", "ci_classification", "ci_fix", "conflict"} {
		for _, blocked := range []bool{false, true} {
			t.Run(kind+"/"+pyjson.Str(blocked), func(t *testing.T) {
				db, handoffs, notifier := NewMockStore(t), NewMockHandoffs(t), NewMockNotifier(t)
				run := reconcileRun()
				current := run.Copy()
				current.Set("status", "fixing")
				md := &store.WatcherMetadata{}
				var pending *pyjson.Object
				claim := db.EXPECT().MarkPRWatcherFixing(fixtureRunID, mock.Anything, mock.Anything).Run(func(_ string, _ *big.Int, fields store.PRFields) {
					pending = objectOrEmpty(fixtureJSON(fields.Metadata).Get(deliveryKey)).Copy()
					require.Equal(t, "pending", pending.Get("state"))
				}).Return(fixtureAs[store.WatcherRun](current), nil).Once()
				identity := pyjson.O("session", "unit-session", "workspace_id", "ws", "pane_id", "pane", "agent_name", "eng-unit", "terminal_id", "term")
				evidence := pyjson.O("session_id", "session-A", "identity", identity)
				if blocked {
					evidence.Set("inspection_blocker", "dialog")
				}
				method := map[string]string{"review_validation": "ReviewValidation", "review_fix": "ReviewFix", "ci_classification": "CIClassification", "ci_fix": "CIFix", "conflict": "Conflict"}[kind]
				args := []any{fixtureMatch[*store.WatcherRun](current), reconcileReality()}
				if kind != "conflict" {
					args = append(args, []string{})
				}
				handoffs.On(method, args...).Return(fixtureDelivery(evidence), nil).Once().NotBefore(claim)
				final := current.Copy()
				if blocked {
					final.Set("status", "blocked")
				}
				persisted := func(metadata *pyjson.Object) {
					receipt := objectOrEmpty(metadata.Get(deliveryKey))
					require.Equal(t, "delivered", receipt.Get("state"))
					require.Equal(t, "session-A", receipt.Get("session_id"))
					require.True(t, pyjson.Equal(identity, receipt.Get("identity")))
					for _, key := range []string{"kind", "keys", "pr_number", "head_sha", "orchestration_generation"} {
						require.True(t, pyjson.Equal(pending.Get(key), receipt.Get(key)), key)
					}
					saved := receipt.Copy()
					saved.Delete("session_id")
					final.Set("metadata", pyjson.O(deliveryKey, saved))
				}
				if blocked {
					reason := "dialog; prompt delivered. Inspect the dialog; do not resend or blindly answer it."
					write := db.EXPECT().MarkBlocked(fixtureRunID, reason, md, []string{"fixing"}).RunAndReturn(func(_ string, _ string, metadata *store.WatcherMetadata, _ []string) (*store.WatcherRun, error) {
						persisted(fixtureJSON(metadata))
						return fixtureAs[store.WatcherRun](final), nil
					}).Once()
					notifier.EXPECT().Comment(fixtureMatch[*store.WatcherRun](final), reason).Return(nil).Once().NotBefore(write)
					notifier.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](final), true).Return(nil).Once().NotBefore(write)
				} else {
					db.EXPECT().UpdatePRFields(fixtureRunID, mock.Anything).RunAndReturn(func(_ string, fields store.PRFields) (*store.WatcherRun, error) {
						persisted(fixtureJSON(fields.Metadata))
						return fixtureAs[store.WatcherRun](final), nil
					}).Once()
				}
				state := newReconcileState(fixtureAs[store.WatcherRun](run), reconcileReality(), db, handoffs, notifier, &bytes.Buffer{})
				delivered, stop, err := state.dispatch(kind, []string{}, md, false)
				require.NoError(t, err)
				require.True(t, delivered)
				require.False(t, stop)
				row, err := state.transition("fixing", md, false)
				require.NoError(t, err)
				require.Nil(t, objectOrEmpty(objectOrEmpty(fixtureJSON(row).Get("metadata")).Get(deliveryKey)).Get("session_id"))
			})
		}
	}
}
