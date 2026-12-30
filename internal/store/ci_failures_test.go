package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

const ciHead = "abcdef0123456789abcdef0123456789abcdef01"

func ciObservation(key string) RequiredCheckFailure {
	return RequiredCheckFailure{FailureKey: key, PRNumber: 7, HeadSHA: ciHead, CheckName: "test", CheckURL: "https://example.test/job", CheckState: "FAILURE", CheckBucket: "fail", Evidence: []CheckFailureEvidence{{Source: "check", Message: "failure"}}}
}

func TestReadCIFailuresHistoricalEvidence(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	const historicalKey = "0123456789abcdef"
	const historicalEvidence = `["old CI log",null,{"message":42,"legacy_field":"retain"}]`
	watcherExec(t, s, `INSERT INTO required_check_failures (
 agent_run_id, failure_key, pr_number, head_sha, check_name, check_url, check_state, check_bucket,
 evidence, classification, resolution_status, decision_summary, decision_refs
) SELECT run_id, $1, 7, 'bbbbbbb', 'historical check', 'https://example.test/old', 'FAILURE', 'fail',
 $2::jsonb, 'obsolete', 'obsolete', 'superseded by new HEAD', '["old CI log"]'::jsonb
 FROM agent_runs WHERE repository_full_name='o/r' AND github_issue_number=1`, historicalKey, historicalEvidence)
	current := ciObservation("1123456789abcdef")
	_, err := s.UpsertRequiredCheckFailure(testRunID(t, s, "o/r", 1), current)
	require.NoError(t, err)

	rows, err := s.ReadCIFailures(testRunID(t, s, "o/r", 1))
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, historicalKey, rows[0].Key)
	require.Equal(t, "obsolete", rows[0].ResolutionStatus)
	raw, err := json.Marshal(rows[0].Evidence)
	require.NoError(t, err)
	require.JSONEq(t, historicalEvidence, string(raw))
	require.Equal(t, current.FailureKey, rows[1].Key)
	require.Equal(t, "unresolved", rows[1].ResolutionStatus)
	require.Len(t, rows[1].Evidence, 1)
	require.Equal(t, "check", rows[1].Evidence[0].Source)
	require.Equal(t, "failure", rows[1].Evidence[0].Message)
}

