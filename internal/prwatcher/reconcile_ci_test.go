package prwatcher

import (
	"bytes"
	"errors"
	"math/big"
	"reflect"
	"sort"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

type ciTest struct {
	t     *testing.T
	s     *reconcileState
	db    *MockStore
	h     *MockHandoffs
	n     *MockNotifier
	v     *MockCIRetryValidator
	retry *MockCIRerunner
}

func newCITest(t *testing.T) *ciTest {
	db, h, n := NewMockStore(t), NewMockHandoffs(t), NewMockNotifier(t)
	v, retry := NewMockCIRetryValidator(t), NewMockCIRerunner(t)
	s := newReconcileState(fixtureAs[store.WatcherRun](reconcileRun()), reconcileReality(), db, h, n, &bytes.Buffer{})
	s.reality.HeadSHA = "abcdef1234567"
	s.reality.RequiredChecks = []RequiredCheck{{Name: "test", URL: "https://github.com/o/r/actions/runs/10/job/20", State: "FAILURE", Bucket: "fail", Workflow: "CI"}}
	s.ciValidator = v
	s.ciRerunner = retry
	return &ciTest{t, s, db, h, n, v, retry}
}
func (f *ciTest) record(class any) *pyjson.Object {
	c := f.s.reality.RequiredChecks[0]
	return pyjson.O("failure_key", c.FailureKey(f.s.reality.HeadSHA), "pr_number", 45, "head_sha", f.s.reality.HeadSHA, "check_name", c.Name, "check_url", c.URL, "check_state", c.State, "classification", class, "attempt_count", 0, "handoff_attempts", 0, "resolution_status", "open")
}
func (f *ciTest) records(rows ...*pyjson.Object) {
	f.db.EXPECT().ReadCIFailures(fixtureRunID(12)).Return(fixtureRows[store.CIFailure](rows), nil).Once()
}
func (f *ciTest) binding() {
	f.db.EXPECT().MarkRequiredCheckFailuresObsolete(fixtureRunID(12), 45, f.s.reality.HeadSHA).Return(nil, nil).Once()
	f.db.EXPECT().PruneCIRetryValidationUnavailable(fixtureRunID(12), mock.Anything).Return(store.CIRetryMutation{Run: f.s.current, Applied: true}, nil).Once()
	for _, c := range f.s.reality.RequiredChecks {
		if c.Bucket == "fail" || c.Bucket == "cancel" {
			f.db.EXPECT().UpsertRequiredCheckFailure(fixtureRunID(12), mock.MatchedBy(func(v store.RequiredCheckFailure) bool { return v.FailureKey == c.FailureKey(f.s.reality.HeadSHA) })).Return(fixtureAs[store.CIFailure](pyjson.O()), nil).Once()
		}
	}
}
func (f *ciTest) blocked(reason string, check func(*pyjson.Object)) *pyjson.Object {
	row := fixtureJSON(f.s.current).Copy()
	typed := new(store.WatcherRun)
	row.Set("status", "blocked")
	row.Set("block_reason", reason)
	write := f.db.EXPECT().MarkBlocked(fixtureRunID(12), reason, mock.Anything, mock.Anything).Run(func(_ string, _ string, mdTyped *store.WatcherMetadata, status []string) {
		md := fixtureJSON(mdTyped)
		require.Equal(f.t, []string{pyjson.Str(fixtureJSON(f.s.current).Get("status"))}, status)
		if check != nil {
			check(md)
		}
		row.Set("metadata", mergeObjects(objectOrEmpty(fixtureJSON(f.s.current).Get("metadata")), md))

		*typed = *fixtureAs[store.WatcherRun](row)
	}).Return(typed, nil).Once()
	comment := f.n.EXPECT().Comment(fixtureMatch[*store.WatcherRun](row), reason).Return(nil).Once().NotBefore(write)
	f.n.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](row), !pyjson.Equal(fixtureJSON(f.s.run).Get("status"), "blocked")).Return(nil).Once().NotBefore(comment)
	return row
}
func (f *ciTest) transition(status string, check func(*pyjson.Object)) *pyjson.Object {
	row := fixtureJSON(f.s.current).Copy()
	typed := new(store.WatcherRun)
	row.Set("status", status)
	f.db.EXPECT().UpdatePRFields(fixtureRunID(12), mock.Anything).Run(func(_ string, v store.PRFields) {
		require.False(f.t, v.IncrementFixRounds)
		require.Equal(f.t, []string{pyjson.Str(fixtureJSON(f.s.current).Get("status"))}, v.AllowedFromStatuses)
		if status == "fixing" {
			require.Nil(f.t, v.Status)
		} else {
			require.Equal(f.t, status, *v.Status)
		}
		if check != nil {
			check(fixtureJSON(v.Metadata))
		}
		row.Set("metadata", mergeObjects(objectOrEmpty(fixtureJSON(f.s.current).Get("metadata")), fixtureJSON(v.Metadata)))

		*typed = *fixtureAs[store.WatcherRun](row)
	}).Return(typed, nil).Once()
	return row
}
func (f *ciTest) claim(pending ...bool) *pyjson.Object {
	row := fixtureJSON(f.s.current).Copy()
	typed := new(store.WatcherRun)
	row.Set("status", "fixing")
	f.db.EXPECT().MarkPRWatcherFixing(fixtureRunID(12), mock.Anything, mock.Anything).Run(func(_ string, _ *big.Int, v store.PRFields) {
		require.False(f.t, v.IncrementFixRounds)
		if len(pending) == 0 || pending[0] {
			require.Equal(f.t, "pending", objectOrEmpty(fixtureJSON(v.Metadata).Get(deliveryKey)).Get("state"))
		}
		for _, field := range fixtureJSON(f.s.current).Fields {
			row.Set(field.Key, field.Value)
		}
		row.Set("status", "fixing")
		row.Set("metadata", mergeObjects(objectOrEmpty(fixtureJSON(f.s.current).Get("metadata")), fixtureJSON(v.Metadata)))

		*typed = *fixtureAs[store.WatcherRun](row)
	}).Return(typed, nil).Once()
	return row
}
func (f *ciTest) result(step func() (*store.WatcherRun, bool, error), want *pyjson.Object, stop bool) {
	row, gotStop, e := step()
	require.NoError(f.t, e)
	require.Equal(f.t, stop, gotStop)
	requireFixture(f.t, want, row)
	requireFixture(f.t, want, f.s.current)
}

