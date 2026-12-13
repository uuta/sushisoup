package store

import (
	"encoding/json"
	"fmt"
	"math/big"

	"github.com/jackc/pgx/v5"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

type ReviewCommentFields struct {
	GithubCommentID                                                  *big.Int
	PRNumber                                                         int
	BodyHash, Source, WatcherVerdict                                 string
	OriginalBody, OriginalPath, OriginalCommitSHA, OriginalCreatedAt *string
	OriginalLine                                                     *int
}

type ReviewComment struct {
	AgentRunID                string          `json:"agent_run_id"`
	GithubCommentID           *big.Int        `json:"github_comment_id"`
	BodyHash                  string          `json:"body_hash"`
	CommentKey                string          `json:"comment_key"`
	PRNumber                  int             `json:"pr_number"`
	Source                    string          `json:"source"`
	WatcherVerdict            string          `json:"watcher_verdict"`
	InitialWatcherVerdict     string          `json:"initial_watcher_verdict"`
	PMDecision                *string         `json:"pm_decision"`
	SupersededPMDecision      *string         `json:"superseded_pm_decision"`
	ResolutionStatus          string          `json:"resolution_status"`
	OriginalBody              *string         `json:"original_body"`
	OriginalPath              *string         `json:"original_path"`
	OriginalLine              *int            `json:"original_line"`
	OriginalCommitSHA         *string         `json:"original_commit_sha"`
	OriginalCreatedAt         *string         `json:"original_created_at"`
	HandedOffAt               *string         `json:"handed_off_at"`
	ResolvedAt                *string         `json:"resolved_at"`
	AddressedByCommitSHA      *string         `json:"addressed_by_commit_sha"`
	VerificationSummary       *string         `json:"verification_summary"`
	VerificationRefs          json.RawMessage `json:"verification_refs"`
	UserQuestion              *string         `json:"user_question"`
	UserQuestionReplyID       *big.Int        `json:"user_question_reply_id"`
	RunnerReplyIDs            []*big.Int      `json:"runner_reply_ids"`
	RejectionReplyID          *big.Int        `json:"rejection_reply_id"`
	RejectionReplyBodyHash    *string         `json:"rejection_reply_body_hash"`
	RejectionReplyAuthorLogin *string         `json:"rejection_reply_author_login"`
	FirstSeenAt               string          `json:"first_seen_at"`
	LastSeenAt                string          `json:"last_seen_at"`
}

// Timestamp uses the observation time for rows predating original_created_at.
func (r ReviewComment) Timestamp() string {
	if r.OriginalCreatedAt != nil {
		return *r.OriginalCreatedAt
	}
	return r.FirstSeenAt
}

func commentIntegerBind(value any) any {
	if n, ok := value.(*big.Int); ok && n.IsInt64() {
		return n.Int64()
	}
	return value
}

func (s *Store) UpsertReviewComment(repo string, issue int, f ReviewCommentFields) (*ReviewComment, error) {
	if err := validateWatcherCoordinates(repo, issue); err != nil {
		return nil, err
	}
	if err := ValidateGithubCommentID(f.GithubCommentID); err != nil {
		return nil, err
	}
	if err := ValidateBodyHash(f.BodyHash); err != nil {
		return nil, err
	}
	if f.PRNumber <= 0 {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "pr_number must be a positive integer")
	}
	if err := ValidateReviewCommentSource(f.Source); err != nil {
		return nil, err
	}
	if err := ValidateWatcherVerdict(f.WatcherVerdict); err != nil {
		return nil, err
	}
	row, err := reviewTyped[ReviewComment](s.conn, reviewCommentUpsertSQL, pgx.NamedArgs{
		"repository_full_name": repo, "github_issue_number": issue,
		"github_comment_id": commentIntegerBind(f.GithubCommentID), "body_hash": f.BodyHash,
		"pr_number": f.PRNumber, "source": f.Source, "watcher_verdict": f.WatcherVerdict,
		"original_body": f.OriginalBody, "original_path": f.OriginalPath, "original_line": f.OriginalLine,
		"original_commit_sha": f.OriginalCommitSHA, "original_created_at": f.OriginalCreatedAt,
		"blocking_verdicts": blockingCommentVerdicts,
	})
	if err == nil && row == nil {
		err = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("agent_runs row not found for review comment upsert: %s#%d", repo, issue))
	}
	return row, err
}

