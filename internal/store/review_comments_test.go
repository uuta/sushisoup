package store

import (
	"context"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

// app.agent_runs.validate_comment_key, validate_body_hash, verification refs.
func TestReviewCommentValidators(t *testing.T) {
	for _, value := range []any{nil, true, 1, "", " \x1c\u3000"} {
		watcherError(t, ValidateCommentKey(value), "ValueError", "comment_key must be a non-empty string")
	}
	for _, value := range []string{"nocolon", ":abc", "1:", " \u3000: \x1c"} {
		watcherError(t, ValidateCommentKey(value), "ValueError", "comment_key must be 'github_comment_id:body_hash' with non-empty parts")
	}
	for _, value := range []string{"3409641728:1cf66a90f911", "-123:deadbeef", "1:abc", " a:b:c ", "\u200b:\u200b"} {
		require.NoError(t, ValidateCommentKey(value))
	}
	for _, value := range []any{nil, true, "", " \u3000"} {
		watcherError(t, ValidateBodyHash(value), "ValueError", "body_hash must be a non-empty string")
	}
	for _, value := range []string{"a b", "a\u0085b", "a\x1cb", "a\n"} {
		watcherError(t, ValidateBodyHash(value), "ValueError", "body_hash must not contain whitespace")
	}
	require.NoError(t, ValidateBodyHash("a\u200bb"))
	for _, value := range []any{true, 1.0, "1", nil} {
		watcherError(t, ValidateGithubCommentID(value), "ValueError", "github_comment_id must be an integer")
	}
	for _, value := range []any{0, -1, int64(3409641728)} {
		require.NoError(t, ValidateGithubCommentID(value))
	}
	for _, value := range []any{"refs", pyjson.O(), 7} {
		_, err := ValidateVerificationRefs(value)
		watcherError(t, err, "ValueError", "verification_refs must be a JSON array (list)")
	}
	_, err := ValidateVerificationRefs([]any{make(chan int)})
	watcherError(t, err, "ValueError", "verification_refs elements must be JSON-serializable")
	refs, err := ValidateVerificationRefs(nil)
	require.NoError(t, err)
	require.Equal(t, []any{}, refs)
	refs, err = ValidateVerificationRefs([]any{"ref", 7, pyjson.O("nested", true)})
	require.NoError(t, err)
	require.Len(t, refs, 3)
	watcherError(t, ValidateReviewCommentSource("bad"), "ValueError", "source must be one of: top_level, review_body, inline_review, unknown")
	watcherError(t, ValidateWatcherVerdict("bad"), "ValueError", "watcher_verdict must be one of: needs_pm_validation, valid_must_fix, valid_optional, invalid, needs_user_judgment")
	watcherError(t, ValidatePMDecision("needs_pm_validation"), "ValueError", "pm_decision must be one of: valid_must_fix, valid_optional, invalid, needs_user_judgment")
	watcherError(t, ValidateResolutionStatus("bad"), "ValueError", "resolution_status must be one of: unresolved, addressed, rejected, needs_user_judgment")
}

// app.agent_runs.validate_review_comment_resolution: exact first failing rule.
func TestReviewCommentResolutionValidation(t *testing.T) {
	for _, verdict := range []string{"valid_must_fix", "needs_user_judgment", "valid_optional", "invalid"} {
		f := ReviewCommentResolution{ResolutionStatus: "rejected", VerificationSummary: "reason"}
		err := ValidateReviewCommentResolution(f, ReviewCommentValidation{WatcherVerdict: verdict})
		if verdict == "valid_must_fix" || verdict == "needs_user_judgment" {
			watcherError(t, err, "ValueError", fmt.Sprintf("resolution_status 'rejected' is not allowed for a comment the watcher judged '%s': record 'addressed' with a verified fix commit, or escalate to a human with resolution_status 'needs_user_judgment'", verdict))
		} else {
			require.NoError(t, err)
		}
		for _, status := range []string{"addressed", "needs_user_judgment"} {
			require.NoError(t, ValidateReviewCommentResolution(ReviewCommentResolution{ResolutionStatus: status, AddressedByCommitSHA: "sha", VerificationSummary: "reason"}, ReviewCommentValidation{WatcherVerdict: verdict}))
		}
	}
	base := ReviewCommentResolution{ResolutionStatus: "rejected", PMDecision: "invalid", VerificationSummary: "reason", VerificationRefs: []any{"log"}, RejectionReplyID: 777, RejectionReplyBodyHash: "hash", RejectionReplyAuthorLogin: "pm-user"}
	row := ReviewCommentValidation{WatcherVerdict: "needs_pm_validation", Source: "inline_review"}
	require.NoError(t, ValidateReviewCommentResolution(base, row))
	cases := []struct {
		name    string
		change  func(*ReviewCommentResolution, *ReviewCommentValidation)
		message string
	}{
		{"status", func(f *ReviewCommentResolution, r *ReviewCommentValidation) { f.ResolutionStatus = "bad" }, "resolution_status must be one of: unresolved, addressed, rejected, needs_user_judgment"},
		{"reason", func(f *ReviewCommentResolution, r *ReviewCommentValidation) { f.VerificationSummary = " \u3000\x1c" }, "resolution_status 'rejected' requires a reason in verification_summary"},
		{"decision", func(f *ReviewCommentResolution, r *ReviewCommentValidation) { f.PMDecision = nil }, "rejecting a needs_pm_validation comment requires an explicit pm_decision of 'invalid' or 'valid_optional'"},
		{"refs", func(f *ReviewCommentResolution, r *ReviewCommentValidation) { f.VerificationRefs = []any{} }, "rejecting a needs_pm_validation comment requires at least one non-empty durable verification_ref"},
		{"blank-ref", func(f *ReviewCommentResolution, r *ReviewCommentValidation) { f.VerificationRefs = []any{"\x1c"} }, "rejecting a needs_pm_validation comment requires at least one non-empty durable verification_ref"},
		{"nonstring-ref", func(f *ReviewCommentResolution, r *ReviewCommentValidation) { f.VerificationRefs = []any{7} }, "rejecting a needs_pm_validation comment requires at least one non-empty durable verification_ref"},
		{"reply-id", func(f *ReviewCommentResolution, r *ReviewCommentValidation) { f.RejectionReplyID = true }, "rejecting an inline needs_pm_validation comment requires a verified GitHub rejection_reply_id"},
		{"reply-zero", func(f *ReviewCommentResolution, r *ReviewCommentValidation) { f.RejectionReplyID = 0 }, "rejecting an inline needs_pm_validation comment requires a verified GitHub rejection_reply_id"},
		{"reply-hash", func(f *ReviewCommentResolution, r *ReviewCommentValidation) { f.RejectionReplyBodyHash = nil }, "rejecting an inline needs_pm_validation comment requires rejection_reply_body_hash"},
		{"reply-actor", func(f *ReviewCommentResolution, r *ReviewCommentValidation) { f.RejectionReplyAuthorLogin = "\u3000" }, "rejecting an inline needs_pm_validation comment requires the verified rejection_reply_author_login"},
		{"prior-must-fix", func(f *ReviewCommentResolution, r *ReviewCommentValidation) { r.PriorPMDecision = "valid_must_fix" }, "resolution_status 'rejected' is not allowed for a comment the watcher judged 'needs_pm_validation': record 'addressed' with a verified fix commit, or escalate to a human with resolution_status 'needs_user_judgment'"},
		{"confirm-decision", func(f *ReviewCommentResolution, r *ReviewCommentValidation) { f.ResolutionStatus = "unresolved" }, "an unresolved needs_pm_validation decision must explicitly confirm pm_decision 'valid_must_fix'"},
		{"confirm-summary", func(f *ReviewCommentResolution, r *ReviewCommentValidation) {
			f.ResolutionStatus = "unresolved"
			f.PMDecision = "valid_must_fix"
			f.VerificationSummary = nil
		}, "confirming valid_must_fix requires verification_summary"},
		{"confirm-refs", func(f *ReviewCommentResolution, r *ReviewCommentValidation) {
			f.ResolutionStatus = "unresolved"
			f.PMDecision = "valid_must_fix"
			f.VerificationRefs = nil
		}, "confirming valid_must_fix requires at least one non-empty durable verification_ref"},
		{"address-commit", func(f *ReviewCommentResolution, r *ReviewCommentValidation) { f.ResolutionStatus = "addressed" }, "resolution_status 'addressed' requires addressed_by_commit_sha"},
		{"address-summary", func(f *ReviewCommentResolution, r *ReviewCommentValidation) {
			f.ResolutionStatus = "addressed"
			f.AddressedByCommitSHA = "sha"
			f.VerificationSummary = nil
		}, "resolution_status 'addressed' requires verification_summary"},
		{"address-decision", func(f *ReviewCommentResolution, r *ReviewCommentValidation) {
			f.ResolutionStatus = "addressed"
			f.AddressedByCommitSHA = "sha"
		}, "addressing a needs_pm_validation comment requires the explicit PM decision 'valid_must_fix'"},
		{"judgment-reason", func(f *ReviewCommentResolution, r *ReviewCommentValidation) {
			f.ResolutionStatus = "needs_user_judgment"
			f.VerificationSummary = nil
		}, "resolution_status 'needs_user_judgment' requires a reason in verification_summary"},
		{"judgment-decision", func(f *ReviewCommentResolution, r *ReviewCommentValidation) {
			f.ResolutionStatus = "needs_user_judgment"
		}, "needs_user_judgment requires the explicit PM decision 'needs_user_judgment'"},
		{"judgment-question", func(f *ReviewCommentResolution, r *ReviewCommentValidation) {
			f.ResolutionStatus = "needs_user_judgment"
			f.PMDecision = "needs_user_judgment"
		}, "needs_user_judgment requires a concrete user_question"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, r := base, row
			tc.change(&f, &r)
			watcherError(t, ValidateReviewCommentResolution(f, r), "ValueError", tc.message)
		})
	}
	for _, status := range []string{"unresolved", "addressed", "needs_user_judgment"} {
		f := base
		f.ResolutionStatus, f.PMDecision, f.AddressedByCommitSHA, f.UserQuestion = status, "valid_must_fix", "sha", "Which policy?"
		if status == "needs_user_judgment" {
			f.PMDecision = status
		}
		require.NoError(t, ValidateReviewCommentResolution(f, row))
	}
	// Initial verdict, when present, takes precedence over the current verdict.
	require.NoError(t, ValidateReviewCommentResolution(base, ReviewCommentValidation{WatcherVerdict: "needs_pm_validation", InitialWatcherVerdict: "invalid"}))
}

