package store

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCanonicalIssuePayload(t *testing.T) {
	at := time.Date(2026, 11, 7, 12, 0, 0, 0, time.FixedZone("JST", 9*3600))
	first := IssueSnapshot{Title: "日本語\r\nTitle", Body: "body\r\ntext", Labels: []string{"z", "a"}, State: "OPEN", LastEditedAt: &at}
	raw, err := CanonicalIssuePayload(first)
	require.NoError(t, err)
	require.Equal(t, `{"body":"body\ntext","labels":["a","z"],"last_edited_at":"2026-11-07T03:00:00Z","state":"OPEN","title":"日本語\nTitle"}`, string(raw))
	utc := at.UTC()
	second := IssueSnapshot{Title: "日本語\nTitle", Body: "body\ntext", Labels: []string{"a", "z"}, State: "OPEN", LastEditedAt: &utc}
	same, err := CanonicalIssuePayload(second)
	require.NoError(t, err)
	require.Equal(t, sha256.Sum256(raw), sha256.Sum256(same))
	require.Equal(t, []string{"z", "a"}, first.Labels, "canonicalization must not mutate caller data")
	empty, err := CanonicalIssuePayload(IssueSnapshot{})
	require.NoError(t, err)
	require.Contains(t, string(empty), `"labels":[]`)
	require.Contains(t, string(empty), `"last_edited_at":null`)
}

func TestIssueSnapshotGenerations(t *testing.T) {
	for _, resumedPR := range []bool{false, true} {
		t.Run(fmt.Sprint(resumedPR), func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			r, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
			require.NoError(t, err)
			original := IssueSnapshot{Title: "first", Body: "body\r\ntext", Labels: []string{"z", "a"}, State: "OPEN"}
			require.NoError(t, s.RecordIssueSnapshot(ctx, r, original))
			var id, hash, body string
			var captured time.Time
			require.NoError(t, s.conn.QueryRow(ctx, `SELECT work_record_id::text,payload_sha256,body,captured_at FROM issue_snapshots`).Scan(&id, &hash, &body, &captured))
			raw, err := CanonicalIssuePayload(original)
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(raw)), hash)
			require.Equal(t, "body\ntext", body)
			original.Body = "edited live issue"
			original.Labels = []string{"changed"}
			require.NoError(t, s.RecordIssueSnapshot(ctx, r, original))
			var saved string
			var savedAt time.Time
			require.NoError(t, s.conn.QueryRow(ctx, `SELECT payload_sha256,captured_at FROM issue_snapshots`).Scan(&saved, &savedAt))
			require.Equal(t, hash, saved)
			require.Equal(t, captured, savedAt)
			for _, sql := range []string{`UPDATE issue_snapshots SET title='changed'`, `DELETE FROM issue_snapshots`, `TRUNCATE issue_snapshots`} {
				_, err := s.conn.Exec(ctx, sql)
				require.ErrorContains(t, err, "immutable")
			}
			if resumedPR {
				_, err = s.conn.Exec(ctx, `UPDATE agent_runs SET pr_number=23 WHERE run_id=$1`, r.ID)
				require.NoError(t, err)
			}
			_, err = s.conn.Exec(ctx, `UPDATE agent_runs SET status='ready' WHERE run_id=$1`, r.ID)
			require.NoError(t, err)
			next, err := s.ClaimReady(ctx, r, time.Now())
			require.NoError(t, err)
			require.NotEqual(t, r.Generation(), next.Generation())
			require.NoError(t, s.RecordIssueSnapshot(ctx, next, original))
			require.ErrorContains(t, s.RecordIssueSnapshot(ctx, r, original), "current owned claim")
			var records, snapshots int
			require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM work_records`).Scan(&records))
			require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM issue_snapshots`).Scan(&snapshots))
			require.Equal(t, 1, records)
			require.Equal(t, 2, snapshots)
			require.NoError(t, s.conn.QueryRow(ctx, `SELECT payload_sha256 FROM issue_snapshots WHERE work_record_id=$1 AND run_generation=$2`, id, r.Generation()).Scan(&saved))
			require.Equal(t, hash, saved)
			var producer string
			var pr, base, head *string
			require.NoError(t, s.conn.QueryRow(ctx, `SELECT producer,pr_number::text,base_sha,head_sha FROM work_records`).Scan(&producer, &pr, &base, &head))
			require.Equal(t, "sushisoup", producer)
			require.Nil(t, pr)
			require.Nil(t, base)
			require.Nil(t, head)
		})
	}
}

func TestIssueSnapshotsTruncateMigration(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	apply := func(direction string) {
		raw, err := os.ReadFile("../../app/db/022_issue_snapshots_truncate." + direction + ".sql")
		require.NoError(t, err)
		_, err = s.conn.Exec(ctx, string(raw))
		require.NoError(t, err)
	}
	_, err := s.conn.Exec(ctx, `TRUNCATE issue_snapshots`)
	require.ErrorContains(t, err, "issue snapshots are immutable")
	apply("down")
	_, err = s.conn.Exec(ctx, `TRUNCATE issue_snapshots`)
	require.NoError(t, err)
	apply("up")
	_, err = s.conn.Exec(ctx, `TRUNCATE issue_snapshots`)
	require.ErrorContains(t, err, "issue snapshots are immutable")
}