// app.agent_runs.upsert_required_check_failure, obsolete and handoff.
func TestRequiredCheckFailures(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	f := ciObservation("0123456789abcdef")
	first, err := s.UpsertRequiredCheckFailure(testRunID(t, s, "o/r", 1), f)
	require.NoError(t, err)
	require.Equal(t, "unresolved", fixtureJSON(first).Get("resolution_status"))
	_, err = s.CommandClassifyCI(testRunID(t, s, "o/r", 1), f.FailureKey, "valid_must_fix", "fix it", []string{"log"}, "")
	require.NoError(t, err)
	f.HeadSHA = "bbbbbbb"
	f.PRNumber = 8
	f.CheckName = "renamed"
	f.CheckURL = "new"
	f.CheckState = "CANCELLED"
	f.CheckBucket = "cancel"
	workflow := "workflow"
	f.WorkflowName = &workflow
	f.Evidence = []CheckFailureEvidence{}
	updated, err := s.UpsertRequiredCheckFailure(testRunID(t, s, "o/r", 1), f)
	require.NoError(t, err)
	for _, key := range []string{"head_sha", "pr_number", "check_name", "check_url", "first_seen_at"} {
		require.True(t, pyjson.Equal(fixtureJSON(first).Get(key), fixtureJSON(updated).Get(key)), key)
	}
	require.Equal(t, "valid_must_fix", fixtureJSON(updated).Get("classification"))
	require.Equal(t, "CANCELLED", fixtureJSON(updated).Get("check_state"))
	require.Equal(t, "cancel", fixtureJSON(updated).Get("check_bucket"))
	require.Equal(t, workflow, fixtureJSON(updated).Get("workflow_name"))
	require.True(t, pyjson.Equal([]any{}, fixtureJSON(updated).Get("evidence")))
	for _, delivered := range []bool{false, false, true, true} {
		updated, err = s.RecordRequiredCheckHandoffAttempt(testRunID(t, s, "o/r", 1), f.FailureKey, delivered)
		require.NoError(t, err)
		require.True(t, pyjson.Equal(fixtureJSON(updated).Get("handoff_attempts"), 2) || !delivered)
	}
	at := fixtureJSON(updated).Get("handed_off_at")
	updated, err = s.RecordRequiredCheckHandoffAttempt(testRunID(t, s, "o/r", 1), f.FailureKey, true)
	require.NoError(t, err)
	require.Equal(t, at, fixtureJSON(updated).Get("handed_off_at"))
	other := ciObservation("1123456789abcdef")
	_, err = s.UpsertRequiredCheckFailure(testRunID(t, s, "o/r", 1), other)
	require.NoError(t, err)
	current := ciObservation("2123456789abcdef")
	current.HeadSHA = "bbbbbbb"
	_, err = s.UpsertRequiredCheckFailure(testRunID(t, s, "o/r", 1), current)
	require.NoError(t, err)
	rows, err := s.MarkRequiredCheckFailuresObsolete(testRunID(t, s, "o/r", 1), 7, "bbbbbbb")
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, "obsolete", fixtureJSON(row).Get("resolution_status"))
		require.NotNil(t, fixtureJSON(row).Get("resolved_at"))
		if fixtureJSON(row).Get("failure_key") == other.FailureKey {
			require.Equal(t, "obsolete", fixtureJSON(row).Get("classification"))
			require.Equal(t, "Observed head was superseded before remediation", fixtureJSON(row).Get("decision_summary"))
			require.True(t, pyjson.Equal([]any{"PR #7 current head bbbbbbb"}, fixtureJSON(row).Get("decision_refs")))
		} else {
			require.Equal(t, "valid_must_fix", fixtureJSON(row).Get("classification"))
			require.Equal(t, "fix it", fixtureJSON(row).Get("decision_summary"))
			require.True(t, pyjson.Equal([]any{"log"}, fixtureJSON(row).Get("decision_refs")))
		}
	}
	rows, err = s.MarkRequiredCheckFailuresObsolete(testRunID(t, s, "o/r", 1), 7, "bbbbbbb")
	require.NoError(t, err)
	require.Empty(t, rows)
	_, err = s.UpsertRequiredCheckFailure(testRunID(t, s, "o/r", 99), other)
	watcherError(t, err, "AgentRunNotFound", "agent_runs row was not found for CI failure upsert")
	_, err = s.RecordRequiredCheckHandoffAttempt(testRunID(t, s, "o/r", 1), "ffffffffffffffff", false)
	watcherError(t, err, "RuntimeError", "required-check failure 'ffffffffffffffff' not found")
}

// app.agent_runs.begin_ci_remediation: atomic two-CTE update, independent budgets.
func TestBeginCIRemediation(t *testing.T) {
	for _, kind := range []string{"fix", "retry"} {
		t.Run(kind, func(t *testing.T) {
			s, _ := testStore(t)
			watcherSeed(t, s, 1)
			classification, resolution, counter := "valid_must_fix", "remediation_started", "ci_fix_attempts"
			if kind == "retry" {
				classification, resolution, counter = "retryable_external", "retry_requested", "ci_retry_attempts"
			}
			key, unclassified := "0123456789abcdef", "1123456789abcdef"
			for _, k := range []string{key, unclassified} {
				_, err := s.UpsertRequiredCheckFailure(testRunID(t, s, "o/r", 1), ciObservation(k))
				require.NoError(t, err)
			}
			_, err := s.CommandClassifyCI(testRunID(t, s, "o/r", 1), key, classification, "decision", []string{"log"}, "")
			require.NoError(t, err)
			_, err = s.BeginCIRemediation(testRunID(t, s, "o/r", 1), []string{key, unclassified}, kind, 2)
			watcherError(t, err, "RuntimeError", "CI "+kind+" allowance exhausted or failures are stale/unclassified")
			require.True(t, pyjson.Equal(watcherRun(t, s).Get(counter), 0))
			row, err := s.BeginCIRemediation(testRunID(t, s, "o/r", 1), []string{key, key}, kind, 1)
			require.NoError(t, err)
			require.True(t, pyjson.Equal(fixtureJSON(row).Get(counter), 1))
			require.True(t, pyjson.Equal(fixtureJSON(row).Get("pr_review_fix_rounds"), 0))
			failures, err := s.ReadCIFailures(testRunID(t, s, "o/r", 1))
			require.NoError(t, err)
			require.Equal(t, resolution, fixtureJSON(failures[0]).Get("resolution_status"))
			require.True(t, pyjson.Equal(fixtureJSON(failures[0]).Get("attempt_count"), 1))
			require.True(t, pyjson.Equal(fixtureJSON(failures[1]).Get("attempt_count"), 0))
			watcherExec(t, s, "UPDATE required_check_failures SET resolution_status='classified' WHERE failure_key=$1", key)
			_, err = s.BeginCIRemediation(testRunID(t, s, "o/r", 1), []string{key}, kind, 1)
			watcherError(t, err, "RuntimeError", "CI "+kind+" allowance exhausted or failures are stale/unclassified")
		})
	}
}

