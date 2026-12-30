package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func sessionIdentity() *pyjson.Object {
	return pyjson.O("session", "unit-session", "workspace_id", "ws", "pane_id", "pane", "agent_name", "eng-unit", "terminal_id", "term")
}

func bindSessionIdentity(t *testing.T, s *Store) {
	launcherExec(t, s, "UPDATE agent_runs SET herdr_session='unit-session',herdr_workspace_id='ws',herdr_pane_id='pane',herdr_agent_name='eng-unit',herdr_terminal_id='term',engineer_engine='codex'")
}

func sessionEvents(t *testing.T, s *Store, issue int) []*pyjson.Object {
	t.Helper()
	rows, err := reviewAll(s.conn, "SELECT payload FROM run_events WHERE agent_run_id=(SELECT run_id FROM agent_runs WHERE github_issue_number=$1) AND kind=$2 ORDER BY event_id", issue, RunEventEngineerSessionObserved)
	require.NoError(t, err)
	return rows
}

func pendingWatcherSession(t *testing.T, s *Store, issue int, kind string) *pyjson.Object {
	t.Helper()
	receipt := pyjson.O("kind", kind, "keys", []any{}, "pr_number", 7, "head_sha", "head", "orchestration_generation", watcherGeneration, "state", "pending")
	_, err := s.UpdatePRFields(testRunID(t, s, "o/r", issue), PRFields{Metadata: fixtureAs[WatcherMetadata](pyjson.O("pr_watcher_delivery", receipt))})
	require.NoError(t, err)
	receipt = receipt.Copy()
	receipt.Set("state", "delivered")
	receipt.Set("identity", sessionIdentity())
	receipt.Set("session_id", "A")
	return receipt
}

func TestWatcherSessionTransactions(t *testing.T) {
	for _, kind := range []string{"review_validation", "review_fix", "ci_classification", "ci_fix", "conflict"} {
		for _, blocked := range []bool{false, true} {
			t.Run(kind+"/"+pyjson.Str(blocked), func(t *testing.T) {
				s, _ := testStore(t)
				watcherSeed(t, s, 1)
				bindSessionIdentity(t, s)
				receipt := pendingWatcherSession(t, s, 1, kind)
				save := func() (*WatcherRun, error) {
					md := pyjson.O("pr_watcher_delivery", receipt)
					if blocked {
						return s.MarkBlocked(testRunID(t, s, "o/r", 1), "inspection", fixtureAs[WatcherMetadata](md), nil)
					}
					return s.UpdatePRFields(testRunID(t, s, "o/r", 1), PRFields{Metadata: fixtureAs[WatcherMetadata](md)})
				}
				for i, id := range []string{"A", "A", "B", "A"} {
					receipt.Set("session_id", id)
					row, err := save()
					require.NoError(t, err)
					saved := reviewObject(reviewObject(fixtureJSON(row).Get("metadata")).Get("pr_watcher_delivery"))
					_, exists := saved.Lookup("session_id")
					require.False(t, exists)
					count := []int{1, 1, 2, 3}[i]
					events := sessionEvents(t, s, 1)
					require.Len(t, events, count)
					require.True(t, pyjson.Equal(reviewObject(events[count-1].Get("payload")), pyjson.O("engine", "codex", "session_id", id, "step_execution_id", "")))
				}
				watcherSeed(t, s, 2)
				bindSessionIdentity(t, s)
				other := pendingWatcherSession(t, s, 2, kind)
				_, err := s.UpdatePRFields(testRunID(t, s, "o/r", 2), PRFields{Metadata: fixtureAs[WatcherMetadata](pyjson.O("pr_watcher_delivery", other))})
				require.NoError(t, err)
				require.Len(t, sessionEvents(t, s, 2), 1)
			})
		}
	}
}