func commentFields(verdict string) ReviewCommentFields {
	return ReviewCommentFields{GithubCommentID: big.NewInt(3409641728), BodyHash: "abc", PRNumber: 7, Source: "inline_review", WatcherVerdict: verdict, OriginalBody: new("finding"), OriginalPath: new("a.go"), OriginalLine: new(144)}
}

// app.agent_runs.upsert_review_comment/get/list/mark_review_comment_handed_off.
func TestReviewCommentLifecycle(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	f := commentFields("valid_must_fix")
	f.OriginalCommitSHA, f.OriginalCreatedAt = new("oldsha"), new(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339))
	row, err := s.UpsertReviewComment(testRunID(t, s, "o/r", 1), f)
	require.NoError(t, err)
	require.Equal(t, "3409641728:abc", fixtureJSON(row).Get("comment_key"))
	require.Equal(t, "unresolved", fixtureJSON(row).Get("resolution_status"))
	require.Equal(t, fixtureJSON(row).Get("original_created_at"), row.Timestamp())
	key := "3409641728:abc"
	row, err = s.MarkReviewCommentHandedOff(testRunID(t, s, "o/r", 1), key)
	require.NoError(t, err)
	handoff := fixtureJSON(row).Get("handed_off_at")
	require.NotNil(t, handoff)
	row, err = s.MarkReviewCommentHandedOff(testRunID(t, s, "o/r", 1), key)
	require.NoError(t, err)
	require.Equal(t, handoff, fixtureJSON(row).Get("handed_off_at"))
	row, err = s.RecordReviewCommentResolution(testRunID(t, s, "o/r", 1), key, ReviewCommentResolution{ResolutionStatus: "addressed", PMDecision: "valid_must_fix", AddressedByCommitSHA: "fixsha", VerificationSummary: "tests green", VerificationRefs: []any{"ci/1"}})
	require.NoError(t, err)
	require.NotNil(t, fixtureJSON(row).Get("resolved_at"))
	before := row
	f.WatcherVerdict, f.OriginalCommitSHA, f.OriginalCreatedAt, f.OriginalBody = "valid_optional", nil, nil, new("new finding")
	row, err = s.UpsertReviewComment(testRunID(t, s, "o/r", 1), f)
	require.NoError(t, err)
	for _, key := range []string{"initial_watcher_verdict", "pm_decision", "resolution_status", "resolved_at", "handed_off_at", "addressed_by_commit_sha", "verification_summary", "verification_refs", "original_commit_sha", "original_created_at", "first_seen_at"} {
		require.True(t, pyjson.Equal(fixtureJSON(before).Get(key), fixtureJSON(row).Get(key)), key)
	}
	require.Equal(t, "new finding", fixtureJSON(row).Get("original_body"))
	require.Equal(t, "valid_optional", fixtureJSON(row).Get("watcher_verdict"))
	got, err := s.GetReviewComment(testRunID(t, s, "o/r", 1), key)
	require.NoError(t, err)
	require.True(t, fixtureEqual(row, got))
	f.GithubCommentID, f.BodyHash = big.NewInt(-123), "def"
	second, err := s.UpsertReviewComment(testRunID(t, s, "o/r", 1), f)
	require.NoError(t, err)
	require.Equal(t, fixtureJSON(second).Get("first_seen_at"), second.Timestamp())
	watcherExec(t, s, "UPDATE review_comments SET first_seen_at='2000-01-01' WHERE comment_key='-123:def'")
	rows, err := s.ListReviewComments(testRunID(t, s, "o/r", 1))
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, "-123:def", fixtureJSON(rows[0]).Get("comment_key"))
	rows, err = s.ListReviewComments(testRunID(t, s, "o/r", 99))
	require.NoError(t, err)
	require.Empty(t, rows)
	for _, coords := range []struct {
		repo  string
		issue int
	}{{"o/r", 99}, {"other/repo", 1}} {
		for _, method := range []func(string, string) (*ReviewComment, error){s.GetReviewComment, s.MarkReviewCommentHandedOff} {
			_, err := method(testRunID(t, s, coords.repo, coords.issue), key)
			watcherError(t, err, "RuntimeError", "review_comments row '3409641728:abc' not found for "+testRunID(t, s, coords.repo, coords.issue))
		}
	}
	_, err = s.UpsertReviewComment(testRunID(t, s, "o/r", 99), f)
	watcherError(t, err, "RuntimeError", "agent_runs row not found for review comment upsert: "+testRunID(t, s, "o/r", 99))
}