func validateCommentCoordinates(repo string, issue int, key string) error {
	if err := validateWatcherCoordinates(repo, issue); err != nil {
		return err
	}
	return ValidateCommentKey(key)
}

func commentRequired(row *ReviewComment, err error, repo string, issue int, key string) (*ReviewComment, error) {
	if err == nil && row == nil {
		err = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("review_comments row %s not found for %s#%d", pyjson.Repr(key), repo, issue))
	}
	return row, err
}

func (s *Store) GetReviewComment(repo string, issue int, key string) (*ReviewComment, error) {
	if err := validateCommentCoordinates(repo, issue, key); err != nil {
		return nil, err
	}
	row, err := reviewTyped[ReviewComment](s.conn, reviewCommentGetSQL, pgx.NamedArgs{"repository_full_name": repo, "github_issue_number": issue, "comment_key": key})
	return commentRequired(row, err, repo, issue, key)
}

func (s *Store) MarkReviewCommentHandedOff(repo string, issue int, key string) (*ReviewComment, error) {
	if err := validateCommentCoordinates(repo, issue, key); err != nil {
		return nil, err
	}
	row, err := reviewTyped[ReviewComment](s.conn, reviewCommentHandoffSQL, pgx.NamedArgs{"repository_full_name": repo, "github_issue_number": issue, "comment_key": key})
	return commentRequired(row, err, repo, issue, key)
}

func (s *Store) ListReviewComments(repo string, issue int) ([]*ReviewComment, error) {
	if err := validateWatcherCoordinates(repo, issue); err != nil {
		return nil, err
	}
	return reviewAllTyped[ReviewComment](reviewContext, s.conn, reviewCommentListSQL, pgx.NamedArgs{"repository_full_name": repo, "github_issue_number": issue})
}

func (s *Store) RecordReviewCommentResolution(repo string, issue int, key string, f ReviewCommentResolution) (*ReviewComment, error) {
	if err := validateCommentCoordinates(repo, issue, key); err != nil {
		return nil, err
	}
	if err := ValidatePMDecision(f.PMDecision); err != nil {
		return nil, err
	}
	refs, err := ValidateVerificationRefs(f.VerificationRefs)
	if err != nil {
		return nil, err
	}
	validation := f
	validation.VerificationRefs = refs
	if err := ValidateReviewCommentResolution(validation, ReviewCommentValidation{}); err != nil {
		return nil, err
	}
	existing, err := s.GetReviewComment(repo, issue, key)
	if err != nil {
		return nil, err
	}
	var prior any
	if existing.PMDecision != nil {
		prior = *existing.PMDecision
	}
	if err := ValidateReviewCommentResolution(validation, ReviewCommentValidation{
		WatcherVerdict: existing.WatcherVerdict, InitialWatcherVerdict: existing.InitialWatcherVerdict,
		Source: existing.Source, PriorPMDecision: prior,
	}); err != nil {
		return nil, err
	}
	var refsJSON any
	if f.VerificationRefs != nil {
		refsJSON, err = reviewJSON(refs)
		if err != nil {
			return nil, err
		}
	}
	row, err := reviewTyped[ReviewComment](s.conn, reviewCommentRecordSQL, pgx.NamedArgs{
		"repository_full_name": repo, "github_issue_number": issue, "comment_key": key,
		"pm_decision": f.PMDecision, "resolution_status": f.ResolutionStatus,
		"addressed_by_commit_sha": f.AddressedByCommitSHA, "verification_summary": f.VerificationSummary,
		"verification_refs": refsJSON, "user_question": f.UserQuestion,
		"rejection_reply_id": commentIntegerBind(f.RejectionReplyID), "rejection_reply_body_hash": f.RejectionReplyBodyHash,
		"rejection_reply_author_login": f.RejectionReplyAuthorLogin,
		"expected_body_hash":           existing.BodyHash, "expected_watcher_verdict": existing.WatcherVerdict,
	})
	if err == nil && row == nil {
		err = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("review_comments row %s changed identity/verdict or was not found for %s#%d; refusing a stale resolution write", pyjson.Repr(key), repo, issue))
	}
	return row, err
}