// app.agent_runs validators and tests.test_agent_runs.TestCiRetryValidationIdentifiers.
func TestCIIdentifiers(t *testing.T) {
	for _, head := range []string{"abcdef0", "ABCDEF0", strings.Repeat("a", 64)} {
		key, err := CIRetryValidationEpisodeKey(7, head, "12")
		require.NoError(t, err)
		require.Equal(t, "7:"+strings.ToLower(head)+":12", key)
	}
	for _, head := range []string{"abcdef", "abcdefg", strings.Repeat("a", 65), "abcdef0\n", "éabcdef0", "abcdef0é"} {
		_, err := CIRetryValidationEpisodeKey(7, head, "1")
		watcherError(t, err, "ValueError", "head_sha must be a 7-64 character hexadecimal SHA")
	}
	for _, id := range []string{"0", "٢", "1٢", "01", "-1", "1\n", "é1", "1é"} {
		_, err := CIRetryValidationEpisodeKey(7, ciHead, id)
		watcherError(t, err, "ValueError", "actions_run_id must be a positive decimal id")
		s := &Store{}
		f := ciRetry()
		f.ActionsRunID = id
		_, err = s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), f)
		watcherError(t, err, "ValueError", "actions_run_id must be a positive decimal id")
		_, err = s.PruneCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), CIRetryPrune{PRNumber: 7, CurrentHeadSHA: ciHead, CurrentActionsRunIDs: []string{id}})
		watcherError(t, err, "ValueError", "current_actions_run_ids must contain positive decimal ids")
	}
	for _, status := range []string{"blocked", "done", "cancelled"} {
		s := &Store{}
		f := ciRetry()
		f.ExpectedStatus = status
		_, err := s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), f)
		require.Error(t, err)
		_, err = s.PruneCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), CIRetryPrune{PRNumber: 7, CurrentHeadSHA: ciHead, ExpectedStatus: status})
		require.Error(t, err)
	}
	for _, key := range []string{"0123456789abcde", "0123456789abcdef0", "0123456789abcdeF", "0123456789abcdef\n", "é0123456789abcdef", "0123456789abcdefé"} {
		f := ciObservation(key)
		_, err := (&Store{}).UpsertRequiredCheckFailure(testRunID(t, (&Store{}), "o/r", 1), f)
		watcherError(t, err, "ValueError", "failure_key must be 16 lowercase hexadecimal characters")
	}
}

func ciRetry() CIRetryUnavailable {
	return CIRetryUnavailable{PRNumber: 7, HeadSHA: ciHead, ActionsRunID: "1", LastError: "\x1c outage \u3000", Maximum: 3, BlockReason: "\x1c validation unavailable \u3000"}
}
func ciEpisode(pr int, head, id string, attempts int) *pyjson.Object {
	return pyjson.O("pr_number", pr, "head_sha", head, "actions_run_id", id, "attempts", attempts, "last_error", "outage")
}
func ciEpisodes(row *pyjson.Object) *pyjson.Object {
	return reviewObject(reviewObject(row.Get("metadata")).Get(CIRetryValidationMetadataKey))
}
func ciSeedEpisodes(t *testing.T, s *Store, episodes any) {
	t.Helper()
	raw, err := reviewJSON(pyjson.O(CIRetryValidationMetadataKey, episodes))
	require.NoError(t, err)
	watcherExec(t, s, "UPDATE agent_runs SET metadata=metadata || $1::jsonb,locked_by='worker',lease_until=now()+interval '1 hour'", raw)
}