// app.agent_runs.record_review_comment_resolution: both passes and nil refs.
func TestReviewCommentRecord(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	for _, verdict := range []string{"valid_must_fix", "needs_user_judgment", "valid_optional", "needs_pm_validation"} {
		f := commentFields(verdict)
		f.BodyHash = verdict
		_, err := s.UpsertReviewComment(testRunID(t, s, "o/r", 1), f)
		require.NoError(t, err)
		key := "3409641728:" + verdict
		resolution := ReviewCommentResolution{ResolutionStatus: "rejected", VerificationSummary: "reason"}
		if verdict == "valid_must_fix" || verdict == "needs_user_judgment" {
			_, err = s.RecordReviewCommentResolution(testRunID(t, s, "o/r", 1), key, resolution)
			watcherError(t, err, "ValueError", fmt.Sprintf("resolution_status 'rejected' is not allowed for a comment the watcher judged '%s': record 'addressed' with a verified fix commit, or escalate to a human with resolution_status 'needs_user_judgment'", verdict))
			continue
		}
		resolution.PMDecision, resolution.VerificationRefs = "invalid", []any{"docs"}
		resolution.RejectionReplyID, resolution.RejectionReplyBodyHash, resolution.RejectionReplyAuthorLogin = 777, "hash", "pm-user"
		row, err := s.RecordReviewCommentResolution(testRunID(t, s, "o/r", 1), key, resolution)
		require.NoError(t, err)
		require.Equal(t, "pm-user", fixtureJSON(row).Get("rejection_reply_author_login"))
		require.True(t, pyjson.Equal(777, fixtureJSON(row).Get("rejection_reply_id")))
		if verdict == "needs_pm_validation" {
			resolution.ResolutionStatus, resolution.PMDecision = "unresolved", "valid_must_fix"
			row, err = s.RecordReviewCommentResolution(testRunID(t, s, "o/r", 1), key, resolution)
			require.NoError(t, err)
			require.Nil(t, fixtureJSON(row).Get("resolved_at"))
			resolution.ResolutionStatus, resolution.PMDecision = "rejected", "invalid"
			_, err = s.RecordReviewCommentResolution(testRunID(t, s, "o/r", 1), key, resolution)
			watcherError(t, err, "ValueError", "resolution_status 'rejected' is not allowed for a comment the watcher judged 'needs_pm_validation': record 'addressed' with a verified fix commit, or escalate to a human with resolution_status 'needs_user_judgment'")
			continue
		}
		resolution.VerificationRefs = nil
		row, err = s.RecordReviewCommentResolution(testRunID(t, s, "o/r", 1), key, resolution)
		require.NoError(t, err)
		require.True(t, pyjson.Equal([]any{"docs"}, fixtureJSON(row).Get("verification_refs")))
		resolution.VerificationRefs = []any{}
		row, err = s.RecordReviewCommentResolution(testRunID(t, s, "o/r", 1), key, resolution)
		require.NoError(t, err)
		require.True(t, pyjson.Equal([]any{}, fixtureJSON(row).Get("verification_refs")))
	}
	_, err := s.RecordReviewCommentResolution(testRunID(t, s, "o/r", 99), "1:abc", ReviewCommentResolution{ResolutionStatus: "rejected", VerificationSummary: "reason"})
	watcherError(t, err, "RuntimeError", "review_comments row '1:abc' not found for "+testRunID(t, s, "o/r", 99))
}