// app.pr_watcher.reconcile_pr_run required-check binding (:2369-2427).
func TestCIBinding(t *testing.T) {
	for _, tc := range []string{"missing_head", "obsolete_prune_upsert", "refused_prune", "overflow", "overflow_fallback", "pending", "green", "empty"} {
		t.Run(tc, func(t *testing.T) {
			f := newCITest(t)
			if tc == "missing_head" {
				f.s.reality.HeadSHA = ""
				want := f.blocked("PR #45 has required checks but GitHub returned no headRefOid, so failures cannot be safely bound to a revision", func(md *pyjson.Object) {
					require.True(t, pyjson.Equal(md, pyjson.O("pr_watcher", pyjson.O("verified", false, "ci_green", false, "ready_to_merge_entry_count", 0))))
				})
				f.result(f.s.ciBinding, want, true)
				return
			}
			if tc == "empty" {
				f.s.reality.HeadSHA = ""
				f.s.reality.RequiredChecks = nil
				f.result(f.s.ciBinding, fixtureJSON(f.s.current), false)
				return
			}
			if tc == "pending" {
				f.s.reality.RequiredChecks[0].Bucket = "pending"
			}
			if tc == "green" {
				f.s.reality.RequiredChecks[0].Bucket = "pass"
			}
			row := fixtureJSON(f.s.current).Copy()
			row.Set("status", "ready_to_merge")
			ids := []string{"10"}
			if tc == "obsolete_prune_upsert" {
				first := f.s.reality.RequiredChecks[0]
				first.Description = "token=hidden"
				second := first
				second.Name = "cancelled"
				second.URL = "https://github.com/o/r/actions/runs/2/job/30"
				second.Bucket = "cancel"
				second.Workflow = ""
				second.Description = ""
				second.Evidence = []*pyjson.Object{pyjson.O("source", "annotation", "message", "password=hidden")}
				third := first
				third.Name = "fallback"
				third.URL = "https://elsewhere/job"
				third.Description = ""
				third.State = "ERROR"
				third.Workflow = ""
				f.s.reality.RequiredChecks = []RequiredCheck{first, second, third, first}
				ids = []string{"10", "2"}
			}
			mark := f.db.EXPECT().MarkRequiredCheckFailuresObsolete(fixtureRunID(12), 45, f.s.reality.HeadSHA).Return(nil, nil).Once()
			applied, entered := true, false
			reason := "durable cap reason"
			if tc == "refused_prune" {
				applied = false
				row.Set("status", "done")
			}
			if tc == "overflow" || tc == "overflow_fallback" {
				entered = true
				row.Set("status", "blocked")
				row.Set("block_reason", reason)
			}
			if tc == "overflow_fallback" {
				row.Set("block_reason", nil)
				reason = "Required CI retry validation live episodes exceed the durable retained-entry cap; reduce or consolidate current Actions runs, then re-enqueue the issue"
			}
			prune := f.db.EXPECT().PruneCIRetryValidationUnavailable(fixtureRunID(12), store.CIRetryPrune{PRNumber: 45, CurrentHeadSHA: f.s.reality.HeadSHA, CurrentActionsRunIDs: ids, ExpectedStatus: "pr_watching"}).Return(store.CIRetryMutation{Run: fixtureAs[store.WatcherRun](row), Applied: applied, EnteredBlocked: entered}, nil).Once().NotBefore(mark)
			if entered {
				f.n.EXPECT().Comment(fixtureMatch[*store.WatcherRun](row), reason).Return(nil).Once().NotBefore(prune)
				f.n.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](row), true).Return(nil).Once()
			}
			if tc == "obsolete_prune_upsert" {
				for _, c := range f.s.reality.RequiredChecks {
					ev := []store.CheckFailureEvidence{{Source: "check", Message: "token=[REDACTED]"}}
					if c.Name == "cancelled" {
						ev = []store.CheckFailureEvidence{{Source: "annotation", Message: "password=[REDACTED]"}}
					}
					if c.Name == "fallback" {
						ev = []store.CheckFailureEvidence{{Source: "check", Message: "GitHub state=ERROR"}}
					}
					var workflow *string
					if c.Workflow != "" {
						v := c.Workflow
						workflow = &v
					}
					f.db.EXPECT().UpsertRequiredCheckFailure(fixtureRunID(12), mock.MatchedBy(func(v store.RequiredCheckFailure) bool {
						return v.FailureKey == c.FailureKey(f.s.reality.HeadSHA) && v.PRNumber == 45 && v.HeadSHA == f.s.reality.HeadSHA && v.CheckName == c.Name && v.CheckURL == c.URL && v.CheckState == c.State && v.CheckBucket == c.Bucket && reflect.DeepEqual(v.Evidence, ev) && ((v.WorkflowName == nil && workflow == nil) || (v.WorkflowName != nil && workflow != nil && *v.WorkflowName == *workflow))
					})).Return(nil, nil).Once().NotBefore(prune)
				}
			}
			f.result(f.s.ciBinding, row, !applied || entered)
		})
	}
}

