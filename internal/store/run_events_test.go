package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/slack"
)

func TestRunEventsMigrationAndAppendOnly(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	seedCommandRun(t, s, 1)
	run, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	generation := pyjson.Str(reviewObject(run.Get("metadata")).Get("orchestration_generation"))
	apply := func(direction string) {
		raw, err := os.ReadFile("../../app/db/030_run_events." + direction + ".sql")
		require.NoError(t, err)
		_, err = s.conn.Exec(ctx, string(raw))
		require.NoError(t, err)
	}
	apply("down")
	apply("up")
	id := pyjson.Str(run.Get("run_id"))
	require.ErrorContains(t, appendRunEvent(ctx, s.conn, id, "unknown", "test", generation, pyjson.O()), "unknown run event kind")
	require.ErrorContains(t, appendRunEvent(ctx, s.conn, id, RunEventSlackReadyToMerge, " ", generation, pyjson.O()), "actor is required")
	for _, kind := range []string{RunEventSlackBlocked, RunEventSlackReadyToMerge} {
		require.NoError(t, appendRunEvent(ctx, s.conn, id, kind, "test-process", generation, pyjson.O("pr_number", 7)))
	}
	for _, sql := range []string{"UPDATE run_events SET actor='edited'", "DELETE FROM run_events", "TRUNCATE run_events"} {
		_, err := s.conn.Exec(ctx, sql)
		require.ErrorContains(t, err, "append-only")
	}
	var count int
	require.NoError(t, s.conn.QueryRow(ctx, "SELECT count(*) FROM run_events WHERE agent_run_id=$1 AND generation=$2 AND actor='test-process' AND recorded_at IS NOT NULL", id, generation).Scan(&count))
	require.Equal(t, 2, count)
	apply("down")
	apply("up")
	after, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	require.True(t, pyjson.Equal(run, after))
}

// Historical notification events remain append-only audit data, but the retired
// kind cannot be read as an active marker or used for new writes.
func TestRetiredNotificationKind(t *testing.T) {
	s, _ := testStore(t)
	seedCommandRun(t, s, 1)
	kind := "slack_pr_open_notified"
	payload := pyjson.O("pr_number", 7)
	ctx := context.Background()
	run, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	_, err = s.conn.Exec(ctx, `INSERT INTO run_events (agent_run_id,kind,actor,generation,payload)
        VALUES ($1,$2,'historical-fixture',$3,'{"pr_number":7}')`, run.Get("run_id"), kind, reviewObject(run.Get("metadata")).Get("orchestration_generation"))
	require.NoError(t, err)
	recorded, err := s.RecordRunNotification(testRunID(t, s, "o/r", 1), kind, fixtureAs[ReadyNotification](payload))
	require.ErrorContains(t, err, "unknown run event kind")
	require.False(t, recorded)
	require.NoError(t, s.CommandMergeMetadata(testRunID(t, s, "o/r", 1), pyjson.O(kind, payload)))
	recorded, err = s.RunEventRecorded(testRunID(t, s, "o/r", 1), kind, fixtureAs[ReadyNotification](payload))
	require.ErrorContains(t, err, "unknown run event kind")
	require.False(t, recorded)
	var count int
	require.NoError(t, s.conn.QueryRow(ctx, "SELECT count(*) FROM run_events WHERE kind=$1 AND actor='historical-fixture' AND payload='{\"pr_number\":7}'::jsonb", kind).Scan(&count))
	require.Equal(t, 1, count)
}

// All production INSERTs must go through the validating function, including
// future SQL in files outside internal/store.
func TestRunEventsSingleInsert(t *testing.T) {
	writes := 0
	err := filepath.WalkDir("../..", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "tmp" || d.Name() == ".worktrees") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		count := strings.Count(strings.ToLower(string(raw)), "insert into run_events")
		if count > 0 {
			require.Equal(t, filepath.Clean("run_events.go"), filepath.Clean(strings.TrimPrefix(path, "../../internal/store/")), path)
		}
		writes += count
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, writes)
}