// Invalid evidence must fail before reading a row, even on an unopened Store.
func TestReviewCommentValidationBeforeDB(t *testing.T) {
	s := &Store{}
	for _, tc := range []struct {
		f       ReviewCommentResolution
		message string
	}{
		{ReviewCommentResolution{ResolutionStatus: "addressed", VerificationSummary: "done"}, "resolution_status 'addressed' requires addressed_by_commit_sha"},
		{ReviewCommentResolution{ResolutionStatus: "addressed", AddressedByCommitSHA: "\u3000"}, "resolution_status 'addressed' requires addressed_by_commit_sha"},
		{ReviewCommentResolution{ResolutionStatus: "addressed", AddressedByCommitSHA: "sha"}, "resolution_status 'addressed' requires verification_summary"},
		{ReviewCommentResolution{ResolutionStatus: "rejected"}, "resolution_status 'rejected' requires a reason in verification_summary"},
		{ReviewCommentResolution{ResolutionStatus: "needs_user_judgment"}, "resolution_status 'needs_user_judgment' requires a reason in verification_summary"},
		{ReviewCommentResolution{ResolutionStatus: "bad"}, "resolution_status must be one of: unresolved, addressed, rejected, needs_user_judgment"},
		{ReviewCommentResolution{ResolutionStatus: "bad", PMDecision: "bad", VerificationRefs: "bad"}, "pm_decision must be one of: valid_must_fix, valid_optional, invalid, needs_user_judgment"},
		{ReviewCommentResolution{ResolutionStatus: "bad", VerificationRefs: "bad"}, "verification_refs must be a JSON array (list)"},
	} {
		_, err := s.RecordReviewCommentResolution(testRunID(t, s, "o/r", 1), "1:abc", tc.f)
		watcherError(t, err, "ValueError", tc.message)
	}
	for _, tc := range []struct {
		change  func(*ReviewCommentFields)
		message string
	}{
		{func(f *ReviewCommentFields) { f.GithubCommentID = nil; f.BodyHash = "" }, "github_comment_id must be an integer"},
		{func(f *ReviewCommentFields) { f.BodyHash = ""; f.PRNumber = 0 }, "body_hash must be a non-empty string"},
		{func(f *ReviewCommentFields) { f.PRNumber = -1; f.Source = "bad" }, "pr_number must be a positive integer"},
		{func(f *ReviewCommentFields) { f.Source = "bad"; f.WatcherVerdict = "bad" }, "source must be one of: top_level, review_body, inline_review, unknown"},
		{func(f *ReviewCommentFields) { f.WatcherVerdict = "bad" }, "watcher_verdict must be one of: needs_pm_validation, valid_must_fix, valid_optional, invalid, needs_user_judgment"},
	} {
		f := commentFields("invalid")
		tc.change(&f)
		_, err := s.UpsertReviewComment(testRunID(t, s, "o/r", 1), f)
		watcherError(t, err, "ValueError", tc.message)
	}
}