// app.agent_runs.record_ci_retry_validation_unavailable; attempts maximum-1/maximum.
func TestCIRetryAttempts(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	f := ciRetry()
	f.HeadSHA = strings.ToUpper(ciHead)
	f.Metadata = &WatcherMetadata{Watcher: &PRWatcherObservation{Verified: true}}
	key, _ := CIRetryValidationEpisodeKey(7, ciHead, "1")
	ciSeedEpisodes(t, s, pyjson.O(key, ciEpisode(7, ciHead, "1", 1)))
	result, err := s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), f)
	require.NoError(t, err)
	require.True(t, result.Applied)
	require.False(t, result.EnteredBlocked)
	require.Equal(t, "pr_watching", fixtureJSON(result.Run).Get("status"))
	require.NotNil(t, fixtureJSON(result.Run).Get("lease_until"))
	entry := reviewObject(ciEpisodes(watcherRun(t, s)).Get(key))
	require.Equal(t, ciHead, entry.Get("head_sha"))
	require.Equal(t, "outage", entry.Get("last_error"))
	require.True(t, pyjson.Equal(entry.Get("attempts"), 2))
	require.True(t, result.Run.Metadata.Watcher.Verified)
	require.Equal(t, "preserve", reviewObject(watcherRun(t, s).Get("metadata")).Get("unmanaged"))
	result, err = s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), f)
	require.NoError(t, err)
	require.True(t, result.Applied)
	require.True(t, result.EnteredBlocked)
	require.Equal(t, "validation unavailable", fixtureJSON(result.Run).Get("block_reason"))
	require.Nil(t, fixtureJSON(result.Run).Get("locked_by"))
	require.Nil(t, fixtureJSON(result.Run).Get("lease_until"))
	require.True(t, pyjson.Equal(reviewObject(ciEpisodes(watcherRun(t, s)).Get(key)).Get("attempts"), 3))
	before := result.Run
	result, err = s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), f)
	require.NoError(t, err)
	require.False(t, result.Applied)
	require.False(t, result.EnteredBlocked)
	require.True(t, fixtureEqual(before, result.Run))
	result, err = s.PruneCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), CIRetryPrune{PRNumber: 7, CurrentHeadSHA: ciHead})
	require.NoError(t, err)
	require.False(t, result.Applied)
	require.True(t, fixtureEqual(before, result.Run))
	row, err := s.ClearCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), 7, strings.ToUpper(ciHead), "1")
	require.NoError(t, err)
	require.Empty(t, ciEpisodes(watcherRun(t, s)).Fields)
	require.Equal(t, "blocked", fixtureJSON(row).Get("status"))
}

