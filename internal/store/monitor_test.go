package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/slack"
)

func monitorCandidate(t *testing.T, s *Store, issue int, key string) MonitorNotification {
	t.Helper()
	r := projectionSeed(t, s, issue, "engineering", nil)
	var episode int64
	var runID string
	require.NoError(t, s.conn.QueryRow(context.Background(), `SELECT h.history_id,r.run_id::text FROM run_status_history h JOIN agent_runs r ON r.run_id=h.agent_run_id WHERE r.github_issue_number=$1`, issue).Scan(&episode, &runID))
	return MonitorNotification{Key: key, RunID: runID, Generation: r.Metadata["orchestration_generation"].(string), EpisodeID: episode, Rule: "total_elapsed", Level: "warning", Threshold: 1, Observed: 10, Message: "stored alert " + key, Runner: s.Identity.Runner, Machine: s.Identity.Machine}
}
func registerMonitor(t *testing.T, s *Store, n MonitorNotification) {
	t.Helper()
	inserted, err := s.RegisterMonitor(context.Background(), n)
	require.NoError(t, err)
	require.True(t, inserted)
}
func monitorState(t *testing.T, s *Store, key, state string, attempts int, last string) {
	t.Helper()
	var gotState string
	var count int
	var gotError *string
	var first, attempted, delivered *time.Time
	require.NoError(t, s.conn.QueryRow(context.Background(), `SELECT delivery_state,attempt_count,last_error,first_attempted_at,last_attempted_at,delivered_at FROM monitor_notifications WHERE deduplication_key=$1`, key).Scan(&gotState, &count, &gotError, &first, &attempted, &delivered))
	require.Equal(t, state, gotState)
	require.Equal(t, attempts, count)
	if last == "" {
		require.Nil(t, gotError)
	} else {
		require.Equal(t, last, *gotError)
	}
	if attempts > 0 {
		require.NotNil(t, first)
		require.NotNil(t, attempted)
		require.False(t, first.After(*attempted))
	}
	require.Equal(t, state == "delivered", delivered != nil)
}
func TestMonitorSelection(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	for i := 1; i <= 7; i++ {
		projectionSeed(t, s, i, "engineering", nil)
	}
	_, err := s.conn.Exec(ctx, `UPDATE agent_runs SET runner_id='foreign' WHERE github_issue_number=2;
 UPDATE agent_runs SET machine_id='foreign' WHERE github_issue_number=3;
 UPDATE agent_runs SET repository_full_name='o/outside' WHERE github_issue_number=4;
 UPDATE agent_runs SET repository_full_name='o/disabled' WHERE github_issue_number=5;
 UPDATE agent_runs SET status='done' WHERE github_issue_number=6;
 UPDATE agent_runs SET status='cancelled' WHERE github_issue_number=7;
 UPDATE agent_runs SET status='reviewing' WHERE github_issue_number=1`)
	require.NoError(t, err)
	before := projectionGet(t, s, Run{Repo: "o/r", Issue: 1})
	var seen []int
	require.NoError(t, s.MonitorObservations(ctx, []string{"o/r"}, func(r MonitorRun, h []HistoryEvent, now time.Time) error {
		seen = append(seen, r.Issue)
		require.Equal(t, "reviewing", r.Status)
		require.NotEmpty(t, r.ID)
		require.Equal(t, s.Identity.Runner, r.Runner)
		require.Equal(t, s.Identity.Machine, r.Machine)
		require.Equal(t, before.Metadata["orchestration_generation"], r.Generation)
		require.Len(t, h, 2)
		require.Equal(t, "initial", h[0].Kind)
		require.Nil(t, h[0].Previous)
		require.Equal(t, "engineering", *h[1].Previous)
		require.Equal(t, "reviewing", h[1].Status)
		require.Equal(t, "transition", h[1].Kind)
		require.Equal(t, r.Generation, h[1].Generation)
		require.Equal(t, r.Generation, *h[1].OldGeneration)
		require.Less(t, h[0].ID, h[1].ID)
		require.False(t, h[0].At.After(h[1].At))
		require.False(t, now.Before(h[1].At))
		return nil
	}))
	require.Equal(t, []int{1}, seen)
	require.Equal(t, before, projectionGet(t, s, before))
	sentinel := errors.New("visitor failed")
	require.ErrorIs(t, s.MonitorObservations(ctx, []string{"o/r"}, func(MonitorRun, []HistoryEvent, time.Time) error { return sentinel }), sentinel)
	require.NoError(t, s.MonitorObservations(ctx, nil, func(MonitorRun, []HistoryEvent, time.Time) error { t.Fatal("empty repos visited"); return nil }))
}
func TestMonitorRegister(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	n := monitorCandidate(t, s, 1, "key")
	registerMonitor(t, s, n)
	changed := n
	changed.Message = "replacement"
	changed.Observed = 99
	inserted, err := s.RegisterMonitor(ctx, changed)
	require.NoError(t, err)
	require.False(t, inserted)
	var got MonitorNotification
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT deduplication_key,agent_run_id::text,orchestration_generation::text,status_episode_id,rule,threshold_level,threshold_seconds,observed_seconds,partial,message,runner_id,machine_id FROM monitor_notifications`).Scan(&got.Key, &got.RunID, &got.Generation, &got.EpisodeID, &got.Rule, &got.Level, &got.Threshold, &got.Observed, &got.Partial, &got.Message, &got.Runner, &got.Machine))
	require.Equal(t, n, got)

	for _, field := range []string{"runner", "machine"} {
		bad := n
		bad.Key = field
		if field == "runner" {
			bad.Runner = "other"
		} else {
			bad.Machine = "other"
		}
		ok, err := s.RegisterMonitor(ctx, bad)
		require.Error(t, err)
		require.False(t, ok)
	}
}
func TestMonitorPending(t *testing.T) {
	for _, name := range []string{"monitor-scope-and-terminal-pending", "monitor-zero-repositories-no-sweep", "monitor-sending-sweep"} {
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			keys := []string{"pending", "terminal", "outside", "runner", "machine", "stale", "fresh", "foreign", "foreign-machine", "outside-stale"}
			for i, key := range keys {
				registerMonitor(t, s, monitorCandidate(t, s, i+1, key))
			}
			_, err := s.conn.Exec(ctx, `UPDATE agent_runs SET status='done' WHERE github_issue_number=2;
 UPDATE agent_runs SET repository_full_name='o/outside' WHERE github_issue_number IN (3,10);
 UPDATE monitor_notifications SET runner_id='foreign' WHERE deduplication_key IN ('runner','foreign');
 UPDATE monitor_notifications SET machine_id='foreign' WHERE deduplication_key IN ('machine','foreign-machine');
 UPDATE monitor_notifications SET delivery_state='sending',attempt_count=1,first_attempted_at=now(),last_attempted_at=now() WHERE deduplication_key IN ('stale','fresh','foreign','foreign-machine','outside-stale');
 UPDATE monitor_notifications SET first_attempted_at=now()-interval '2 minutes',last_attempted_at=now()-interval '2 minutes' WHERE deduplication_key IN ('stale','foreign','foreign-machine','outside-stale')`)
			require.NoError(t, err)
			repos := []string{"o/r"}
			if name == "monitor-zero-repositories-no-sweep" {
				repos = nil
			}
			got, err := s.PendingMonitor(ctx, repos)
			require.NoError(t, err)
			if repos == nil {
				require.Empty(t, got)
				monitorState(t, s, "stale", "sending", 1, "")
				monitorState(t, s, "outside-stale", "sending", 1, "")
			} else {
				require.Equal(t, []string{"pending", "terminal"}, got)
				monitorState(t, s, "stale", "uncertain", 1, "interrupted")
				monitorState(t, s, "outside-stale", "uncertain", 1, "interrupted")
			}
			for _, key := range []string{"fresh", "foreign", "foreign-machine"} {
				monitorState(t, s, key, "sending", 1, "")
			}
			if name == "monitor-scope-and-terminal-pending" {
				result, err := s.DeliverMonitor(ctx, "terminal", "url", func(_, message string) *slack.DeliveryError {
					require.Equal(t, "stored alert terminal", message)
					return nil
				})
				require.NoError(t, err)
				require.Equal(t, "delivered", result)
				monitorState(t, s, "terminal", "delivered", 1, "")
				for _, key := range []string{"runner", "machine", "missing"} {
					result, err := s.DeliverMonitor(ctx, key, "url", func(string, string) *slack.DeliveryError { t.Fatal("unowned delivery"); return nil })
					require.NoError(t, err)
					require.Equal(t, "deduplicated", result)
				}
			}

		})
	}
}
func TestMonitorDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, errName string
		definite      bool
	}{
		{"delivered", "", false}, {"monitor-delivery-http-400", "HTTPError", true}, {"monitor-delivery-http-429", "HTTPError", true}, {"monitor-delivery-http-500", "HTTPError", true}, {"monitor-delivery-http-503", "HTTPError", true}, {"monitor-delivery-refused", "URLError", true}, {"monitor-delivery-timeout", "TimeoutError", false}, {"monitor-delivery-drop", "RemoteDisconnected", false}, {"monitor-delivery-short-body", "IncompleteRead", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			n := monitorCandidate(t, s, 1, "key")
			registerMonitor(t, s, n)
			before := projectionGet(t, s, Run{Repo: "o/r", Issue: 1})
			calls := 0
			result, err := s.DeliverMonitor(ctx, n.Key, "destination", func(url, message string) *slack.DeliveryError {
				calls++
				require.Equal(t, "destination", url)
				require.Equal(t, n.Message, message)
				if tc.errName != "" {
					return &slack.DeliveryError{Name: tc.errName, Definite: tc.definite}
				}
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			state, want := "delivered", "delivered"
			if tc.errName != "" {
				state, want = "uncertain", "uncertain"
				if tc.definite {
					state, want = "pending", "failed"
				}
			}
			require.Equal(t, want, result)
			monitorState(t, s, n.Key, state, 1, tc.errName)
			inserted, err := s.RegisterMonitor(ctx, n)
			require.NoError(t, err)
			require.False(t, inserted)
			result, err = s.DeliverMonitor(ctx, n.Key, "destination", func(string, string) *slack.DeliveryError { calls++; return nil })
			require.NoError(t, err)
			if tc.definite {
				require.Equal(t, "delivered", result)
				require.Equal(t, 2, calls)
				monitorState(t, s, n.Key, "delivered", 2, "")
			} else {
				require.Equal(t, "deduplicated", result)
				require.Equal(t, 1, calls)
			}
			require.Equal(t, before, projectionGet(t, s, before))
		})
	}
}
func TestMonitorQueueFence(t *testing.T) {
	for _, lost := range []bool{true, false} {
		name := "monitor-queue-fence-lost-false"
		if lost {
			name = "monitor-queue-fence-lost-true"
		}
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			for i, key := range []string{"earlier", "changed", "later"} {
				registerMonitor(t, s, monitorCandidate(t, s, i+1, key))
			}
			keys, err := s.PendingMonitor(ctx, []string{"o/r"})
			require.NoError(t, err)
			var results, posts []string
			for _, key := range keys {
				result, err := s.DeliverMonitor(ctx, key, "url", func(_, message string) *slack.DeliveryError {
					posts = append(posts, message)
					if (lost && key == "changed") || (!lost && key == "earlier") {
						_, e := s.conn.Exec(ctx, `UPDATE monitor_notifications SET delivery_state='uncertain' WHERE deduplication_key='changed'`)
						require.NoError(t, e)
					}
					return nil
				})
				if lost && key == "changed" {
					require.EqualError(t, err, "notification delivery fence was lost")
					break
				}
				require.NoError(t, err)
				results = append(results, result)
			}
			if lost {
				require.Equal(t, []string{"stored alert earlier", "stored alert changed"}, posts)
				monitorState(t, s, "changed", "uncertain", 1, "")
				monitorState(t, s, "later", "pending", 0, "")
			} else {
				require.Equal(t, []string{"delivered", "deduplicated", "delivered"}, results)
				require.Equal(t, []string{"stored alert earlier", "stored alert later"}, posts)
				monitorState(t, s, "changed", "uncertain", 0, "")
			}
		})
	}
}
func TestMonitorConcurrentPass(t *testing.T) {
	s, raw := testStore(t)
	ctx := context.Background()
	n := monitorCandidate(t, s, 1, "key")
	registerMonitor(t, s, n)
	other, err := OpenWithLookup(ctx, func(k string) string {
		return map[string]string{"SUSHISOUP_DATABASE_URL": raw, "SUSHISOUP_RUNNER_ID": s.Identity.Runner, "SUSHISOUP_MACHINE_ID": s.Identity.Machine}[k]
	})
	require.NoError(t, err)
	defer other.Close()
	result, err := s.DeliverMonitor(ctx, n.Key, "url", func(string, string) *slack.DeliveryError {
		monitorState(t, other, n.Key, "sending", 1, "")
		inserted, e := other.RegisterMonitor(ctx, n)
		require.NoError(t, e)
		require.False(t, inserted)
		pending, e := other.PendingMonitor(ctx, []string{"o/r"})
		require.NoError(t, e)
		require.Empty(t, pending)
		got, e := other.DeliverMonitor(ctx, n.Key, "url", func(string, string) *slack.DeliveryError { t.Fatal("duplicate post"); return nil })
		require.NoError(t, e)
		require.Equal(t, "deduplicated", got)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, "delivered", result)
	monitorState(t, s, n.Key, "delivered", 1, "")
}

func TestBlockedMonitorMigrationAndEpisodes(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	migrate := func(direction string) {
		raw, err := os.ReadFile("../../app/db/026_blocked_monitor." + direction + ".sql")
		require.NoError(t, err)
		_, err = s.conn.Exec(ctx, string(raw))
		require.NoError(t, err)
	}
	migrate("down")
	projectionSeed(t, s, 1, "engineering", nil)
	projectionSeed(t, s, 2, "engineering", nil)
	_, err := s.conn.Exec(ctx, `UPDATE agent_runs SET status='blocked',block_reason='old' WHERE github_issue_number IN (1,2)`)
	require.NoError(t, err)
	migrate("up")
	events, err := s.BlockedMonitorEvents(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Empty(t, events)
	// In-place blocked edits and same-status generation changes are not entries.
	_, err = s.conn.Exec(ctx, `UPDATE agent_runs SET block_reason='edited old reason' WHERE github_issue_number=1;
 UPDATE agent_runs SET metadata=metadata || jsonb_build_object('orchestration_generation','22222222-2222-4222-8222-222222222222') WHERE github_issue_number=1;
 UPDATE agent_runs SET status='ready',block_reason=NULL WHERE github_issue_number=2;
 UPDATE agent_runs SET status='blocked',block_reason='Owner decision',pr_number=7 WHERE github_issue_number=2;
 UPDATE agent_runs SET status='ready',block_reason=NULL WHERE github_issue_number=2;
 UPDATE agent_runs SET status='blocked',block_reason='Owner decision' WHERE github_issue_number=2;
 UPDATE agent_runs SET status='done',block_reason=NULL,pr_number=9 WHERE github_issue_number=2`)
	require.NoError(t, err)
	events, err = s.BlockedMonitorEvents(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, events, 2)
	for _, e := range events {
		require.Equal(t, 2, e.Run.Issue)
		require.Equal(t, "Owner decision", e.Reason)
		require.Equal(t, 7, *e.PR)
	}
	require.NotEqual(t, events[0].HistoryID, events[1].HistoryID)
	require.Equal(t, events[0].Run.Generation, events[1].Run.Generation)
	n := MonitorNotification{Key: events[0].Run.ID + ":blocked:" + fmt.Sprint(events[0].HistoryID), RunID: events[0].Run.ID, Generation: events[0].Run.Generation, EpisodeID: events[0].HistoryID, Rule: "blocked_transition", Level: "blocked", Threshold: 1, Message: "blocked", Runner: s.Identity.Runner, Machine: s.Identity.Machine}
	registerMonitor(t, s, n)
	events, err = s.BlockedMonitorEvents(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, events, 1)
	for _, repos := range [][]string{nil, {"o/outside"}} {
		got, err := s.BlockedMonitorEvents(ctx, repos)
		require.NoError(t, err)
		require.Empty(t, got)
	}
	_, err = s.conn.Exec(ctx, `UPDATE agent_runs SET runner_id='foreign' WHERE github_issue_number=2`)
	require.NoError(t, err)
	events, err = s.BlockedMonitorEvents(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Empty(t, events)
	migrate("down")
	migrate("up")
}

func TestBlockedMonitorSourceMigration(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	migrate := func(direction string) {
		raw, err := os.ReadFile("../../app/db/027_blocked_monitor_source." + direction + ".sql")
		require.NoError(t, err)
		_, err = s.conn.Exec(ctx, string(raw))
		require.NoError(t, err)
	}
	migrate("down")
	projectionSeed(t, s, 1, "engineering", nil)
	_, err := s.conn.Exec(ctx, `UPDATE agent_runs SET status='blocked',block_reason='old owner wait' WHERE github_issue_number=1`)
	require.NoError(t, err)
	migrate("up")
	events, err := s.BlockedMonitorEvents(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Empty(t, events[0].Source) // Do not infer provenance for old history.
	oldID := events[0].HistoryID
	_, err = s.conn.Exec(ctx, `UPDATE agent_runs SET status='ready',block_reason=NULL WHERE github_issue_number=1;
 UPDATE agent_runs SET status='blocked',block_reason='A choice is required',block_source='human_attention' WHERE github_issue_number=1;
 UPDATE agent_runs SET status='done',block_reason=NULL WHERE github_issue_number=1`)
	require.NoError(t, err)
	events, err = s.BlockedMonitorEvents(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.Equal(t, oldID, events[0].HistoryID)
	require.Empty(t, events[0].Source)
	require.Equal(t, "human_attention", events[1].Source)
	row, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	require.Nil(t, row.Get("block_source"))
	migrate("down")
	migrate("up")
}