// Real constraints replace TestFakeDbClientModelsTheRealChecks' fake checks.
func TestReviewCommentConstraints(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	_, err := s.UpsertReviewComment(testRunID(t, s, "o/r", 1), commentFields("valid_must_fix"))
	require.NoError(t, err)
	for _, tc := range []struct{ sql, constraint string }{
		{"UPDATE review_comments SET resolution_status='rejected',resolved_at=now(),verification_summary='reason'", "review_comments_blocking_not_rejectable_check"},
		{"UPDATE review_comments SET resolution_status='addressed',addressed_by_commit_sha='sha',verification_summary='done'", "review_comments_resolved_at_check"},
	} {
		_, err := s.conn.Exec(context.Background(), tc.sql)
		var pgerr *pgconn.PgError
		require.ErrorAs(t, err, &pgerr)
		require.Equal(t, "23514", pgerr.Code)
		require.Equal(t, tc.constraint, pgerr.ConstraintName)
	}
}

// TestLegacyRejectedBlockingRows and the pre-006 actorless inline rejection.
func TestReviewCommentLegacyNormalization(t *testing.T) {
	for _, shape := range []string{"blocking", "actorless", "actorless-archived", "legitimate-rejection", "verified-inline", "top-level", "addressed"} {
		t.Run(shape, func(t *testing.T) {
			s, _ := testStore(t)
			watcherSeed(t, s, 1)
			verdict, status := "valid_optional", "rejected"
			constraint, migration := "", ""
			if shape == "blocking" {
				verdict = "valid_must_fix"
				constraint = "review_comments_blocking_not_rejectable_check"
				migration = "../../app/db/004_review_comment_verification.up.sql"
			}
			if strings.HasPrefix(shape, "actorless") {
				verdict = "needs_pm_validation"
				constraint = "review_comments_pm_rejection_evidence_check"
				migration = "../../app/db/006_pm_rejection_actor.up.sql"
			}
			if shape == "addressed" {
				verdict = "valid_must_fix"
				status = "addressed"
			}
			f := commentFields(verdict)
			if shape == "verified-inline" || shape == "top-level" {
				f.WatcherVerdict = "needs_pm_validation"
			}
			if shape == "top-level" {
				f.Source = "top_level"
			}
			_, err := s.UpsertReviewComment(testRunID(t, s, "o/r", 1), f)
			require.NoError(t, err)
			if constraint != "" {
				watcherExec(t, s, "ALTER TABLE review_comments DROP CONSTRAINT "+constraint)
			}
			var actor, archived any
			if shape == "verified-inline" {
				actor = "pm-user"
			}
			if shape == "actorless-archived" {
				archived = "valid_optional"
			}
			watcherExec(t, s, `UPDATE review_comments SET resolution_status=$1,resolved_at=now(),pm_decision='invalid',verification_summary='legacy reason',verification_refs='["log"]',addressed_by_commit_sha='sha',rejection_reply_id=777,rejection_reply_body_hash='hash',rejection_reply_author_login=$2,superseded_pm_decision=$3,handed_off_at=now()`, status, actor, archived)
			if constraint != "" {
				// Restore the migration's exact CHECK with NOT VALID, no scan/backfill.
				raw, err := os.ReadFile(migration)
				require.NoError(t, err)
				sql := "ALTER TABLE review_comments ADD CONSTRAINT " + constraint + strings.SplitN(strings.SplitN(string(raw), "ADD CONSTRAINT "+constraint, 2)[1], "NOT VALID;", 2)[0] + "NOT VALID;"
				watcherExec(t, s, sql)
			}
			before, err := s.GetReviewComment(testRunID(t, s, "o/r", 1), "3409641728:abc")
			require.NoError(t, err)
			row, err := s.UpsertReviewComment(testRunID(t, s, "o/r", 1), f)
			require.NoError(t, err)
			if shape == "blocking" || strings.HasPrefix(shape, "actorless") {
				require.Equal(t, "unresolved", fixtureJSON(row).Get("resolution_status"))
				require.Nil(t, fixtureJSON(row).Get("resolved_at"))
			} else {
				require.Equal(t, fixtureJSON(before).Get("resolution_status"), fixtureJSON(row).Get("resolution_status"))
				require.Equal(t, fixtureJSON(before).Get("resolved_at"), fixtureJSON(row).Get("resolved_at"))
			}
			for _, key := range []string{"verification_summary", "verification_refs", "addressed_by_commit_sha", "rejection_reply_id", "rejection_reply_body_hash", "rejection_reply_author_login", "initial_watcher_verdict", "handed_off_at"} {
				require.True(t, pyjson.Equal(fixtureJSON(before).Get(key), fixtureJSON(row).Get(key)), key)
			}
			if strings.HasPrefix(shape, "actorless") {
				require.Nil(t, fixtureJSON(row).Get("pm_decision"))
				if archived == nil {
					archived = "invalid"
				}
				require.Equal(t, archived, fixtureJSON(row).Get("superseded_pm_decision"))
			} else {
				require.Equal(t, "invalid", fixtureJSON(row).Get("pm_decision"))
				require.Nil(t, fixtureJSON(row).Get("superseded_pm_decision"))
			}
		})
	}
}