// app.pr_watcher.reconcile_pr_run conflict gate and _conflict_marker.
func TestConflict(t *testing.T) {
	for _, tc := range []string{"first", "same", "retarget", "failed_retarget", "failed_retarget_failure", "new_sha", "unknown_then_new_sha", "failure_1", "failure_2", "failure_cap", "no_dispatcher", "ready_regression", "foreign", "float_pr", "bad_sha", "bad_base", "bool_failures", "negative_failures", "float_failures", "large_failures", "empty_head", "uncertain", "mergeable_falls_through", "unknown_falls_through"} {
		t.Run(tc, func(t *testing.T) {
			f := newCITest(t)
			f.s.reality.Mergeable = "CONFLICTING"
			f.s.reality.BaseBranch = "release"
			marker := pyjson.O("pr_number", 45, "head_sha", f.s.reality.HeadSHA, "base_branch", "release", "delivery_failures", 0)
			switch tc {
			case "first", "ready_regression", "failure_1", "no_dispatcher", "uncertain":
				marker = pyjson.O()
			case "retarget":
				marker.Set("base_branch", "develop")
			case "failed_retarget", "failed_retarget_failure":
				marker.Set("base_branch", "develop")
				marker.Set("delivery_failures", 2)
			case "new_sha", "unknown_then_new_sha":
				marker.Set("head_sha", "oldsha111")
			case "failure_2":
				marker.Set("delivery_failures", 1)
			case "failure_cap":
				marker.Set("delivery_failures", 2)
			case "foreign":
				marker.Set("pr_number", 46)
			case "float_pr":
				marker.Set("pr_number", 45.0)
			case "bad_sha":
				marker.Set("head_sha", 7)
			case "bad_base":
				marker.Set("base_branch", nil)
			case "bool_failures":
				marker.Set("delivery_failures", true)
			case "negative_failures":
				marker.Set("delivery_failures", -1)
			case "float_failures":
				marker.Set("delivery_failures", 2.0)
			case "large_failures":
				marker.Set("delivery_failures", new(big.Int).Lsh(big.NewInt(1), 70))
			case "empty_head":
				f.s.reality.HeadSHA = ""
			case "mergeable_falls_through":
				f.s.reality.Mergeable = "MERGEABLE"
			case "unknown_falls_through":
				f.s.reality.Mergeable = "UNKNOWN"
			}
			fixtureSet(f.s.run, "metadata", pyjson.O("pr_conflict", marker, "pr_watcher", pyjson.O("ready_to_merge_entry_count", 7)))
			f.s.priorEntryCount = big.NewInt(7)
			if tc == "ready_regression" {
				fixtureSet(f.s.current, "status", "ready_to_merge")
			}
			if tc == "mergeable_falls_through" || tc == "unknown_falls_through" {
				f.result(f.s.conflict, fixtureJSON(f.s.current), false)
				requireFixture(t, marker, objectOrEmpty(fixtureJSON(f.s.run).Get("metadata")).Get("pr_conflict"))
				return
			}
			if tc == "unknown_then_new_sha" {
				f.s.reality.Mergeable = "UNKNOWN"
				f.result(f.s.conflict, fixtureJSON(f.s.current), false)
				f.s.reality.Mergeable = "CONFLICTING"
			}
			watcher := pyjson.O("verified", true, "pr_number", 45, "head_branch", "feat/12", "ci_green", false, "merged", false, "closed", false, "conflicting", true, "head_sha", f.s.reality.HeadSHA, "base_branch", "release", "ready_to_merge_entry_count", 7)
			check := func(md *pyjson.Object) { require.True(t, pyjson.Equal(md.Get("pr_watcher"), watcher)) }
			if tc == "new_sha" || tc == "unknown_then_new_sha" {
				want := f.blocked("PR #45 still CONFLICTING after a new push: base-branch recovery was handed off for head oldsha111, the head is now abcdef1234567, and GitHub still reports CONFLICTING against base release. The automated recovery has had its attempt; the run needs a decision on how the remaining conflict should resolve (see the PM's escalation on the issue for the conflicting files and sections)", check)
				f.result(f.s.conflict, want, true)
				return
			}
			if tc == "empty_head" {
				want := f.transition("pr_watching", func(md *pyjson.Object) { check(md); require.Nil(t, md.Get("pr_conflict")) })
				f.result(f.s.conflict, want, true)
				return
			}
			same := tc == "same" || tc == "float_pr" || tc == "bool_failures" || tc == "negative_failures" || tc == "float_failures"
			if same {
				want := f.claim(false)
				f.result(f.s.conflict, want, true)
				check(objectOrEmpty(want.Get("metadata")))
				return
			}
			fail := tc == "failed_retarget_failure" || tc == "failure_1" || tc == "failure_2" || tc == "failure_cap" || tc == "large_failures" || tc == "no_dispatcher"
			if tc == "no_dispatcher" {
				f.s.handoffs = nil
			} else {
				claimed := f.claim()
				var e error
				if fail {
					e = herdr.Failure(herdr.ClassAgentBlocked, "wait", nil)
				}
				if tc == "uncertain" {
					e = herdr.Failure(herdr.ClassDeliveryUncertain, "ack lost", nil)
				}
				f.h.EXPECT().Conflict(fixtureMatch[*store.WatcherRun](claimed), f.s.reality).Return(fixtureDelivery(pyjson.O()), e).Once()
			}
			if tc == "uncertain" {
				want := f.blocked("PR #45 conflict delivery is uncertain (DeliveryUncertain); do not automatically resend. Confirm whether the PM accepted the prompt and whether its writer is still active before explicitly recovering the receipt.", func(md *pyjson.Object) { require.Nil(t, md.Get("pr_conflict")) })
				f.result(f.s.conflict, want, true)
				return
			}
			count := big.NewInt(0)
			if fail {
				count.SetInt64(1)
			}
			if tc == "failure_2" {
				count.SetInt64(2)
			}
			if tc == "failure_cap" {
				count.SetInt64(3)
			}
			if tc == "large_failures" {
				count.Add(marker.Get("delivery_failures").(*big.Int), big.NewInt(1))
			}
			checkMarker := func(md *pyjson.Object) {
				check(md)
				require.True(t, pyjson.Equal(md.Get("pr_conflict"), pyjson.O("pr_number", 45, "head_sha", f.s.reality.HeadSHA, "base_branch", "release", "delivery_failures", count)))
			}
			var want *pyjson.Object
			if tc == "failure_cap" {
				want = f.blocked("PR #45 is CONFLICTING but the rebase hand-off could not be delivered to the PM pane after 3 attempts; the pane appears durably unavailable", checkMarker)
			} else if tc == "large_failures" {
				want = f.blocked("PR #45 is CONFLICTING but the rebase hand-off could not be delivered to the PM pane after 1180591620717411303425 attempts; the pane appears durably unavailable", checkMarker)
			} else {
				status := "fixing"
				if fail {
					status = "pr_watching"
				}
				want = f.transition(status, checkMarker)
			}
			f.result(f.s.conflict, want, true)
		})
	}
}