func TestRunNotificationEventsAndLegacy(t *testing.T) {
	for _, kind := range []string{RunEventSlackReadyToMerge} {
		for _, legacy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/legacy=%v", kind, legacy), func(t *testing.T) {
				s, _ := testStore(t)
				seedCommandRun(t, s, 1)
				seedCommandRun(t, s, 2)
				payload := pyjson.O("pr_number", 7)
				if kind == RunEventSlackReadyToMerge {
					payload.Set("entry_count", 1)
				}
				if legacy {
					require.NoError(t, s.CommandMergeMetadata(testRunID(t, s, "o/r", 1), pyjson.O(kind, payload)))
				}
				for pass := 0; pass < 2; pass++ {
					recorded, err := s.RunEventRecorded(testRunID(t, s, "o/r", 1), kind, fixtureAs[ReadyNotification](payload))
					require.NoError(t, err)
					require.Equal(t, legacy || pass > 0, recorded)
					appended, err := s.RecordRunNotification(testRunID(t, s, "o/r", 1), kind, fixtureAs[ReadyNotification](payload))
					require.NoError(t, err)
					require.Equal(t, !legacy && pass == 0, appended)
				}
				other, err := s.RunEventRecorded(testRunID(t, s, "o/r", 2), kind, fixtureAs[ReadyNotification](payload))
				require.NoError(t, err)
				require.False(t, other)
				var count int
				require.NoError(t, s.conn.QueryRow(context.Background(), "SELECT count(*) FROM run_events").Scan(&count))
				if legacy {
					require.Zero(t, count)
				} else {
					require.Equal(t, 1, count)
				}
				run, err := s.reviewRun("o/r", 1)
				require.NoError(t, err)
				require.Equal(t, legacy, reviewObject(run.Get("metadata")).Get(kind) != nil)
				different := payload.Copy()
				different.Set("pr_number", 8)
				appended, err := s.RecordRunNotification(testRunID(t, s, "o/r", 1), kind, fixtureAs[ReadyNotification](different))
				require.NoError(t, err)
				require.True(t, appended)
			})
		}
	}
}

// Two full blocked-notification scans against a disposable DB and a real HTTP
// test destination. No live DB, GitHub writer or Slack webhook is used.
func TestBlockedRunEventHTTPDedup(t *testing.T) {
	s, _ := testStore(t)
	seedCommandRun(t, s, 1)
	_, err := s.commandMarkBlocked(testRunID(t, s, "o/r", 1), "Owner decision required")
	require.NoError(t, err)
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var payload map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		require.Equal(t, "blocked test notification", payload["text"])
		fmt.Fprint(w, "ok")
	}))
	defer server.Close()
	ctx := context.Background()
	for pass := 0; pass < 2; pass++ {
		events, err := s.BlockedMonitorEvents(ctx, []string{"o/r"})
		require.NoError(t, err)
		for _, e := range events {
			n := MonitorNotification{Key: fmt.Sprintf("%s:blocked:%d", e.Run.ID, e.HistoryID), RunID: e.Run.ID, Generation: e.Run.Generation, EpisodeID: e.HistoryID, Rule: "blocked_transition", Level: "blocked", Threshold: 1, Message: "blocked test notification", Runner: s.Identity.Runner, Machine: s.Identity.Machine}
			_, err := s.RegisterMonitor(ctx, n)
			require.NoError(t, err)
		}
		pending, err := s.PendingMonitor(ctx, []string{"o/r"})
		require.NoError(t, err)
		for _, key := range pending {
			result, err := s.DeliverMonitor(ctx, key, server.URL, slack.Post)
			require.NoError(t, err)
			require.Equal(t, "delivered", result)
		}
		var count int
		require.NoError(t, s.conn.QueryRow(ctx, "SELECT count(*) FROM run_events WHERE kind=$1", RunEventSlackBlocked).Scan(&count))
		require.Equal(t, 1, count)
		require.Equal(t, 1, calls)
	}
	run, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	require.Nil(t, reviewObject(run.Get("metadata")).Get(RunEventSlackBlocked))
}