func TestWorkRecordsMigration(t *testing.T) {
	s, _ := testStore(t)
	// Remove dependent migrations before exercising the older table teardown.
	usageDown, err := os.ReadFile("../../app/db/025_model_call_usage.down.sql")
	require.NoError(t, err)
	watcherExec(t, s, string(usageDown))
	escapeDown, err := os.ReadFile("../../app/db/024_escape_observations.down.sql")
	require.NoError(t, err)
	watcherExec(t, s, string(escapeDown))
	raw, err := os.ReadFile("../../app/db/023_merge_records.down.sql")
	require.NoError(t, err)
	_, err = s.conn.Exec(context.Background(), string(raw))
	require.NoError(t, err)
	ctx := context.Background()
	apply := func(direction string) {
		raw, err := os.ReadFile("../../app/db/021_work_records." + direction + ".sql")
		require.NoError(t, err)
		_, err = s.conn.Exec(ctx, string(raw))
		require.NoError(t, err)
	}
	apply("down")
	old, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
	require.NoError(t, err)
	apply("up")
	got, err := s.ResolveRun(ctx, "", old.Repo, old.Issue)
	require.NoError(t, err)
	require.Equal(t, old, got)
	var count int
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM work_records`).Scan(&count))
	require.Zero(t, count, "existing runs are not backfilled")
	// Both tables can hold evidence without an agent_runs row.
	var id string
	require.NoError(t, s.conn.QueryRow(ctx, `INSERT INTO work_records(producer,repository,issue_number) VALUES ('other','o/r',99) RETURNING id::text`).Scan(&id))
	generation, err := UUID()
	require.NoError(t, err)
	_, err = s.conn.Exec(ctx, `INSERT INTO issue_snapshots(work_record_id,run_generation,title,body,labels,state,payload_sha256) VALUES ($1,$2,'title','body','[]','OPEN',$3)`, id, generation, fmt.Sprintf("%064d", 0))
	require.NoError(t, err)
	apply("down")
	_, err = s.conn.Exec(ctx, `SELECT * FROM work_records`)
	require.Error(t, err)
	got, err = s.ResolveRun(ctx, "", old.Repo, old.Issue)
	require.NoError(t, err)
	require.Equal(t, old, got)
	apply("up")
}

// The GitHub read happens between AcquireClaim and RecordIssueSnapshot. Run the
// watcher's write in that gap to reproduce the interleaving without timing.
func TestResumedSnapshotAfterWatcherProgress(t *testing.T) {
	for _, status := range []string{"pr_watching", "ready_to_merge", "fixing", "blocked", "done", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			original, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
			require.NoError(t, err)
			issue := IssueSnapshot{Title: "original", Body: "original body", State: "OPEN"}
			require.NoError(t, s.RecordIssueSnapshot(ctx, original, issue))
			_, err = s.conn.Exec(ctx, `UPDATE agent_runs SET status='ready',pr_number=23 WHERE run_id=$1`, original.ID)
			require.NoError(t, err)
			resumed, err := s.ClaimReady(ctx, original, time.Now())
			require.NoError(t, err)
			require.Equal(t, "pr_open", resumed.Status)
			require.NotEqual(t, original.Generation(), resumed.Generation())

			fields := PRFields{Status: &status, ClearLease: true}
			reason := "watcher attention"
			if status == "blocked" {
				fields.BlockReason = &reason
			}
			if status == "fixing" {
				_, err = s.MarkPRWatcherFixing(testRunID(t, s, resumed.Repo, resumed.Issue), fixtureInteger(23), fields)
			} else {
				_, err = s.UpdatePRFields(testRunID(t, s, resumed.Repo, resumed.Issue), fields)
			}
			require.NoError(t, err)
			progressed, err := s.ResolveRun(ctx, "", resumed.Repo, resumed.Issue)
			require.NoError(t, err)
			require.Equal(t, status, progressed.Status)
			require.Equal(t, resumed.Generation(), progressed.Generation())

			issue.Body = "resumed body"
			require.NoError(t, s.RecordIssueSnapshot(ctx, resumed, issue))
			var records, snapshots int
			require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM work_records WHERE agent_run_id=$1`, resumed.ID).Scan(&records))
			require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM issue_snapshots`).Scan(&snapshots))
			require.Equal(t, 1, records)
			require.Equal(t, 2, snapshots)
			var body string
			require.NoError(t, s.conn.QueryRow(ctx, `SELECT body FROM issue_snapshots WHERE run_generation=$1`, resumed.Generation()).Scan(&body))
			require.Equal(t, "resumed body", body)
			require.NoError(t, s.conn.QueryRow(ctx, `SELECT body FROM issue_snapshots WHERE run_generation=$1`, original.Generation()).Scan(&body))
			require.Equal(t, "original body", body)
			after, err := s.ResolveRun(ctx, "", resumed.Repo, resumed.Issue)
			require.NoError(t, err)
			require.Equal(t, progressed, after, "capturing evidence must preserve watcher progress")

			// Failed reads/writes (and later workspace failures) may still try
			// to cancel using the acquired claim. They cannot undo the watcher.
			for _, reason := range []string{"issue_snapshot_read_failed", "issue_snapshot_write_failed", "workspace_preparation_failed"} {
				require.NoError(t, s.CancelClaim(ctx, resumed, reason))
				after, err := s.ResolveRun(ctx, "", resumed.Repo, resumed.Issue)
				require.NoError(t, err)
				require.Equal(t, progressed, after)
			}
		})
	}
}