// app.pr_watcher.reconcile_pr_run CI classification/remediation reason literals.
func TestCIDecisions(t *testing.T) {
	for _, tc := range []string{"stale", "fresh", "handoff_failure", "handoff_cap", "no_dispatcher", "judgment", "obsolete", "already_fix", "fix", "fix_no_dispatcher", "fix_delivery_failed", "fix_exhausted", "fix_uncertain", "classification_uncertain", "already_retry", "unknown_class", "filtered", "no_failures"} {
		t.Run(tc, func(t *testing.T) {
			f := newCITest(t)
			r := f.record(nil)
			key := pyjson.Str(r.Get("failure_key"))
			keys := []string{key}
			switch tc {
			case "stale":
				r.Set("handed_off_at", "timestamp")
			case "judgment":
				r.Set("classification", "needs_user_judgment")
				r.Set("user_action", "Set OPENAI_API_KEY")
			case "obsolete":
				r.Set("classification", "obsolete")
			case "already_fix", "fix", "fix_no_dispatcher", "fix_delivery_failed", "fix_exhausted", "fix_uncertain":
				r.Set("classification", "valid_must_fix")
			case "already_retry":
				r.Set("classification", "retryable_external")
				r.Set("attempt_count", 1)
			case "unknown_class":
				r.Set("classification", "future")
			}
			if tc == "already_fix" {
				r.Set("attempt_count", 1)
			}
			if tc == "no_failures" {
				f.s.reality.RequiredChecks[0].Bucket = "pending"
				f.result(f.s.ciDecisions, fixtureJSON(f.s.current), false)
				return
			}
			if tc == "filtered" {
				foreign := r.Copy()
				foreign.Set("pr_number", 46)
				old := r.Copy()
				old.Set("head_sha", "old")
				obsolete := r.Copy()
				obsolete.Set("resolution_status", "obsolete")
				missing := r.Copy()
				missing.Set("failure_key", "unobserved")
				f.records(foreign, old, obsolete, missing)
				f.result(f.s.ciDecisions, fixtureJSON(f.s.current), false)
				return
			}
			f.records(r)
			metaCheck := func(md *pyjson.Object) {
				require.True(t, pyjson.Equal(md.Get("pr_watcher"), pyjson.O("verified", true, "pr_number", 45, "head_sha", f.s.reality.HeadSHA, "ci_green", false, "required_checks", []any{pyjson.O("failure_key", key, "name", "test", "url", r.Get("check_url"), "state", "FAILURE", "classification", r.Get("classification"), "attempt_count", r.Get("attempt_count"))}, "ready_to_merge_entry_count", 0)))
			}
			reason := ""
			switch tc {
			case "stale":
				reason = "Required CI failures were handed to the PM, but the watcher was re-armed without a durable classification: " + key
			case "no_dispatcher":
				f.s.handoffs = nil
				reason = "Terminal required CI failures need PM classification, but no live PM dispatcher is available: " + key
			case "judgment":
				reason = "Required CI needs user action: test (https://github.com/o/r/actions/runs/10/job/20): Set OPENAI_API_KEY"
			case "obsolete":
				reason = "Required CI failure was classified obsolete but still belongs to the current head: " + key
			case "already_fix":
				reason = "Required CI remains failed on the same head after an engineering remediation was started; a verified new feature-branch push was required: " + key
			case "already_retry":
				reason = "Required CI is still terminal after the bounded external retry: " + key
			}
			if reason != "" {
				want := f.blocked(reason, metaCheck)
				f.result(f.s.ciDecisions, want, true)
				return
			}
			if tc == "unknown_class" {
				f.result(f.s.ciDecisions, fixtureJSON(f.s.current), false)
				return
			}
			fix := pyjson.Equal(r.Get("classification"), "valid_must_fix")
			if fix {
				if tc == "fix_exhausted" {
					f.db.EXPECT().BeginCIRemediation(fixtureRunID(12), keys, "fix", 2).Return(nil, runtimeError("exhausted")).Once()
					current := fixtureJSON(f.s.current).Copy()
					current.Set("ci_fix_attempts", 2)
					f.db.EXPECT().WatcherRun(fixtureRunID(12)).Return(fixtureAs[store.WatcherRun](current), nil).Once()
					want := f.blocked("Required CI engineering remediation reached its bounded limit (2/2)", metaCheck)
					f.result(f.s.ciDecisions, want, true)
					return
				}
				spent := fixtureJSON(f.s.current).Copy()
				spent.Set("ci_fix_attempts", 1)
				f.db.EXPECT().BeginCIRemediation(fixtureRunID(12), keys, "fix", 2).Return(fixtureAs[store.WatcherRun](spent), nil).Once()
				if tc == "fix_no_dispatcher" {
					f.s.handoffs = nil
				}
			} else {
				attempted := r.Copy()
				attempted.Set("handoff_attempts", 1)
				if tc == "handoff_cap" {
					attempted.Set("handoff_attempts", 2)
				}
				f.db.EXPECT().RecordRequiredCheckHandoffAttempt(fixtureRunID(12), key, false).Return(fixtureAs[store.CIFailure](attempted), nil).Once()
			}
			kind := "ci_classification"
			method := "CIClassification"
			if fix {
				kind = "ci_fix"
				method = "CIFix"
			}
			failed := tc == "handoff_failure" || tc == "handoff_cap" || tc == "fix_delivery_failed"
			uncertain := tc == "classification_uncertain" || tc == "fix_uncertain"
			if f.s.handoffs != nil {
				claimed := f.claim()
				var e error
				if failed {
					e = herdr.Failure(herdr.ClassAgentBlocked, "wait", nil)
				}
				if uncertain {
					e = herdr.Failure(herdr.ClassDeliveryUncertain, "ack lost", nil)
				}
				f.h.On(method, fixtureMatch[*store.WatcherRun](claimed), f.s.reality, keys).Run(func(mock.Arguments) {
					if fix {
						require.True(t, pyjson.Equal(1, claimed.Get("ci_fix_attempts")), "got %v", claimed.Get("ci_fix_attempts"))
					}
				}).Return(fixtureDelivery(pyjson.O()), e).Once()
			}
			if uncertain {
				want := f.blocked("PR #45 "+kind+" delivery is uncertain (DeliveryUncertain); do not automatically resend. Confirm whether the PM accepted the prompt and whether its writer is still active before explicitly recovering the receipt.", func(md *pyjson.Object) {
					metaCheck(md)
					require.Equal(t, "uncertain", objectOrEmpty(md.Get(deliveryKey)).Get("state"))
				})
				f.result(f.s.ciDecisions, want, true)
				return
			}
			if tc == "handoff_cap" {
				reason = "Terminal required CI failure classification could not be delivered to the PM pane after 2 attempts: " + key
			}
			if tc == "fix_no_dispatcher" || tc == "fix_delivery_failed" {
				reason = "Required CI engineering remediation was durably recorded, but its PM hand-off could not be delivered; restore the PM pane and re-enqueue for a new bounded attempt"
			}
			if reason != "" {
				want := f.blocked(reason, metaCheck)
				f.result(f.s.ciDecisions, want, true)
				return
			}
			if !fix && !failed {
				f.db.EXPECT().RecordRequiredCheckHandoffAttempt(fixtureRunID(12), key, true).Return(fixtureAs[store.CIFailure](r), nil).Once()
			}
			status := "fixing"
			if failed {
				status = "pr_watching"
			}
			want := f.transition(status, metaCheck)
			f.result(f.s.ciDecisions, want, true)
		})
	}
}