// test_pr_watcher.test_ci_retention_keeps_live_attempts_and_fails_closed_on_overflow.
func TestCIRetryRetention(t *testing.T) {
	for _, method := range []string{"record", "prune"} {
		for _, count := range []int{32, 33} {
			t.Run(fmt.Sprintf("%s/%d", method, count), func(t *testing.T) {
				s, _ := testStore(t)
				watcherSeed(t, s, 1)
				episodes := pyjson.O()
				ids := []string{}
				for i := 1; i <= count; i++ {
					id := fmt.Sprint(i)
					key, _ := CIRetryValidationEpisodeKey(7, ciHead, id)
					episodes.Set(key, ciEpisode(7, ciHead, id, 1))
					ids = append(ids, id)
				}
				episodes.Set("malformed-key", ciEpisode(7, ciHead, "999", 999))
				ciSeedEpisodes(t, s, episodes)
				var result CIRetryMutation
				var err error
				if method == "record" {
					f := ciRetry()
					f.Maximum = 9
					result, err = s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), f)
				} else {
					result, err = s.PruneCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), CIRetryPrune{PRNumber: 7, CurrentHeadSHA: strings.ToUpper(ciHead), CurrentActionsRunIDs: append(ids, "1")})
				}
				require.NoError(t, err)
				require.True(t, result.Applied)
				require.Len(t, ciEpisodes(watcherRun(t, s)).Fields, count)
				if count == 32 {
					require.False(t, result.EnteredBlocked)
					require.Equal(t, "pr_watching", fixtureJSON(result.Run).Get("status"))
					require.NotNil(t, fixtureJSON(result.Run).Get("lease_until"))
				} else {
					require.True(t, result.EnteredBlocked)
					require.Nil(t, fixtureJSON(result.Run).Get("lease_until"))
					require.Nil(t, fixtureJSON(result.Run).Get("locked_by"))
					require.Equal(t, "Required CI retry validation has 33 live episodes for PR #7 head "+ciHead+", exceeding the retained-entry cap of 32; reduce or consolidate current Actions runs, then re-enqueue the issue", fixtureJSON(result.Run).Get("block_reason"))
				}
				key, _ := CIRetryValidationEpisodeKey(7, ciHead, "1")
				want := 1
				if method == "record" {
					want = 2
				}
				require.True(t, pyjson.Equal(reviewObject(ciEpisodes(watcherRun(t, s)).Get(key)).Get("attempts"), want))
			})
		}
	}
}

// Both CTEs partition live/other PRs, retaining others by attempts DESC, key.
func TestCIRetrySelectivePrune(t *testing.T) {
	for _, method := range []string{"record", "prune"} {
		t.Run(method, func(t *testing.T) {
			s, _ := testStore(t)
			watcherSeed(t, s, 1)
			episodes := pyjson.O()
			add := func(pr int, head, id string, attempts int) string {
				key, _ := CIRetryValidationEpisodeKey(pr, head, id)
				episodes.Set(key, ciEpisode(pr, head, id, attempts))
				return key
			}
			live := add(7, ciHead, "1", 1)
			oldHead := add(7, "bbbbbbb", "2", 100)
			oldRun := add(7, ciHead, "3", 100)
			best := add(8, ciHead, "1", 9)
			tieFirst := add(8, ciHead, "2", 5)
			tieLast := add(8, ciHead, "3", 5)
			low := add(9, ciHead, "1", 1)
			for i, bad := range []any{nil, "bad", pyjson.O(), ciEpisode(7, ciHead, "7", -1), ciEpisode(7, ciHead, "8", 1000000000)} {
				episodes.Set(fmt.Sprint("bad", i), bad)
			}
			ciSeedEpisodes(t, s, episodes)
			var err error
			if method == "record" {
				f := ciRetry()
				f.Maximum = 99
				f.RetainedCap = new(5)
				_, err = s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), f)
			} else {
				_, err = s.PruneCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), CIRetryPrune{PRNumber: 7, CurrentHeadSHA: ciHead, CurrentActionsRunIDs: []string{"1", "1"}, RetainedCap: new(3)})
			}
			require.NoError(t, err)
			retained := ciEpisodes(watcherRun(t, s))
			require.NotNil(t, retained.Get(live))
			require.NotNil(t, retained.Get(best))
			require.Nil(t, retained.Get(low))
			require.Nil(t, retained.Get(tieLast))
			require.NotNil(t, retained.Get(tieFirst))
			if method == "prune" {
				require.Len(t, retained.Fields, 3)
				require.Nil(t, retained.Get(oldHead))
				require.Nil(t, retained.Get(oldRun))
			} else {
				require.Len(t, retained.Fields, 5)
				require.NotNil(t, retained.Get(oldHead))
				require.NotNil(t, retained.Get(oldRun))
			}
		})
	}
}