// app.agent_runs.record_review_comment_resolution's identity/verdict fence.
func TestReviewCommentStaleWrite(t *testing.T) {
	for _, mutation := range []string{"watcher_verdict='valid_optional'", "body_hash='changed'"} {
		t.Run(mutation, func(t *testing.T) {
			s, url := testStore(t)
			watcherSeed(t, s, 1)
			_, err := s.UpsertReviewComment(testRunID(t, s, "o/r", 1), commentFields("invalid"))
			require.NoError(t, err)
			// PostgreSQL rule changes the stored row between SELECT and fenced UPDATE.
			// A separate connection owns its table lock; the reader proceeds normally.
			locker, err := pgx.Connect(context.Background(), url)
			require.NoError(t, err)
			defer locker.Close(context.Background())
			tx, err := locker.Begin(context.Background())
			require.NoError(t, err)
			defer tx.Rollback(context.Background())
			_, err = tx.Exec(context.Background(), "LOCK review_comments IN SHARE MODE")
			require.NoError(t, err)
			result := make(chan error, 1)
			go func() {
				_, err := s.RecordReviewCommentResolution(testRunID(t, s, "o/r", 1), "3409641728:abc", ReviewCommentResolution{ResolutionStatus: "rejected", VerificationSummary: "reason"})
				result <- err
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for {
				var waiting bool
				err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_locks WHERE NOT granted AND relation='review_comments'::regclass)`).Scan(&waiting)
				require.NoError(t, err)
				if waiting {
					break
				}
			}
			_, err = tx.Exec(ctx, "UPDATE review_comments SET "+mutation)
			require.NoError(t, err)
			require.NoError(t, tx.Commit(ctx))
			select {
			case err = <-result:
				watcherError(t, err, "RuntimeError", "review_comments row '3409641728:abc' changed identity/verdict or was not found for "+testRunID(t, s, "o/r", 1)+"; refusing a stale resolution write")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestReviewQuestionReplyPersistence(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	f := ReviewCommentFields{GithubCommentID: big.NewInt(1), BodyHash: "abc", PRNumber: 7, Source: "inline_review", WatcherVerdict: "needs_pm_validation"}
	row, err := s.UpsertReviewComment(testRunID(t, s, "o/r", 1), f)
	require.NoError(t, err)
	key := pyjson.Str(fixtureJSON(row).Get("comment_key"))
	// Simulate an authenticated rejection written before migration 028.
	watcherExec(t, s, `UPDATE review_comments SET rejection_reply_id=99,rejection_reply_body_hash='oldhash',rejection_reply_author_login='uuta' WHERE comment_key=$1`, key)
	question := ReviewCommentResolution{ResolutionStatus: "needs_user_judgment", PMDecision: "needs_user_judgment", VerificationSummary: "policy", UserQuestion: "Which speed?", RejectionReplyID: 2, RejectionReplyBodyHash: "qhash", RejectionReplyAuthorLogin: "uuta"}
	row, err = s.RecordReviewCommentResolution(testRunID(t, s, "o/r", 1), key, question)
	require.NoError(t, err)
	require.True(t, pyjson.Equal(2, fixtureJSON(row).Get("user_question_reply_id")))
	require.True(t, pyjson.Equal([]any{99, 2}, fixtureJSON(row).Get("runner_reply_ids")))
	// Refresh preserves the anchor; a later rejection and a new question retain
	// all runner IDs, including the rejected reply from the previous decision.
	_, err = s.UpsertReviewComment(testRunID(t, s, "o/r", 1), f)
	require.NoError(t, err)
	rejection := ReviewCommentResolution{ResolutionStatus: "rejected", PMDecision: "invalid", VerificationSummary: "owner accepts speed", VerificationRefs: []any{"reply/3"}, RejectionReplyID: 4, RejectionReplyBodyHash: "rhash", RejectionReplyAuthorLogin: "uuta"}
	_, err = s.RecordReviewCommentResolution(testRunID(t, s, "o/r", 1), key, rejection)
	require.NoError(t, err)
	question.RejectionReplyID = 5
	_, err = s.RecordReviewCommentResolution(testRunID(t, s, "o/r", 1), key, question)
	require.NoError(t, err)
	// A subsequent must-fix decision must preserve the answer context anchor.
	_, err = s.RecordReviewCommentResolution(testRunID(t, s, "o/r", 1), key, ReviewCommentResolution{ResolutionStatus: "unresolved", PMDecision: "valid_must_fix", VerificationSummary: "owner requested 250ms", VerificationRefs: []any{"reply/6"}})
	require.NoError(t, err)
	rows, err := s.ListReviewComments(testRunID(t, s, "o/r", 1))
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.True(t, pyjson.Equal(5, fixtureJSON(rows[0]).Get("user_question_reply_id")))
	require.True(t, pyjson.Equal([]any{99, 2, 4, 5}, fixtureJSON(rows[0]).Get("runner_reply_ids")))
	require.Equal(t, "unresolved", fixtureJSON(rows[0]).Get("resolution_status"))
}