// app.pr_watcher.reconcile_pr_run retries: no spend until validation succeeds.
func TestCIRetry(t *testing.T) {
	for _, tc := range []string{"success", "matrix", "pending", "incomplete", "head_advanced", "invalid", "no_observation", "invalid_no_target", "transient", "transient_blocked", "transient_refused", "transient_no_target", "exhausted", "rerun_failed", "no_rerunner", "validation_error", "spend_driver_error"} {
		t.Run(tc, func(t *testing.T) {
			f := newCITest(t)
			r := f.record("retryable_external")
			key := pyjson.Str(r.Get("failure_key"))
			keys := []string{key}
			target := &ActionsJobRef{"10", "20"}
			o := &ActionsJobObservation{State: AssociatedComplete, Target: target}
			if tc == "matrix" || tc == "pending" {
				c := f.s.reality.RequiredChecks[0]
				c.Name = "matrix"
				c.URL = "https://github.com/o/r/actions/runs/10/job/21"
				f.s.reality.RequiredChecks = append(f.s.reality.RequiredChecks, c)
				second := r.Copy()
				second.Set("failure_key", c.FailureKey(f.s.reality.HeadSHA))
				second.Set("check_name", c.Name)
				second.Set("check_url", c.URL)
				f.records(second, r)
				keys = append(keys, pyjson.Str(second.Get("failure_key")))
				sort.Strings(keys)
				if keys[0] != key {
					r = second
					target = &ActionsJobRef{"10", "21"}
					o.Target = target
				}
				if tc == "pending" {
					c.Name = "pending sibling"
					c.Bucket = "pending"
					c.URL = "https://github.com/o/r/actions/runs/10/job/22"
					f.s.reality.RequiredChecks = append(f.s.reality.RequiredChecks, c)
				}
			} else {
				f.records(r)
			}
			check := f.s.reality.RequiredChecks[0]
			for _, c := range f.s.reality.RequiredChecks {
				if c.FailureKey(f.s.reality.HeadSHA) == pyjson.Str(r.Get("failure_key")) {
					check = c
				}
			}
			if tc == "pending" {
				want := f.transition("pr_watching", nil)
				f.result(f.s.ciDecisions, want, true)
				return
			}
			switch tc {
			case "incomplete":
				o.State = AssociatedIncomplete
			case "head_advanced":
				o.State = HeadAdvanced
			case "invalid", "invalid_no_target":
				o.State = Invalid
			case "transient", "transient_blocked", "transient_refused", "transient_no_target":
				o.State = TransientUnavailable
				o.Reason = "token=hidden"
			}
			if tc == "invalid_no_target" || tc == "transient_no_target" {
				o.Target = nil
			}
			if tc == "no_observation" {
				f.s.ciValidator = nil
				o = nil
			} else {
				var err error
				if tc == "validation_error" {
					err = errors.New("driver")
				}
				f.v.EXPECT().ValidateCIRetry(fixtureMatch[*store.WatcherRun](f.s.current), f.s.reality, check).Return(o, err).Once()
				if err != nil {
					_, _, got := f.s.ciDecisions()
					require.ErrorIs(t, got, err)
					return
				}
			}
			if o != nil && o.Target != nil && o.State != TransientUnavailable {
				f.db.EXPECT().ClearCIRetryValidationUnavailable(fixtureRunID(12), 45, f.s.reality.HeadSHA, target.RunID).Return(f.s.current, nil).Once()
			}
			if tc == "invalid" || tc == "no_observation" || tc == "invalid_no_target" {
				want := f.blocked("Required CI retry target could not be verified for test (https://github.com/o/r/actions/runs/10/job/20); inspect the Actions run/repository/head association before re-enqueueing", nil)
				f.result(f.s.ciDecisions, want, true)
				return
			}
			if tc == "transient_no_target" {
				want := f.blocked("Required CI retry target could not be identified for test (https://github.com/o/r/actions/runs/10/job/20)", nil)
				f.result(f.s.ciDecisions, want, true)
				return
			}
			if o.State == TransientUnavailable {
				reason := "Required CI retry validation remained unavailable for 3 consecutive attempts for test (https://github.com/o/r/actions/runs/10/job/20). Restore GitHub CLI authentication/connectivity, verify the Actions run and PR head, then re-enqueue the issue. Last error: token=[REDACTED]"
				row := fixtureJSON(f.s.current).Copy()
				if tc == "transient_blocked" {
					row.Set("status", "blocked")
				}
				if tc == "transient_refused" {
					row.Set("status", "done")
				}
				write := f.db.EXPECT().RecordCIRetryValidationUnavailable(fixtureRunID(12), mock.MatchedBy(func(v store.CIRetryUnavailable) bool {
					return v.PRNumber == 45 && v.HeadSHA == f.s.reality.HeadSHA && v.ActionsRunID == "10" && v.LastError == "token=[REDACTED]" && v.Maximum == 3 && v.ExpectedStatus == "pr_watching" && v.BlockReason == reason && fixtureJSON(v.Metadata).Get("pr_watcher") != nil
				})).Return(store.CIRetryMutation{Run: fixtureAs[store.WatcherRun](row), Applied: tc != "transient_refused", EnteredBlocked: tc == "transient_blocked"}, nil).Once()
				if tc == "transient_blocked" {
					f.n.EXPECT().Comment(fixtureMatch[*store.WatcherRun](row), reason).Return(nil).Once().NotBefore(write)
					f.n.EXPECT().Blocked(fixtureMatch[*store.WatcherRun](row), true).Return(nil).Once()
				}
				f.result(f.s.ciDecisions, row, true)
				return
			}
			if tc == "head_advanced" || tc == "incomplete" {
				want := f.transition("pr_watching", nil)
				f.result(f.s.ciDecisions, want, true)
				return
			}
			spent := fixtureJSON(f.s.current).Copy()
			spent.Set("ci_retry_attempts", 1)
			var spendErr error
			if tc == "exhausted" {
				spendErr = runtimeError("no allowance")
			}
			if tc == "spend_driver_error" {
				spendErr = errors.New("driver")
			}
			spend := f.db.EXPECT().BeginCIRemediation(fixtureRunID(12), keys, "retry", 1).Return(fixtureAs[store.WatcherRun](spent), spendErr).Once()
			if tc == "spend_driver_error" {
				_, _, e := f.s.ciDecisions()
				require.ErrorIs(t, e, spendErr)
				return
			}
			if tc == "exhausted" {
				f.db.EXPECT().WatcherRun(fixtureRunID(12)).Return(fixtureAs[store.WatcherRun](spent), nil).Once().NotBefore(spend)
				want := f.blocked("Required CI external retry allowance is exhausted (1/1) for test (https://github.com/o/r/actions/runs/10/job/20)", nil)
				f.result(f.s.ciDecisions, want, true)
				return
			}
			if tc == "no_rerunner" {
				f.s.ciRerunner = nil
			} else {
				f.retry.EXPECT().RetryCI(fixtureMatch[*store.WatcherRun](spent), check, *o).Run(func(rowTyped *store.WatcherRun, _ RequiredCheck, _ ActionsJobObservation) {
					row := fixtureJSON(rowTyped)
					requireFixture(t, spent, f.s.current)
					requireFixture(t, row, f.s.current)
				}).Return(tc != "rerun_failed", nil).Once().NotBefore(spend)
			}
			if tc == "rerun_failed" || tc == "no_rerunner" {
				want := f.blocked("Required CI retry was recorded but GitHub could not start it for test (https://github.com/o/r/actions/runs/10/job/20); inspect the Actions run and re-enqueue after correcting access", nil)
				f.result(f.s.ciDecisions, want, true)
				return
			}
			want := f.transition("pr_watching", nil)
			f.result(f.s.ciDecisions, want, true)
		})
	}
}

