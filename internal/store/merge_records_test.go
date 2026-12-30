package store

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func savedMergeFacts(method string) *pyjson.Object {
	shas := []string{strings.Repeat("b", 40)}
	if method == "rebase" {
		shas = []string{strings.Repeat("c", 40), strings.Repeat("b", 40)}
	}
	return pyjson.O("pr_number", 7, "merged_at", "2026-11-07T01:02:03Z", "merged_by", "merger", "merge_commit_sha", strings.Repeat("b", 40), "landing_shas", shas, "merge_method", method, "base_branch", "main", "base_sha", strings.Repeat("d", 40), "head_sha", strings.Repeat("a", 40), "observed_at", "2026-11-07T01:03:00Z")
}

func TestMergeRecordsCompletion(t *testing.T) {
	for _, method := range []string{"merge", "squash", "rebase"} {
		for _, external := range []bool{false, true} {
			name := method + "/watcher"
			if external {
				name = method + "/external"
			}
			t.Run(name, func(t *testing.T) {
				s, _ := testStore(t)
				watcherSeed(t, s, 1)
				watcherExec(t, s, `INSERT INTO work_records(producer,repository,issue_number,agent_run_id) SELECT 'sushisoup',repository_full_name,github_issue_number,run_id FROM agent_runs`)
				if external {
					watcherExec(t, s, `UPDATE agent_runs SET status='engineering'`)
				}
				var listed []*WatcherRun
				var err error
				if external {
					listed, err = s.ListMergeReconciliationRuns()
				} else {
					listed, err = s.ListPRWatchRuns()
				}
				require.NoError(t, err)
				require.Len(t, listed, 1)
				require.Equal(t, true, listed[0].HasWorkRecord)
				if !external {
					projection, applied, err := s.RecordIssueLabelProjectionObservation(testRunID(t, s, "o/r", 1), "pr_watching", 7, "1", "2026-11-07", *fixtureAs[IssueLabelProjection](pyjson.O()))
					require.NoError(t, err)
					require.True(t, applied)
					require.Equal(t, true, fixtureJSON(projection).Get("has_work_record"))
				}
				observed := watcherRun(t, s)
				complete := func(f *pyjson.Object) (*WatcherRun, error) {
					if external {
						return s.CompleteObservedMerge(fixtureAs[WatcherRun](observed), 7, fixtureAs[MergeObservation](f))
					}
					return s.MarkDone(testRunID(t, s, "o/r", 1), fixtureAs[WatcherMetadata](pyjson.O("merge_record", f)), []string{"pr_watching"})
				}
				_, err = complete(pyjson.O())
				require.Error(t, err)
				require.True(t, pyjson.Equal(observed, watcherRun(t, s)), "failed evidence leaves the entire run unchanged")
				var count int
				require.NoError(t, s.conn.QueryRow(context.Background(), `SELECT count(*) FROM merge_records`).Scan(&count))
				require.Zero(t, count)
				f := savedMergeFacts(method)
				if method == "squash" {
					f.Set("merged_by", nil)
				}
				done, err := complete(f)
				require.NoError(t, err)
				require.Equal(t, "done", fixtureJSON(done).Get("status"))
				row, err := reviewOne(s.conn, `SELECT m.*,w.pr_number,w.base_sha,w.head_sha FROM merge_records m JOIN work_records w ON w.id=m.work_record_id`)
				require.NoError(t, err)
				for _, key := range []string{"pr_number", "base_sha", "head_sha", "merged_by", "merge_method", "landing_shas", "merge_commit_sha", "base_branch"} {
					require.True(t, pyjson.Equal(f.Get(key), row.Get(key)), key)
				}
				var merged, ends time.Time
				var days int
				require.NoError(t, s.conn.QueryRow(context.Background(), `SELECT merged_at,window_ends_at,escape_window_days FROM merge_records`).Scan(&merged, &ends, &days))
				require.Equal(t, 7, days)
				require.Equal(t, merged.Add(time.Duration(days)*24*time.Hour), ends)
				for _, sql := range []string{`UPDATE merge_records SET merged_by='other'`, `DELETE FROM merge_records`, `TRUNCATE merge_records`, `UPDATE merge_records SET window_closed_at=now(),base_branch='other'`} {
					_, err = s.conn.Exec(context.Background(), sql)
					require.ErrorContains(t, err, "immutable")
				}
				watcherExec(t, s, `UPDATE merge_records SET window_closed_at=now()`)
				_, err = complete(f)
				if external {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
				require.NoError(t, s.conn.QueryRow(context.Background(), `SELECT count(*) FROM merge_records`).Scan(&count))
				require.Equal(t, 1, count)
			})
		}
	}
}

func TestMergeRecordsMigration(t *testing.T) {
	s, _ := testStore(t)
	apply := func(direction string) {
		raw, err := os.ReadFile("../../app/db/023_merge_records." + direction + ".sql")
		require.NoError(t, err)
		watcherExec(t, s, string(raw))
	}
	apply("down")
	watcherSeed(t, s, 1)
	watcherExec(t, s, `INSERT INTO work_records(producer,repository,issue_number,agent_run_id) SELECT 'sushisoup',repository_full_name,github_issue_number,run_id FROM agent_runs`)
	watcherExec(t, s, `UPDATE agent_runs SET status='done'`)
	before := watcherRun(t, s)
	apply("up")
	require.True(t, pyjson.Equal(before, watcherRun(t, s)))
	var count int
	require.NoError(t, s.conn.QueryRow(context.Background(), `SELECT count(*) FROM merge_records`).Scan(&count))
	require.Zero(t, count)
	apply("down")
	apply("up")
}

func TestMergeCompletionRollback(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	watcherExec(t, s, `INSERT INTO work_records(producer,repository,issue_number,agent_run_id) SELECT 'sushisoup',repository_full_name,github_issue_number,run_id FROM agent_runs`)
	watcherExec(t, s, `CREATE FUNCTION reject_test_done() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test done failure'; END $$;
 CREATE TRIGGER reject_test_done BEFORE UPDATE ON agent_runs FOR EACH ROW WHEN (NEW.status='done') EXECUTE FUNCTION reject_test_done()`)
	_, err := s.MarkDone(testRunID(t, s, "o/r", 1), fixtureAs[WatcherMetadata](pyjson.O("merge_record", savedMergeFacts("merge"))), []string{"pr_watching"})
	require.ErrorContains(t, err, "test done failure")
	var count int
	require.NoError(t, s.conn.QueryRow(context.Background(), `SELECT count(*) FROM merge_records`).Scan(&count))
	require.Zero(t, count)
	row, err := reviewOne(s.conn, `SELECT pr_number,base_sha,head_sha FROM work_records`)
	require.NoError(t, err)
	for _, key := range []string{"pr_number", "base_sha", "head_sha"} {
		require.Nil(t, row.Get(key))
	}
	require.Equal(t, "pr_watching", watcherRun(t, s).Get("status"))
	watcherExec(t, s, `DROP TRIGGER reject_test_done ON agent_runs`)
	_, err = s.MarkDone(testRunID(t, s, "o/r", 1), fixtureAs[WatcherMetadata](pyjson.O("merge_record", savedMergeFacts("merge"))), []string{"pr_watching"})
	require.NoError(t, err)
}