// app.agent_runs validation runs before SQL, including Python strip and bool types.
func TestCIInputValidation(t *testing.T) {
	s := &Store{}
	for _, tc := range []struct {
		change  func(*RequiredCheckFailure)
		message string
	}{
		{func(f *RequiredCheckFailure) { f.CheckBucket = "success" }, "check_bucket must be fail or cancel"},
		{func(f *RequiredCheckFailure) { f.HeadSHA = "abcdefg" }, "head_sha must be a 7-64 character hexadecimal SHA"},
		{func(f *RequiredCheckFailure) { f.CheckName = "\x1c\u3000" }, "check_name and check_url must be non-empty"},
		{func(f *RequiredCheckFailure) { f.CheckURL = "\x1c\u3000" }, "check_name and check_url must be non-empty"},
	} {
		f := ciObservation("0123456789abcdef")
		tc.change(&f)
		_, err := s.UpsertRequiredCheckFailure(testRunID(t, s, "o/r", 1), f)
		watcherError(t, err, "ValueError", tc.message)
	}
	for _, key := range []string{"0123456789abcdef", "aaaaaaaaaaaaaaaa", "0000000000000000"} {
		require.NoError(t, validateCIFailureKey(key))
	}
	for _, bad := range []int{-1, 0} {
		f := ciRetry()
		f.Maximum = bad
		_, err := s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), f)
		watcherError(t, err, "ValueError", "maximum must be an integer > 0")
		f = ciRetry()
		f.RetainedCap = new(bad)
		_, err = s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), f)
		watcherError(t, err, "ValueError", "retained_cap must be an integer > 0")
		_, err = s.PruneCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), CIRetryPrune{PRNumber: 7, CurrentHeadSHA: ciHead, RetainedCap: new(bad)})
		watcherError(t, err, "ValueError", "retained_cap must be an integer > 0")
		if !pyjson.Equal(bad, 0) {
			_, err = s.BeginCIRemediation(testRunID(t, s, "o/r", 1), []string{"0123456789abcdef"}, "fix", bad)
			watcherError(t, err, "ValueError", "maximum must be an integer >= 0")
		}
	}
	_, err := s.BeginCIRemediation(testRunID(t, s, "o/r", 1), nil, "other", 1)
	watcherError(t, err, "ValueError", "kind must be fix or retry")
	_, err = s.BeginCIRemediation(testRunID(t, s, "o/r", 1), nil, "fix", 0)
	watcherError(t, err, "ValueError", "at least one failure_key is required")
	for _, field := range []string{"last_error", "block_reason"} {
		f := ciRetry()
		if field == "last_error" {
			f.LastError = "\u3000\x1c"
		} else {
			f.BlockReason = "\u3000\x1c"
		}
		_, err = s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), f)
		watcherError(t, err, "ValueError", "last_error and block_reason must be non-empty")
	}
	for _, head := range []string{"abcdefg", "abcdef", "abcdef0\n", "éabcdef0", "abcdef0é"} {
		_, err = s.PruneCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), CIRetryPrune{PRNumber: 7, CurrentHeadSHA: head})
		watcherError(t, err, "ValueError", "current_head_sha must be a 7-64 character hexadecimal SHA")
	}
}