// app.pr_watcher.reconcile_pr_run: binding precedes conflict, which precedes CI
// classification. A new green head falls through to Part 12's review steps.
func TestCIReconcileOrder(t *testing.T) {
	for _, kind := range []string{"conflict", "ci_classification"} {
		t.Run(kind, func(t *testing.T) {
			f := newCITest(t)
			if kind == "conflict" {
				f.s.reality.Mergeable = "CONFLICTING"
			}
			var order []string
			f.db.EXPECT().MarkRequiredCheckFailuresObsolete(fixtureRunID(12), 45, f.s.reality.HeadSHA).Run(func(string, int, string) { order = append(order, "obsolete") }).Return(nil, nil).Once()
			current := fixtureJSON(f.s.current).Copy()
			current.Set("status", "pr_open")
			f.db.EXPECT().PruneCIRetryValidationUnavailable(fixtureRunID(12), mock.MatchedBy(func(v store.CIRetryPrune) bool { return v.ExpectedStatus == "pr_watching" })).Run(func(string, store.CIRetryPrune) { order = append(order, "prune") }).Return(store.CIRetryMutation{Run: fixtureAs[store.WatcherRun](current), Applied: true}, nil).Once()
			f.db.EXPECT().UpsertRequiredCheckFailure(fixtureRunID(12), mock.Anything).Run(func(string, store.RequiredCheckFailure) { order = append(order, "upsert") }).Return(nil, nil).Once()
			if kind == "ci_classification" {
				record := f.record(nil)
				key := pyjson.Str(record.Get("failure_key"))
				f.records(record)
				f.db.EXPECT().RecordRequiredCheckHandoffAttempt(fixtureRunID(12), key, false).Run(func(string, string, bool) { order = append(order, "attempt") }).Return(fixtureAs[store.CIFailure](pyjson.O("handoff_attempts", 1)), nil).Once()
				f.db.EXPECT().RecordRequiredCheckHandoffAttempt(fixtureRunID(12), key, true).Run(func(string, string, bool) { order = append(order, "delivered") }).Return(fixtureAs[store.CIFailure](record), nil).Once()
			}
			claimed := f.claim()
			method := "Conflict"
			args := []any{fixtureMatch[*store.WatcherRun](claimed), f.s.reality}
			if kind == "ci_classification" {
				method = "CIClassification"
				args = append(args, []string{f.s.reality.RequiredChecks[0].FailureKey(f.s.reality.HeadSHA)})
			}
			f.h.On(method, args...).Run(func(mock.Arguments) { order = append(order, "dispatch") }).Return(fixtureDelivery(pyjson.O()), nil).Once()
			want := f.transition("fixing", func(md *pyjson.Object) {
				order = append(order, "transition")
				require.Equal(t, "delivered", objectOrEmpty(md.Get(deliveryKey)).Get("state"))
			})
			got, e := f.s.reconcile()
			require.NoError(t, e)
			requireFixture(t, want, got)
			expected := []string{"obsolete", "prune", "upsert", "dispatch", "transition"}
			if kind == "ci_classification" {
				expected = []string{"obsolete", "prune", "upsert", "attempt", "dispatch", "delivered", "transition"}
			}
			require.Equal(t, expected, order)
		})
	}
}

