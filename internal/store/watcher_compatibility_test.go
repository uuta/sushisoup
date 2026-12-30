package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWatcherListsFinitePRsAcrossRunners(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	watcherExec(t, s, `UPDATE agent_runs SET runner_id='another-runner', machine_id='another-machine'
 WHERE github_issue_number=1`)
	watcherExec(t, s, `INSERT INTO agent_runs(repository_full_name,github_issue_number,parent_branch,branch_name,
 status,runner_id,machine_id,worktree_basename,tmux_window,metadata,pr_number)
 VALUES ('o/r',2,'main','feat/2','pr_watching','test-runner','test-machine','2','legacy',
 '{"orchestration_mode":"legacy_pm","review_backend":"tmux","orchestration_generation":"00000000-0000-4000-8000-000000000002"}',8)`)
	rows, err := s.ListPRWatchRuns()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, 1, rows[0].Issue)
	require.Equal(t, "another-runner", rows[0].RunnerID)
	require.False(t, rows[0].Binding.Bound())
	require.Equal(t, "finite_steps", rows[0].Metadata.Mode)
	require.Equal(t, recordedPolicy("engineer", "", "", ""), rows[0].EngineerPolicy())
}

// NewWatcherProjectionTestStore seeds the real Store for the external projector test.
func NewWatcherProjectionTestStore(t *testing.T) *Store {
	t.Helper()
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	watcherExec(t, s, "UPDATE agent_runs SET branch_name='feat/1' WHERE github_issue_number=1")
	return s
}

func NewCancelProjectionTestStore(t *testing.T, siblingStatus string) (*Store, *PMRun) {
	t.Helper()
	s, _ := testStore(t)
	run := seedCancelRun(t, s, nil)
	if siblingStatus != "" {
		watcherExec(t, s, `INSERT INTO agent_runs
 (repository_full_name,github_issue_number,parent_branch,branch_name,status,runner_id,machine_id,worktree_basename,tmux_window,metadata)
 SELECT repository_full_name,github_issue_number,'release','feat/1-release',$1,runner_id,machine_id,'1-release','audit',metadata
 FROM agent_runs WHERE run_id=$2`, siblingStatus, run.RunID)
	}
	return s, run
}

func TestWatcherEvidenceCompatibility(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	run, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
	require.NoError(t, err)
	require.NoError(t, s.RecordIssueSnapshot(ctx, run, IssueSnapshot{Title: "contract", State: "OPEN"}))
	watcherExec(t, s, "UPDATE agent_runs SET status='pr_watching',pr_number=7,branch_name='feat/1'")

	comments := &ReviewReconciliation{
		Total: 2, RejectedDivergent: []ReviewDiscrepancy{{CommentKey: "1:hash", Reason: "reply changed"}},
		AddressedUnverifiable: []ReviewDiscrepancy{{CommentKey: "2:hash", Reason: "GitHub read failed"}},
	}
	count := new(big.Int).Lsh(big.NewInt(1), 111)
	updated, err := s.UpdatePRFields(testRunID(t, s, "o/r", 1), PRFields{
		Metadata: &WatcherMetadata{Watcher: &PRWatcherObservation{
			Verified: true, PRNumber: big.NewInt(7), ReadyEntryCount: count, ReviewComments: comments,
		}},
	})
	require.NoError(t, err)
	require.Zero(t, count.Cmp(updated.Metadata.Watcher.ReadyEntryCount))
	evidence := readEvidence(t, s, "o/r", 1)[0]
	require.Equal(t, []any{map[string]any{
		"kind": "rejected_divergent", "comment_key": "1:hash", "reason": "reply changed",
	}}, evidence["pm_watcher_disagreements"])
	want, err := json.Marshal(comments)
	require.NoError(t, err)
	got, err := json.Marshal(evidence["watcher_reconciliation"])
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(got))

	event := &ReadyNotification{PRNumber: 7, EntryCount: count}
	recorded, err := s.RecordRunNotification(testRunID(t, s, "o/r", 1), RunEventSlackReadyToMerge, event)
	require.NoError(t, err)
	require.True(t, recorded)
	recorded, err = s.RecordRunNotification(testRunID(t, s, "o/r", 1), RunEventSlackReadyToMerge, event)
	require.NoError(t, err)
	require.False(t, recorded)
	var storedCount string
	require.NoError(t, s.conn.QueryRow(ctx, "SELECT payload->>'entry_count' FROM run_events WHERE kind=$1", RunEventSlackReadyToMerge).Scan(&storedCount))
	require.Equal(t, count.String(), storedCount)

	legacyCount := new(big.Int).Add(count, big.NewInt(1))
	legacy := &ReadyNotification{PRNumber: 7, EntryCount: legacyCount}
	watcherExec(t, s, `UPDATE agent_runs SET metadata=metadata || $1::jsonb`,
		fmt.Sprintf(`{"slack_ready_to_merge_notified":{"pr_number":7,"entry_count":%s}}`, legacyCount))
	recorded, err = s.RunEventRecorded(testRunID(t, s, "o/r", 1), RunEventSlackReadyToMerge, legacy)
	require.NoError(t, err)
	require.True(t, recorded)
	current, err := s.WatcherRun(testRunID(t, s, "o/r", 1))
	require.NoError(t, err)
	require.True(t, current.Metadata.ReadyMarker.Matches(*legacy))
	require.False(t, current.Metadata.ReadyMarker.Matches(*event))

	for _, historical := range []string{`true`, `"invalid"`, `1.0`, `-1`, `null`} {
		watcherExec(t, s, `UPDATE agent_runs SET metadata=jsonb_set(metadata,'{pr_watcher,ready_to_merge_entry_count}',$1::jsonb)`, historical)
		current, err := s.WatcherRun(testRunID(t, s, "o/r", 1))
		require.NoError(t, err)
		require.Nil(t, current.Metadata.Watcher.ReadyEntryCount)
	}
}