// Migration 026 deliberately excluded earlier blocked transitions from its
// monitor backlog. Historical metadata counters cannot identify history IDs;
// retain that cutoff rather than suppressing a later, legitimate re-block.
func TestLegacyBlockedMarkerRemainsReadOnly(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	apply := func(direction string) {
		raw, err := os.ReadFile("../../app/db/026_blocked_monitor." + direction + ".sql")
		require.NoError(t, err)
		_, err = s.conn.Exec(ctx, string(raw))
		require.NoError(t, err)
	}
	apply("down")
	seedCommandRun(t, s, 1)
	_, err := s.commandMarkBlocked(testRunID(t, s, "o/r", 1), "historical blocked run")
	require.NoError(t, err)
	require.NoError(t, s.CommandMergeMetadata(testRunID(t, s, "o/r", 1), pyjson.O(RunEventSlackBlocked, pyjson.O("generation", 1))))
	apply("up")
	for range 2 {
		events, err := s.BlockedMonitorEvents(ctx, []string{"o/r"})
		require.NoError(t, err)
		require.Empty(t, events)
	}
	row, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	require.True(t, pyjson.Equal(pyjson.O("generation", 1), reviewObject(row.Get("metadata")).Get(RunEventSlackBlocked)))
}

// A check is keyed by PR number, head and base. A resume is offered only to
// the newest matching check until another coordinate is recorded after it.
func TestForeignCommitCheck(t *testing.T) {
	s, _ := testStore(t)
	seedCommandRun(t, s, 1)
	seedCommandRun(t, s, 2)
	check := func(issue, pr int, head, base string) (*pyjson.Object, string) {
		t.Helper()
		payload, resume, err := s.ForeignCommitCheck(testRunID(t, s, "o/r", issue), pr, head, base)
		require.NoError(t, err)
		return fixtureJSON(payload), resume
	}
	record := func(payload *pyjson.Object) {
		t.Helper()
		_, err := s.RecordRunNotification(testRunID(t, s, "o/r", 1), RunEventForeignCommitCheck, fixtureAs[ForeignCommitObservation](payload))
		require.NoError(t, err)
	}
	resume := func() string {
		t.Helper()
		// A resumed run is reclaimed into PR watching before it can block again.
		_, err := s.conn.Exec(context.Background(), `UPDATE agent_runs SET status='pr_watching' WHERE github_issue_number=1`)
		require.NoError(t, err)
		_, err = s.commandMarkBlocked(testRunID(t, s, "o/r", 1), "foreign commits")
		require.NoError(t, err)
		_, err = s.CommandResume(testRunID(t, s, "o/r", 1), false, "operator", "base checked")
		require.NoError(t, err)
		var id string
		require.NoError(t, s.conn.QueryRow(context.Background(), "SELECT max(event_id)::text FROM run_events WHERE kind=$1", RunEventResumed).Scan(&id))
		return id
	}
	payload, _ := check(1, 7, "abc", "develop")
	require.Nil(t, payload)
	wrong := pyjson.O("pr_number", 7, "head_sha", "abc", "base_branch", "develop", "foreign_commit_count", 3)
	right := pyjson.O("pr_number", 7, "head_sha", "abc", "base_branch", "main", "foreign_commit_count", 0)
	record(wrong)
	payload, pending := check(1, 7, "abc", "develop")
	require.True(t, pyjson.Equal(fixtureJSON(fixtureAs[ForeignCommitObservation](wrong)), payload))
	require.Empty(t, pending)
	for _, other := range []struct {
		issue, pr  int
		head, base string
	}{{2, 7, "abc", "develop"}, {1, 8, "abc", "develop"}, {1, 7, "def", "develop"}, {1, 7, "abc", "main"}} {
		payload, _ := check(other.issue, other.pr, other.head, other.base)
		require.Nil(t, payload, other)
	}

	// The owner retargets to main and resumes; main is checked first.
	first := resume()
	_, pending = check(1, 7, "abc", "develop")
	require.Equal(t, first, pending, "no coordinate observed since the resume yet")
	record(right)
	_, pending = check(1, 7, "abc", "develop")
	require.Empty(t, pending, "a resume consumed by main must not confirm develop")

	// A previously checked coordinate is offered the resume; once it records
	// the confirmation, the earlier coordinate is no longer offered it.
	second := resume()
	payload, pending = check(1, 7, "abc", "main")
	require.True(t, pyjson.Equal(fixtureJSON(fixtureAs[ForeignCommitObservation](right)), payload))
	require.Equal(t, second, pending)
	consumed := right.Copy()
	consumed.Set("confirmed_by_resume", second)
	record(consumed)
	payload, pending = check(1, 7, "abc", "main")
	require.True(t, pyjson.Equal(fixtureJSON(fixtureAs[ForeignCommitObservation](consumed)), payload))
	require.Empty(t, pending)
	_, pending = check(1, 7, "abc", "develop")
	require.Empty(t, pending)

	// Resuming while develop is observed confirms develop.
	third := resume()
	_, pending = check(1, 7, "abc", "develop")
	require.Equal(t, third, pending)

	_, _, err := s.ForeignCommitCheck("bad", 7, "abc", "develop")
	require.Error(t, err)
}

