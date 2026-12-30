package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func TestResetPRReviewContract(t *testing.T) {
	for _, kind := range []string{"changed", "unchanged", "old_edit", "no_edit", "repeated", "second_edit", "stale_generation", "stale_status", "pending", "uncertain", "cap_blocked", "other_blocked", "missing_snapshot"} {
		t.Run(kind, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			run, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
			require.NoError(t, err)
			if kind != "missing_snapshot" {
				require.NoError(t, s.RecordIssueSnapshot(ctx, run, IssueSnapshot{Body: "original\nbody", State: "OPEN"}))
			}
			watcherExec(t, s, `UPDATE agent_runs SET status='pr_watching',pr_number=7,pr_review_fix_rounds=3,ci_fix_attempts=2,ci_retry_attempts=1`)
			baseline := time.Now().Add(time.Hour)
			body, edited := "new body", baseline.Format(time.RFC3339Nano)
			switch kind {
			case "unchanged":
				body = "original\r\nbody"
			case "old_edit":
				edited = time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
			case "no_edit":
				edited = ""
			case "pending", "uncertain":
				watcherExec(t, s, `UPDATE agent_runs SET metadata=metadata || jsonb_build_object('pr_watcher_delivery',jsonb_build_object('state',$1::text))`, kind)
			case "cap_blocked", "other_blocked":
				watcherExec(t, s, `UPDATE agent_runs SET status='blocked',block_reason=$1,metadata=metadata || '{"pr_review_fix_limit_reason":"cap"}'`, map[bool]string{true: "cap", false: "other"}[kind == "cap_blocked"])
			}
			if kind == "cap_blocked" || kind == "other_blocked" {
				rows, err := s.ListPRWatchRuns()
				require.NoError(t, err)
				if kind == "cap_blocked" {
					require.Len(t, rows, 1)
				} else {
					require.Empty(t, rows)
				}
			}
			observed := watcherRun(t, s)
			if kind == "stale_generation" {
				md := reviewObject(observed.Get("metadata")).Copy()
				md.Set("orchestration_generation", "old")
				observed.Set("metadata", md)
			}
			if kind == "stale_status" {
				watcherExec(t, s, `UPDATE agent_runs SET status='engineering'`)
			}
			reset, err := s.ResetPRReviewContract(fixtureAs[WatcherRun](observed), body, edited)
			require.NoError(t, err)
			success := kind == "changed" || kind == "repeated" || kind == "second_edit" || kind == "cap_blocked"
			if !success {
				require.Nil(t, reset)
				require.True(t, pyjson.Equal(3, watcherRun(t, s).Get("pr_review_fix_rounds")))
				return
			}
			require.NotNil(t, reset)
			require.True(t, pyjson.Equal(2, fixtureJSON(reset).Get("ci_fix_attempts")))
			require.True(t, pyjson.Equal(1, fixtureJSON(reset).Get("ci_retry_attempts")))
			require.True(t, pyjson.Equal(0, fixtureJSON(reset).Get("pr_review_fix_rounds")))
			if kind == "cap_blocked" {
				require.Equal(t, "ready", fixtureJSON(reset).Get("status"))
				require.Nil(t, fixtureJSON(reset).Get("block_reason"))
			}
			// Simulate the fresh repair consuming a round; replay must preserve it.
			watcherExec(t, s, `UPDATE agent_runs SET pr_review_fix_rounds=1`)
			again, err := s.ResetPRReviewContract(reset, body, edited)
			require.NoError(t, err)
			require.Nil(t, again)
			require.True(t, pyjson.Equal(1, watcherRun(t, s).Get("pr_review_fix_rounds")))
			pending := reviewObject(reviewObject(fixtureJSON(reset).Get("metadata")).Get("pr_review_contract"))
			require.Equal(t, true, pending.Get("comment_pending"))
			newer := baseline.Add(time.Hour).Format(time.RFC3339Nano)
			refused, err := s.ResetPRReviewContract(reset, "another contract", newer)
			require.NoError(t, err)
			require.Nil(t, refused, "pending comment must not be overwritten by another reset")
			ack, err := s.AcknowledgePRReviewContractComment(reset)
			require.NoError(t, err)
			require.NotNil(t, ack)
			require.True(t, pyjson.Equal(1, fixtureJSON(ack).Get("pr_review_fix_rounds")))
			require.Equal(t, false, reviewObject(reviewObject(fixtureJSON(ack).Get("metadata")).Get("pr_review_contract")).Get("comment_pending"))
			reset = ack
			if kind == "second_edit" {
				again, err = s.ResetPRReviewContract(reset, "another contract", baseline.Add(time.Hour).Format(time.RFC3339Nano))
				require.NoError(t, err)
				require.NotNil(t, again)
				require.True(t, pyjson.Equal(0, fixtureJSON(again).Get("pr_review_fix_rounds")))
				stale, err := s.AcknowledgePRReviewContractComment(reset)
				require.NoError(t, err)
				require.Nil(t, stale, "old acknowledgment must preserve the newer obligation")
				require.Equal(t, true, reviewObject(reviewObject(watcherRun(t, s).Get("metadata")).Get("pr_review_contract")).Get("comment_pending"))
			}
		})
	}
}

func TestAcknowledgePRReviewContractCommentWorkRecord(t *testing.T) {
	for _, hasRecord := range []bool{false, true} {
		name := "historical"
		if hasRecord {
			name = "work_record"
		}
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			watcherSeed(t, s, 1)
			if hasRecord {
				watcherExec(t, s, `INSERT INTO work_records(producer,repository,issue_number,agent_run_id) SELECT 'sushisoup',repository_full_name,github_issue_number,run_id FROM agent_runs`)
			}
			watcherExec(t, s, `UPDATE agent_runs SET metadata=metadata || '{"pr_review_contract":{"comment_pending":true}}'`)
			ack, err := s.AcknowledgePRReviewContractComment(fixtureAs[WatcherRun](watcherRun(t, s)))
			require.NoError(t, err)
			require.NotNil(t, ack)
			require.Equal(t, hasRecord, fixtureJSON(ack).Get("has_work_record"))
			md := pyjson.O()
			if pyjson.Truthy(fixtureJSON(ack).Get("has_work_record")) {
				md.Set("merge_record", savedMergeFacts("merge"))
			}
			done, err := s.MarkDone(testRunID(t, s, "o/r", 1), fixtureAs[WatcherMetadata](md), []string{"pr_watching"})
			require.NoError(t, err)
			require.Equal(t, "done", fixtureJSON(done).Get("status"))
			var count int
			require.NoError(t, s.conn.QueryRow(context.Background(), `SELECT count(*) FROM merge_records`).Scan(&count))
			if hasRecord {
				require.Equal(t, 1, count)
			} else {
				require.Zero(t, count)
			}
		})
	}
}
