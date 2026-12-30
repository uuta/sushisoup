package store

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

const legacyMetadataKeys = `observations resume_delivery pr_review_comments supervisor_closeout
local_review_fix_round_counter local_review_fix_round_resets local_review_recovery recovery
operator_canary_completion manual_recovery supervisor_cancel cancelled_by
local_review_legacy_union_reconciliations manual_recovery_2 engineer_blocker conflict_resolution
operator_resume operator_recovery local_review_loop_reset pm_manual_reconciliation
manual_pr_watch_reconciliation human_recovery supervisor_continuation`

func TestLegacyMetadataMigration(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	keys := strings.Fields(legacyMetadataKeys)
	require.Len(t, keys, 23)
	values := []any{nil, true, false, "日本語\n\"value\"", 123, []any{}, pyjson.O(),
		[]any{nil, "nested", pyjson.O("recovery", 7)}, pyjson.O("observations", []any{1, 2})}
	before := map[int]*pyjson.Object{}
	remaining := map[int]*pyjson.Object{}
	for issue := 1; issue <= 3; issue++ {
		seedCommandRun(t, s, issue)
		md := pyjson.O("untouched", pyjson.O("manual_recovery", "nested stays"),
			"orchestration_generation", fmt.Sprintf("00000000-0000-4000-8000-%012d", issue))
		if issue < 3 {
			for i, key := range keys {
				md.Set(key, values[(i+issue)%len(values)])
			}
		}
		require.NoError(t, s.CommandMergeMetadata(testRunID(t, s, "o/r", issue), md))
		run, err := s.reviewRun("o/r", issue)
		require.NoError(t, err)
		before[issue] = reviewObject(run.Get("metadata")).Copy()
		remaining[issue] = before[issue].Copy()
		for _, key := range keys {
			remaining[issue].Delete(key)
		}
	}
	apply := func(direction string) {
		raw, err := os.ReadFile("../../app/db/032_legacy_metadata." + direction + ".sql")
		require.NoError(t, err)
		_, err = s.conn.Exec(ctx, string(raw))
		require.NoError(t, err)
	}
	events := func() []*pyjson.Object {
		rows, err := reviewAll(s.conn, `SELECT e.*, r.github_issue_number AS issue
FROM run_events e JOIN agent_runs r ON r.run_id=e.agent_run_id ORDER BY e.event_id`)
		require.NoError(t, err)
		return rows
	}
	checkMetadata := func(want map[int]*pyjson.Object) {
		for issue, metadata := range want {
			run, err := s.reviewRun("o/r", issue)
			require.NoError(t, err)
			require.True(t, pyjson.Equal(metadata, run.Get("metadata")), "issue %d metadata mismatch", issue)
		}
	}
	apply("up")
	checkMetadata(remaining)
	archived := events()
	require.Len(t, archived, 46)
	seen := map[int]map[string]bool{1: {}, 2: {}}
	for _, event := range archived {
		issue := int(reviewInt(event.Get("issue")))
		require.Contains(t, seen, issue)
		payload := reviewObject(event.Get("payload"))
		key := pyjson.Str(payload.Get("key"))
		require.Contains(t, keys, key)
		require.False(t, seen[issue][key], "duplicate run/key")
		seen[issue][key] = true
		require.Len(t, payload.Fields, 2)
		require.True(t, pyjson.Equal(before[issue].Get(key), payload.Get("value")), key)
		require.Equal(t, RunEventLegacyMetadata, event.Get("kind"))
		require.Equal(t, runEventKinds[RunEventLegacyMetadata], event.Get("actor"))
		require.Equal(t, before[issue].Get("orchestration_generation"), event.Get("generation"))
		require.NotNil(t, event.Get("recorded_at"))
	}
	apply("up")
	require.Equal(t, archived, events())
	checkMetadata(remaining)
	// A different actor's event must never supply rollback metadata.
	_, err := s.conn.Exec(ctx, `INSERT INTO run_events(agent_run_id,kind,actor,generation,payload)
SELECT run_id,'legacy_metadata','other-actor',(metadata->>'orchestration_generation')::uuid,
'{"key":"observations","value":"unrelated"}' FROM agent_runs WHERE github_issue_number=1`)
	require.NoError(t, err)
	allEvents := events()
	apply("down")
	checkMetadata(before)
	require.Equal(t, allEvents, events())
	// A subsequent migration cycle restores its newest value without erasing history.
	require.NoError(t, s.CommandMergeMetadata(testRunID(t, s, "o/r", 1), pyjson.O("observations", "new value")))
	before[1].Set("observations", "new value")
	apply("up")
	checkMetadata(remaining)
	require.Len(t, events(), 93)
	apply("down")
	checkMetadata(before)
	require.Len(t, events(), 93)
}

func TestLegacyMetadataMigrationAtomicOnRemovalFailure(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	seedCommandRun(t, s, 1)
	require.NoError(t, s.CommandMergeMetadata(testRunID(t, s, "o/r", 1), pyjson.O("observations", []any{nil, "keep"})))
	before, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	_, err = s.conn.Exec(ctx, `CREATE FUNCTION fail_metadata_removal() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'fixture removal failure'; END; $$;
CREATE TRIGGER fail_metadata_removal BEFORE UPDATE ON agent_runs
FOR EACH ROW EXECUTE FUNCTION fail_metadata_removal();`)
	require.NoError(t, err)
	raw, err := os.ReadFile("../../app/db/032_legacy_metadata.up.sql")
	require.NoError(t, err)
	_, err = s.conn.Exec(ctx, string(raw))
	require.ErrorContains(t, err, "fixture removal failure")
	_, err = s.conn.Exec(ctx, "ROLLBACK")
	require.NoError(t, err)
	after, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	require.True(t, pyjson.Equal(before, after))
	var count int
	require.NoError(t, s.conn.QueryRow(ctx, "SELECT count(*) FROM run_events").Scan(&count))
	require.Zero(t, count)
}