// app.pr_watcher.reconcile_pr_run: Part 12/13 owns these terminal outcomes.
// No review writes or transitions belong to this part's falls-through cases.
func TestCIFallsThrough(t *testing.T) {
	for _, tc := range []string{"superseded_green", "pending_passive", "conflict_recovered", "unknown_mergeability", "stale_terminal_transition"} {
		t.Run(tc, func(t *testing.T) {
			f := newCITest(t)
			f.s.reality.RequiredChecks[0].Bucket = "pass"
			f.s.reality.CIGreen = true
			if tc == "pending_passive" {
				f.s.reality.RequiredChecks[0].Bucket = "pending"
				f.s.reality.CIGreen = false
			}
			marker := pyjson.O("pr_number", 45, "head_sha", "oldsha", "base_branch", "main", "delivery_failures", 0)
			fixtureSet(f.s.run, "metadata", pyjson.O(conflictMarkerKey, marker))
			if tc == "conflict_recovered" {
				f.s.reality.Mergeable = "MERGEABLE"
			}
			if tc == "unknown_mergeability" {
				f.s.reality.Mergeable = "UNKNOWN"
			}
			f.binding()
			for _, step := range []func() (*store.WatcherRun, bool, error){f.s.ciBinding, f.s.conflict, f.s.ciDecisions} {
				f.result(step, fixtureJSON(f.s.current), false)
			}
			requireFixture(t, marker, objectOrEmpty(fixtureJSON(f.s.current).Get("metadata")).Get(conflictMarkerKey))
		})
	}
}

// app.pr_watcher.reconcile_pr_run: an inactive group doesn't prevent another
// group from rerunning, and groups follow sorted failure-key insertion order.
func TestCIRetryGroups(t *testing.T) {
	for _, mode := range []string{"separate_runs", "pending_group", "incomplete_group", "non_actions"} {
		t.Run(mode, func(t *testing.T) {
			f := newCITest(t)
			checks := []RequiredCheck{f.s.reality.RequiredChecks[0], {Name: "lint", URL: "https://github.com/o/r/actions/runs/2/job/30", Bucket: "fail", State: "FAILURE"}}
			if mode == "non_actions" {
				checks[0].URL = "https://external/check/a"
				checks[1].URL = "https://external/check/b"
			}
			sort.Slice(checks, func(i, j int) bool {
				return checks[i].FailureKey(f.s.reality.HeadSHA) < checks[j].FailureKey(f.s.reality.HeadSHA)
			})
			f.s.reality.RequiredChecks = checks
			records := []*pyjson.Object{}
			for _, c := range checks {
				r := f.record("retryable_external")
				r.Set("failure_key", c.FailureKey(f.s.reality.HeadSHA))
				r.Set("check_name", c.Name)
				r.Set("check_url", c.URL)
				records = append(records, r)
			}
			f.records(records[1], records[0])
			if mode == "pending_group" {
				pending := checks[0]
				pending.Bucket = "pending"
				pending.Name = "pending"
				f.s.reality.RequiredChecks = append(f.s.reality.RequiredChecks, pending)
			}
			var order []string
			for i, c := range checks {
				if mode == "pending_group" && i == 0 {
					continue
				}
				target := f.s.ciClient.ActionsJobRef(c.URL, "o/r")
				o := &ActionsJobObservation{State: AssociatedComplete, Target: target}
				if mode == "incomplete_group" && i == 0 {
					o.State = AssociatedIncomplete
				}
				f.v.EXPECT().ValidateCIRetry(mock.Anything, f.s.reality, c).Run(func(*store.WatcherRun, PRReality, RequiredCheck) { order = append(order, "validate:"+c.Name) }).Return(o, nil).Once()
				if target != nil {
					f.db.EXPECT().ClearCIRetryValidationUnavailable(fixtureRunID(12), 45, f.s.reality.HeadSHA, target.RunID).Return(f.s.current, nil).Once()
				}
				if mode == "incomplete_group" && i == 0 {
					continue
				}
				spent := fixtureJSON(f.s.current).Copy()
				spent.Set("ci_retry_attempts", i+1)
				spend := f.db.EXPECT().BeginCIRemediation(fixtureRunID(12), []string{c.FailureKey(f.s.reality.HeadSHA)}, "retry", 1).Run(func(string, []string, string, int) { order = append(order, "spend:"+c.Name) }).Return(fixtureAs[store.WatcherRun](spent), nil).Once()
				f.retry.EXPECT().RetryCI(fixtureMatch[*store.WatcherRun](spent), c, *o).Run(func(*store.WatcherRun, RequiredCheck, ActionsJobObservation) { order = append(order, "rerun:"+c.Name) }).Return(true, nil).Once().NotBefore(spend)
			}
			want := f.transition("pr_watching", nil)
			f.result(f.s.ciDecisions, want, true)
			expected := []string{}
			for i, c := range checks {
				if mode == "pending_group" && i == 0 {
					continue
				}
				expected = append(expected, "validate:"+c.Name)
				if mode != "incomplete_group" || i != 0 {
					expected = append(expected, "spend:"+c.Name, "rerun:"+c.Name)
				}
			}
			require.Equal(t, expected, order)
		})
	}
}

