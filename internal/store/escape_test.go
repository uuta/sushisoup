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

func seedEscape(t *testing.T, s *Store) EscapeRecord {
	t.Helper()
	r := EscapeRecord{Repo: "o/r", Issue: 12, PR: 34, BaseBranch: "main", LandingSHAs: []string{strings.Repeat("a", 40), strings.Repeat("b", 40)}, MergedAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)}
	r.MergeCommitSHA = r.LandingSHAs[1]
	r.WindowEndsAt = r.MergedAt.Add(48 * time.Hour)
	require.NoError(t, s.conn.QueryRow(context.Background(), `INSERT INTO work_records(producer,repository,issue_number,pr_number) VALUES ('other',$1,$2,$3) RETURNING id::text`, r.Repo, r.Issue, r.PR).Scan(&r.WorkRecordID))
	_, err := s.conn.Exec(context.Background(), `INSERT INTO merge_records(work_record_id,merged_at,merge_commit_sha,landing_shas,merge_method,base_branch,observed_at,escape_window_days,window_ends_at) VALUES ($1,$2,$3,$4,'rebase',$5,$2,2,$6)`, r.WorkRecordID, r.MergedAt, r.MergeCommitSHA, r.LandingSHAs, r.BaseBranch, r.WindowEndsAt)
	require.NoError(t, err)
	return r
}
func TestEscapePassPersistence(t *testing.T) {
	s, _ := testStore(t)
	r := seedEscape(t, s)
	ctx := context.Background()
	records, err := s.EscapeRecords(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, records, 1)
	records[0].MergedAt = records[0].MergedAt.UTC()
	records[0].WindowEndsAt = records[0].WindowEndsAt.UTC()
	require.Equal(t, []EscapeRecord{r}, records)
	records, err = s.EscapeRecords(ctx, []string{"other/repo"})
	require.NoError(t, err)
	require.Empty(t, records)
	sha := strings.Repeat("c", 40)
	observations := []EscapeObservation{{Kind: "revert", EvidenceURL: "commit", EvidenceCommitSHA: &sha}, {Kind: "follow_up", EvidenceURL: "follow", EvidenceCommitSHA: &sha}, {Kind: "issue_reopened", EvidenceURL: "event"}, {Kind: "dropped_merge", EvidenceURL: "compare", EvidenceCommitSHA: &r.LandingSHAs[0]}}
	at := r.MergedAt.Add(time.Hour)
	for range 2 {
		require.NoError(t, s.SaveEscapePass(ctx, r.WorkRecordID, at, observations))
	}
	var count int
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM escape_observations`).Scan(&count))
	require.Equal(t, 4, count)
	var observed time.Time
	var commit *string
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT observed_at,evidence_commit_sha FROM escape_observations WHERE kind='issue_reopened'`).Scan(&observed, &commit))
	require.True(t, at.Equal(observed))
	require.Nil(t, commit)
	for _, sql := range []string{`UPDATE escape_observations SET evidence_url='changed'`, `DELETE FROM escape_observations`, `TRUNCATE escape_observations`} {
		_, err := s.conn.Exec(ctx, sql)
		require.ErrorContains(t, err, "immutable")
	}
	_, err = s.conn.Exec(ctx, `INSERT INTO escape_observations(work_record_id,kind,observed_at,evidence_url) VALUES ($1,'unknown',now(),'unknown')`, r.WorkRecordID)
	require.Error(t, err)
	// A failed pass rolls back all rows and cannot close the final window.
	require.Error(t, s.SaveEscapePass(ctx, r.WorkRecordID, r.WindowEndsAt, []EscapeObservation{{Kind: "follow_up", EvidenceURL: "partial"}, {Kind: "unknown", EvidenceURL: "invalid"}}))
	records, err = s.EscapeRecords(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.NoError(t, s.SaveEscapePass(ctx, r.WorkRecordID, r.WindowEndsAt, []EscapeObservation{{Kind: "follow_up", EvidenceURL: "final"}}))
	require.NoError(t, s.SaveEscapePass(ctx, r.WorkRecordID, r.WindowEndsAt.Add(time.Hour), []EscapeObservation{{Kind: "follow_up", EvidenceURL: "too-late"}}))
	records, err = s.EscapeRecords(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Empty(t, records)
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM escape_observations`).Scan(&count))
	require.Equal(t, 5, count)
	_, err = s.conn.Exec(ctx, `INSERT INTO escape_observations(work_record_id,kind,observed_at,evidence_url) VALUES ($1,'revert',now(),'closed')`, r.WorkRecordID)
	require.ErrorContains(t, err, "open merge window")
	var closed time.Time
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT window_closed_at FROM merge_records`).Scan(&closed))
	require.True(t, r.WindowEndsAt.Equal(closed))
}
func TestEscapeDoneRunAndMigration(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	apply := func(direction string) {
		raw, err := os.ReadFile("../../app/db/024_escape_observations." + direction + ".sql")
		require.NoError(t, err)
		watcherExec(t, s, string(raw))
	}
	apply("down")
	apply("up")
	watcherSeed(t, s, 1)
	watcherExec(t, s, `INSERT INTO work_records(producer,repository,issue_number,agent_run_id) SELECT 'sushisoup',repository_full_name,github_issue_number,run_id FROM agent_runs`)
	_, err := s.MarkDone(testRunID(t, s, "o/r", 1), fixtureAs[WatcherMetadata](pyjson.O("merge_record", savedMergeFacts("rebase"))), []string{"pr_watching"})
	require.NoError(t, err)
	before := watcherRun(t, s)
	rows, err := s.EscapeRecords(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NoError(t, s.SaveEscapePass(ctx, rows[0].WorkRecordID, rows[0].WindowEndsAt, nil))
	require.Equal(t, before, watcherRun(t, s), "observer must not write agent_runs")
	apply("down")
	apply("up")
}