func TestWatcherSessionFencesAndRollback(t *testing.T) {
	for _, change := range []string{"generation", "generation-without-session", "runner", "machine", "identity", "kind", "keys", "pr_number", "head_sha", "pending-generation", "receipt-state", "update-fails", "event-fails", "pending", "not_attempted", "uncertain", "absent-session"} {
		t.Run(change, func(t *testing.T) {
			s, _ := testStore(t)
			watcherSeed(t, s, 1)
			bindSessionIdentity(t, s)
			receipt := pendingWatcherSession(t, s, 1, "review_fix")
			switch change {
			case "generation", "generation-without-session":
				if change == "generation-without-session" {
					receipt.Delete("session_id")
				}
				launcherExec(t, s, "UPDATE agent_runs SET metadata=jsonb_set(metadata,'{orchestration_generation}','\"00000000-0000-4000-8000-000000000001\"')")
			case "runner":
				launcherExec(t, s, "UPDATE agent_runs SET runner_id='other'")
			case "machine":
				launcherExec(t, s, "UPDATE agent_runs SET machine_id='other'")
			case "identity":
				launcherExec(t, s, "UPDATE agent_runs SET herdr_terminal_id='other'")
			case "kind", "head_sha":
				receipt.Set(change, "changed")
			case "keys":
				receipt.Set(change, []any{"changed"})
			case "pr_number":
				receipt.Set(change, 8)
			case "pending-generation":
				launcherExec(t, s, "UPDATE agent_runs SET metadata=jsonb_set(metadata,'{pr_watcher_delivery,orchestration_generation}','\"changed\"')")
			case "receipt-state":
				launcherExec(t, s, "UPDATE agent_runs SET metadata=jsonb_set(metadata,'{pr_watcher_delivery,state}','\"uncertain\"')")
			case "update-fails":
				launcherExec(t, s, "CREATE FUNCTION refuse_session() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture update failed'; END $$; CREATE TRIGGER refuse_session BEFORE UPDATE ON agent_runs FOR EACH ROW EXECUTE FUNCTION refuse_session()")
			case "event-fails":
				launcherExec(t, s, "CREATE FUNCTION refuse_session() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture event failed'; END $$; CREATE TRIGGER refuse_session BEFORE INSERT ON run_events FOR EACH ROW EXECUTE FUNCTION refuse_session()")
			case "pending", "not_attempted", "uncertain":
				receipt.Set("state", change)
			case "absent-session":
				receipt.Delete("session_id")
			}
			before := watcherRun(t, s)
			row, err := s.UpdatePRFields(testRunID(t, s, "o/r", 1), PRFields{Metadata: fixtureAs[WatcherMetadata](pyjson.O("pr_watcher_delivery", receipt))})
			if change == "pending" || change == "not_attempted" || change == "uncertain" || change == "absent-session" {
				require.NoError(t, err)
				require.NotNil(t, row)
				_, exists := reviewObject(reviewObject(fixtureJSON(row).Get("metadata")).Get("pr_watcher_delivery")).Lookup("session_id")
				require.False(t, exists)
			} else {
				require.Error(t, err)
				require.True(t, pyjson.Equal(before, watcherRun(t, s)))
			}
			require.Empty(t, sessionEvents(t, s, 1))
		})
	}
}

func TestSelectionSessionTransaction(t *testing.T) {
	for _, change := range []string{"observed", "empty", "identity", "engine", "generation", "runner", "machine", "event-fails", "selection-fails"} {
		t.Run(change, func(t *testing.T) {
			s, _ := testStore(t)
			a := seedEngineerSubmission(t, s, false)
			bindSessionIdentity(t, s)
			_, _, err := s.submitEngineer(a, false)
			require.NoError(t, err)
			result := pyjson.O("action", "select_review", "workflow_identifier", "noninteractive", "workflow_version", "v1", "configuration", pyjson.O("profile", reviewprotocol.Standard), "summary", "Selected", "human_attention_reason", nil)
			raw, err := pyjson.Encode(result, pyjson.Canonical)
			require.NoError(t, err)
			launcherExec(t, s, "UPDATE pm_step_executions SET state='completed',result=$1::jsonb,result_sha256=repeat('0',64),completed_at=now() WHERE step_execution_id=$2", string(raw), a.IDs[1])
			job, err := s.pmBeginEffect(a.IDs[1])
			require.NoError(t, err)
			identity, err := convertRow[herdr.SessionIdentity](sessionIdentity(), nil)
			require.NoError(t, err)
			observation := &EngineerSessionObservation{Identity: *identity, Engine: "codex", SessionID: "A"}
			switch change {
			case "empty":
				observation.SessionID = ""
			case "identity":
				launcherExec(t, s, "UPDATE agent_runs SET herdr_terminal_id='other'")
			case "engine":
				observation.Engine = "different"
			case "generation":
				launcherExec(t, s, "ALTER TABLE agent_runs DISABLE TRIGGER agent_runs_finite_effect_fence; UPDATE agent_runs SET metadata=jsonb_set(metadata,'{orchestration_generation}','\"00000000-0000-4000-8000-000000000001\"'); ALTER TABLE agent_runs ENABLE TRIGGER agent_runs_finite_effect_fence")
			case "runner":
				s.Identity.Runner = "other"
			case "machine":
				s.Identity.Machine = "other"
			case "event-fails":
				launcherExec(t, s, "CREATE FUNCTION refuse_session() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture event failed'; END $$; CREATE TRIGGER refuse_session BEFORE INSERT ON run_events FOR EACH ROW EXECUTE FUNCTION refuse_session()")
			case "selection-fails":
				launcherExec(t, s, "CREATE FUNCTION refuse_session() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.dispatched_at IS NOT NULL THEN RAISE EXCEPTION 'fixture selection failed'; END IF; RETURN NEW; END $$; CREATE TRIGGER refuse_session BEFORE UPDATE ON review_workflow_selections FOR EACH ROW EXECUTE FUNCTION refuse_session()")
			}
			before := watcherRun(t, s)
			err = s.PMFinishSelection(testRunID(t, s, "o/r", 1), fixturePMRow[PMStep](t, job), observation)
			fails := change == "generation" || change == "runner" || change == "machine" || change == "event-fails" || change == "selection-fails"
			if fails {
				require.Error(t, err)
				require.True(t, pyjson.Equal(before, watcherRun(t, s)))
				require.Zero(t, engineerCount(t, s, "review_executions"))
				var unchanged bool
				require.NoError(t, s.conn.QueryRow(reviewContext, "SELECT selected_at IS NULL AND dispatched_at IS NULL FROM review_workflow_selections").Scan(&unchanged))
				require.True(t, unchanged)
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, engineerCount(t, s, "review_executions"))
				require.True(t, pyjson.Equal(reviewObject(before.Get("metadata")).Get("engineer_delivery"), reviewObject(watcherRun(t, s).Get("metadata")).Get("engineer_delivery")))
			}
			events := sessionEvents(t, s, 1)
			if change == "observed" {
				require.Len(t, events, 1)
				require.True(t, pyjson.Equal(events[0].Get("payload"), pyjson.O("engine", "codex", "session_id", "A", "step_execution_id", a.Step)))
			} else {
				require.Empty(t, events)
			}
		})
	}
}