// _ci_retry_validation_valid_entry_sql: malformed values with canonical keys
// exercise every typed predicate independently of key validation.
func TestCIRetryMalformedEntries(t *testing.T) {
	for _, method := range []string{"record", "prune"} {
		t.Run(method, func(t *testing.T) {
			s, _ := testStore(t)
			watcherSeed(t, s, 1)
			episodes := pyjson.O()
			changes := []func(*pyjson.Object){
				func(e *pyjson.Object) { e.Set("pr_number", "8") },
				func(e *pyjson.Object) { e.Set("pr_number", 0) },
				func(e *pyjson.Object) { e.Set("head_sha", 7) },
				func(e *pyjson.Object) { e.Set("head_sha", "bad") },
				func(e *pyjson.Object) { e.Set("actions_run_id", 1) },
				func(e *pyjson.Object) { e.Set("actions_run_id", "0") },
				func(e *pyjson.Object) { e.Set("attempts", "1") },
				func(e *pyjson.Object) { e.Set("attempts", -1) },
				func(e *pyjson.Object) { e.Set("attempts", 1000000000) },
				func(e *pyjson.Object) { e.Set("last_error", nil) },
				func(e *pyjson.Object) { e.Set("attempts", true) },
			}
			for i, change := range changes {
				id := fmt.Sprint(i + 10)
				e := ciEpisode(8, ciHead, id, 1)
				change(e)
				key, _ := CIRetryValidationEpisodeKey(8, ciHead, id)
				episodes.Set(key, e)
			}
			validKey, _ := CIRetryValidationEpisodeKey(8, ciHead, "1")
			episodes.Set(validKey, ciEpisode(8, strings.ToUpper(ciHead), "1", 0))
			ciSeedEpisodes(t, s, episodes)
			var err error
			if method == "record" {
				_, err = s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), ciRetry())
			} else {
				_, err = s.PruneCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), CIRetryPrune{PRNumber: 7, CurrentHeadSHA: ciHead})
			}
			require.NoError(t, err)
			require.NotNil(t, ciEpisodes(watcherRun(t, s)).Get(validKey))
			count := 1
			if method == "record" {
				count = 2
			}
			require.Len(t, ciEpisodes(watcherRun(t, s)).Fields, count)
		})
	}
}

// Scalar maps and malformed attempt counts follow the Python SQL fallback.
func TestCIRetryMapRecoveryAndClear(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	key, _ := CIRetryValidationEpisodeKey(7, ciHead, "1")
	for _, old := range []any{nil, "broken", []any{}, pyjson.O(key, pyjson.O("attempts", "bad")), pyjson.O(key, pyjson.O("attempts", 1000000000))} {
		ciSeedEpisodes(t, s, old)
		_, err := s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), ciRetry())
		require.NoError(t, err)
		require.True(t, pyjson.Equal(reviewObject(ciEpisodes(watcherRun(t, s)).Get(key)).Get("attempts"), 1))
	}
	f := ciRetry()
	f.ActionsRunID = "2"
	_, err := s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), f)
	require.NoError(t, err)
	_, err = s.ClearCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), 7, ciHead, "1")
	require.NoError(t, err)
	require.Len(t, ciEpisodes(watcherRun(t, s)).Fields, 1)
	require.Nil(t, ciEpisodes(watcherRun(t, s)).Get(key))
	_, err = s.ClearCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), 7, ciHead, "1")
	require.NoError(t, err)
	require.Len(t, ciEpisodes(watcherRun(t, s)).Fields, 1)
	ciSeedEpisodes(t, s, "broken")
	_, err = s.ClearCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), 7, ciHead, "1")
	require.NoError(t, err)
	require.Empty(t, ciEpisodes(watcherRun(t, s)).Fields)
	ciSeedEpisodes(t, s, "broken")
	result, err := s.PruneCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), CIRetryPrune{PRNumber: 7, CurrentHeadSHA: ciHead})
	require.NoError(t, err)
	require.True(t, result.Applied)
	require.Empty(t, ciEpisodes(watcherRun(t, s)).Fields)
	for _, status := range commandActive {
		watcherExec(t, s, "UPDATE agent_runs SET status=$1", status)
		f := ciRetry()
		f.ExpectedStatus = status
		result, err := s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), f)
		require.NoError(t, err)
		require.True(t, result.Applied)
		_, err = s.ClearCIRetryValidationUnavailable(testRunID(t, s, "o/r", 1), 7, ciHead, "1")
		require.NoError(t, err)
	}
	_, err = s.RecordCIRetryValidationUnavailable(testRunID(t, s, "o/r", 99), ciRetry())
	watcherError(t, err, "AgentRunNotFound", "agent_runs row was not found")
	_, err = s.PruneCIRetryValidationUnavailable(testRunID(t, s, "o/r", 99), CIRetryPrune{PRNumber: 7, CurrentHeadSHA: ciHead})
	watcherError(t, err, "AgentRunNotFound", "agent_runs row was not found")
	_, err = s.ClearCIRetryValidationUnavailable(testRunID(t, s, "o/r", 99), 7, ciHead, "1")
	watcherError(t, err, "AgentRunNotFound", "agent_runs row was not found")
}