// One run files at most one observation: the earliest submitted one reserves the
// run's slot, and later observations or retries reserve nothing.
func TestReserveObservation(t *testing.T) {
	s, _ := testStore(t)
	a := seedEngineerSubmission(t, s, false)
	run, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	generation := pyjson.Str(reviewObject(run.Get("metadata")).Get("orchestration_generation"))
	events := func() int {
		var n int
		require.NoError(t, s.conn.QueryRow(reviewContext, "SELECT count(*) FROM run_events WHERE kind=$1 AND actor='pm-step-service' AND generation=$2", RunEventObservationFiled, generation).Scan(&n))
		return n
	}
	// Without an observation the slot stays free.
	reserved, err := s.reserveObservation(testRunID(t, s, "o/r", 1), generation)
	require.NoError(t, err)
	require.Nil(t, reserved)
	first := pyjson.O("summary", "first", "location", "a.go", "concern", "c", "benefit", "b")
	a.Details = pyjson.O("observation", first)
	_, created, err := s.submitEngineer(a, false)
	require.NoError(t, err)
	require.True(t, created)
	launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input_sha256,input,state,result,result_sha256,completed_at,effect_state,deadline_at) SELECT '5bc248c1-2bf1-420e-b4c5-6b3b7c93d827',run_id,$1::uuid,'planning','claim:second',repeat('0',64),'{}','completed','{"action":"handoff_engineer"}',repeat('0',64),now(),'applied',now()+interval '1 hour' FROM agent_runs`, generation)
	launcherExec(t, s, `INSERT INTO engineer_submissions(submission_id,agent_run_id,pm_step_execution_id,run_generation,base_sha,submitted_head_sha,result_kind,verification_evidence,details,payload_sha256,submitted_at) SELECT '81990bd6-b087-449a-9be4-540b94275a10',run_id,'5bc248c1-2bf1-420e-b4c5-6b3b7c93d827',$1::uuid,repeat('a',40),repeat('c',40),'candidate','{"commands":["x"]}','{"observation":{"summary":"second","location":"b.go","concern":"c","benefit":"b"}}',repeat('0',64),now()+interval '1 minute' FROM agent_runs`, generation)

	reserved, err = s.reserveObservation(testRunID(t, s, "o/r", 1), "00000000-0000-4000-8000-000000000000")
	require.NoError(t, err)
	require.Nil(t, reserved, "a superseded generation must not file")
	require.Zero(t, events())

	reserved, err = s.reserveObservation(testRunID(t, s, "o/r", 1), generation)
	require.NoError(t, err)
	require.True(t, pyjson.Equal(pyjson.O("submission_id", a.IDs[0], "observation", first), reserved))
	require.Equal(t, 1, events())
	var payload []byte
	require.NoError(t, s.conn.QueryRow(reviewContext, "SELECT payload::text FROM run_events WHERE kind=$1", RunEventObservationFiled).Scan(&payload))
	stored, err := pyjson.Decode(payload)
	require.NoError(t, err)
	require.True(t, pyjson.Equal(reserved, stored))

	reserved, err = s.reserveObservation(testRunID(t, s, "o/r", 1), generation)
	require.NoError(t, err)
	require.Nil(t, reserved)
	require.Equal(t, 1, events())
}