func TestWatcherStoredReceiptAfterResume(t *testing.T) {
	for _, operation := range []string{"update", "inspection-blocked"} {
		t.Run(operation, func(t *testing.T) {
			s, _ := testStore(t)
			watcherSeed(t, s, 1)
			bindSessionIdentity(t, s)
			receipt := pendingWatcherSession(t, s, 1, "review_fix")
			receipt.Set("inspection_blocker", "inspect dialog")
			row, err := s.MarkBlocked(testRunID(t, s, "o/r", 1), "inspect dialog", fixtureAs[WatcherMetadata](pyjson.O("pr_watcher_delivery", receipt)), nil)
			require.NoError(t, err)
			saved := reviewObject(reviewObject(fixtureJSON(row).Get("metadata")).Get("pr_watcher_delivery"))
			_, hasSession := saved.Lookup("session_id")
			require.False(t, hasSession)
			events := sessionEvents(t, s, 1)
			require.Len(t, events, 1)

			_, err = s.CommandResume(testRunID(t, s, "o/r", 1), true, "operator", "inspected; resume")
			require.NoError(t, err)
			ready, err := s.ResolveRun(context.Background(), "", "o/r", 1)
			require.NoError(t, err)
			_, err = s.ClaimReady(context.Background(), ready, time.Now())
			require.NoError(t, err)
			reclaimed := watcherRun(t, s)
			require.Equal(t, "pr_open", reclaimed.Get("status"))
			require.NotEqual(t, saved.Get("orchestration_generation"), reviewObject(reclaimed.Get("metadata")).Get("orchestration_generation"))

			// receipts() reuses this persisted receipt when enforcing inspection blocks.
			md := pyjson.O("pr_watcher_delivery", saved.Copy())
			if operation == "inspection-blocked" {
				row, err = s.MarkBlocked(testRunID(t, s, "o/r", 1), "inspect dialog; already delivered", fixtureAs[WatcherMetadata](md), []string{"pr_open"})
				require.NoError(t, err)
				require.Equal(t, "blocked", fixtureJSON(row).Get("status"))
			} else {
				row, err = s.UpdatePRFields(testRunID(t, s, "o/r", 1), PRFields{Metadata: fixtureAs[WatcherMetadata](md), AllowedFromStatuses: []string{"pr_open"}})
				require.NoError(t, err)
				require.Equal(t, "pr_open", fixtureJSON(row).Get("status"))
			}
			require.True(t, pyjson.Equal(saved, reviewObject(fixtureJSON(row).Get("metadata")).Get("pr_watcher_delivery")))
			require.True(t, pyjson.Equal(events, sessionEvents(t, s, 1)))
		})
	}
}