// app.pr_watcher.reconcile_pr_run: pruning retains both current run episodes;
// pending passes must never clear or increment either episode.
func TestCIPendingPreservesEpisodes(t *testing.T) {
	f := newCITest(t)
	episodes := pyjson.O("45:abcdef1234567:10", pyjson.O("attempts", 2), "45:abcdef1234567:2", pyjson.O("attempts", 1))
	fixtureSet(f.s.run, "metadata", pyjson.O(store.CIRetryValidationMetadataKey, episodes))
	c := f.s.reality.RequiredChecks[0]
	c.Name = "pending sibling"
	c.Bucket = "pending"
	f.s.reality.RequiredChecks = append(f.s.reality.RequiredChecks, c)
	r := f.record("retryable_external")
	f.records(r)
	f.binding()
	f.result(f.s.ciBinding, fixtureJSON(f.s.current), false)
	want := f.transition("pr_watching", nil)
	f.result(f.s.ciDecisions, want, true)
	require.NotContains(t, fixtureJSON(f.s.metadata).Keys(), store.CIRetryValidationMetadataKey)
}

// app.pr_watcher.reconcile_pr_run: transient episodes are scoped by run ID;
// threshold and retention storage behavior is covered at internal/store.
func TestCITransientRunIdentity(t *testing.T) {
	for _, id := range []string{"10", "2"} {
		t.Run(id, func(t *testing.T) {
			f := newCITest(t)
			f.records(f.record("retryable_external"))
			current := *f.s.run
			f.s.current = &current
			fixtureSet(f.s.current, "status", "pr_open")
			o := &ActionsJobObservation{State: TransientUnavailable, Target: &ActionsJobRef{id, "20"}, Reason: "outage"}
			f.v.EXPECT().ValidateCIRetry(fixtureMatch[*store.WatcherRun](f.s.current), f.s.reality, f.s.reality.RequiredChecks[0]).Return(o, nil).Once()
			row := fixtureJSON(f.s.current).Copy()
			f.db.EXPECT().RecordCIRetryValidationUnavailable(fixtureRunID(12), mock.MatchedBy(func(v store.CIRetryUnavailable) bool {
				return v.ActionsRunID == id && v.ExpectedStatus == "pr_open" && v.Maximum == 3
			})).Return(store.CIRetryMutation{Run: fixtureAs[store.WatcherRun](row), Applied: true}, nil).Once()
			f.result(f.s.ciDecisions, row, true)
		})
	}
}

// app.pr_watcher.reconcile_pr_run: preserve DB order and the exact '; ' join.
func TestCIJudgmentJoin(t *testing.T) {
	f := newCITest(t)
	c := RequiredCheck{Name: "lint", URL: "https://external/lint", State: "FAILURE", Bucket: "fail"}
	f.s.reality.RequiredChecks = append(f.s.reality.RequiredChecks, c)
	first := f.record("needs_user_judgment")
	first.Set("user_action", "Set OPENAI_API_KEY")
	second := first.Copy()
	second.Set("failure_key", c.FailureKey(f.s.reality.HeadSHA))
	second.Set("check_name", c.Name)
	second.Set("check_url", c.URL)
	second.Set("user_action", nil)
	f.records(second, first)
	want := f.blocked("Required CI needs user action: lint (https://external/lint): None; test (https://github.com/o/r/actions/runs/10/job/20): Set OPENAI_API_KEY", nil)
	f.result(f.s.ciDecisions, want, true)
}

// app.pr_watcher.reconcile_pr_run: the largest attempted count owns the cap,
// and the complete key list retains DB order rather than sorted-key order.
func TestCIHandoffMaximum(t *testing.T) {
	f := newCITest(t)
	c := RequiredCheck{Name: "lint", URL: "https://external/lint", State: "FAILURE", Bucket: "fail"}
	f.s.reality.RequiredChecks = append(f.s.reality.RequiredChecks, c)
	first := f.record(nil)
	second := first.Copy()
	second.Set("failure_key", c.FailureKey(f.s.reality.HeadSHA))
	f.records(second, first)
	keys := failureKeys(fixtureRows[store.CIFailure]([]*pyjson.Object{second, first}))
	var attempts []*mock.Call
	for i, key := range keys {
		attempts = append(attempts, f.db.On("RecordRequiredCheckHandoffAttempt", fixtureRunID(12), key, false).Return(&store.CIFailure{HandoffAttempts: 2 - i}, nil).Once())
	}
	claimed := f.claim()
	f.db.ExpectedCalls[len(f.db.ExpectedCalls)-1].NotBefore(attempts[0], attempts[1])
	f.h.EXPECT().CIClassification(fixtureMatch[*store.WatcherRun](claimed), f.s.reality, keys).Return(fixtureDelivery(nil), herdr.Failure(herdr.ClassAgentBlocked, "wait", nil)).Once()
	want := f.blocked("Terminal required CI failure classification could not be delivered to the PM pane after 2 attempts: "+keys[0]+", "+keys[1], nil)
	f.result(f.s.ciDecisions, want, true)
}
