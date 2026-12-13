package store

import (
	"fmt"
	"math/big"
	"strings"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

var blockingCommentVerdicts = []string{"valid_must_fix", "needs_user_judgment"}

// Dynamic values retain Python's explicit bool/type rejection at CLI boundaries.
func ValidateGithubCommentID(value any) error {
	switch n := value.(type) {
	case int, int64:
		return nil
	case *big.Int:
		if n != nil {
			return nil
		}
	}
	return reviewprotocol.NewError(reviewprotocol.ClassValueError, "github_comment_id must be an integer")
}

func ValidateBodyHash(value any) error {
	s, ok := value.(string)
	if !ok || pytext.Strip(s) == "" {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "body_hash must be a non-empty string")
	}
	if strings.ContainsFunc(s, pytext.Space) {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "body_hash must not contain whitespace")
	}
	return nil
}

func ValidateCommentKey(value any) error {
	s, ok := value.(string)
	if !ok || pytext.Strip(s) == "" {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "comment_key must be a non-empty string")
	}
	head, tail, sep := strings.Cut(s, ":")
	if !sep || pytext.Strip(head) == "" || pytext.Strip(tail) == "" {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "comment_key must be 'github_comment_id:body_hash' with non-empty parts")
	}
	return nil
}

func ValidateReviewCommentSource(value any) error {
	return validateCommentEnum(value, "source", "top_level", "review_body", "inline_review", "unknown")
}
func ValidateWatcherVerdict(value any) error {
	return validateCommentEnum(value, "watcher_verdict", "needs_pm_validation", "valid_must_fix", "valid_optional", "invalid", "needs_user_judgment")
}
func ValidatePMDecision(value any) error {
	if value == nil {
		return nil
	}
	return validateCommentEnum(value, "pm_decision", "valid_must_fix", "valid_optional", "invalid", "needs_user_judgment")
}
func ValidateResolutionStatus(value any) error {
	return validateCommentEnum(value, "resolution_status", "unresolved", "addressed", "rejected", "needs_user_judgment")
}
func validateCommentEnum(value any, name string, choices ...string) error {
	if !reviewMember(value, choices...) {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, name+" must be one of: "+strings.Join(choices, ", "))
	}
	return nil
}

func ValidateVerificationRefs(value any) ([]any, error) {
	refs := []any{}
	switch v := value.(type) {
	case nil:
	case []any:
		refs = append(refs, v...)
	case []string:
		for _, ref := range v {
			refs = append(refs, ref)
		}
	default:
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "verification_refs must be a JSON array (list)")
	}
	if _, err := pyjson.Encode(refs, pyjson.Unicode); err != nil {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "verification_refs elements must be JSON-serializable")
	}
	return refs, nil
}

func commentBlank(value any) bool { return value == nil || pytext.Strip(pyjson.Str(value)) == "" }

// ReviewCommentResolution contains only PM-owned input; row facts are supplied
// separately by the store, never trusted from a caller of Record.
type ReviewCommentResolution struct {
	ResolutionStatus                                                                  string
	PMDecision, AddressedByCommitSHA, VerificationSummary, VerificationRefs           any
	UserQuestion, RejectionReplyID, RejectionReplyBodyHash, RejectionReplyAuthorLogin any
}

type ReviewCommentValidation struct {
	WatcherVerdict, InitialWatcherVerdict, Source, PriorPMDecision any
}

// ValidateReviewCommentResolution follows app.agent_runs' rule order. Record
// calls it before SQL and again with durable row facts after its read.
func ValidateReviewCommentResolution(f ReviewCommentResolution, row ReviewCommentValidation) error {
	status := f.ResolutionStatus
	if err := ValidateResolutionStatus(status); err != nil {
		return err
	}
	if status == "rejected" && (reviewMember(row.WatcherVerdict, blockingCommentVerdicts...) || row.PriorPMDecision == "valid_must_fix") {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, fmt.Sprintf("resolution_status 'rejected' is not allowed for a comment the watcher judged '%s': record 'addressed' with a verified fix commit, or escalate to a human with resolution_status 'needs_user_judgment'", pyjson.Str(row.WatcherVerdict)))
	}
	if status == "addressed" {
		if commentBlank(f.AddressedByCommitSHA) {
			return reviewprotocol.NewError(reviewprotocol.ClassValueError, "resolution_status 'addressed' requires addressed_by_commit_sha")
		}
		if commentBlank(f.VerificationSummary) {
			return reviewprotocol.NewError(reviewprotocol.ClassValueError, "resolution_status 'addressed' requires verification_summary")
		}
	} else if (status == "rejected" || status == "needs_user_judgment") && commentBlank(f.VerificationSummary) {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, fmt.Sprintf("resolution_status '%s' requires a reason in verification_summary", status))
	}
	if status == "needs_user_judgment" && row.Source == "inline_review" && f.RejectionReplyID != nil &&
		(!watcherPositiveInteger(f.RejectionReplyID) || commentBlank(f.RejectionReplyBodyHash) || commentBlank(f.RejectionReplyAuthorLogin)) {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "the runner question requires a verified GitHub reply ID, body hash and author")
	}
	awaiting := row.InitialWatcherVerdict == "needs_pm_validation" || (row.InitialWatcherVerdict == nil && row.WatcherVerdict == "needs_pm_validation")
	if !awaiting {
		return nil
	}
	switch status {
	case "unresolved":
		if f.PMDecision != "valid_must_fix" {
			return reviewprotocol.NewError(reviewprotocol.ClassValueError, "an unresolved needs_pm_validation decision must explicitly confirm pm_decision 'valid_must_fix'")
		}
		if commentBlank(f.VerificationSummary) {
			return reviewprotocol.NewError(reviewprotocol.ClassValueError, "confirming valid_must_fix requires verification_summary")
		}
		if err := validateDurableCommentRefs(f.VerificationRefs, "confirming valid_must_fix requires at least one non-empty durable verification_ref"); err != nil {
			return err
		}
	case "rejected":
		if !reviewMember(f.PMDecision, "invalid", "valid_optional") {
			return reviewprotocol.NewError(reviewprotocol.ClassValueError, "rejecting a needs_pm_validation comment requires an explicit pm_decision of 'invalid' or 'valid_optional'")
		}
		if err := validateDurableCommentRefs(f.VerificationRefs, "rejecting a needs_pm_validation comment requires at least one non-empty durable verification_ref"); err != nil {
			return err
		}
		if row.Source == "inline_review" {
			if !watcherPositiveInteger(f.RejectionReplyID) {
				return reviewprotocol.NewError(reviewprotocol.ClassValueError, "rejecting an inline needs_pm_validation comment requires a verified GitHub rejection_reply_id")
			}
			if commentBlank(f.RejectionReplyBodyHash) {
				return reviewprotocol.NewError(reviewprotocol.ClassValueError, "rejecting an inline needs_pm_validation comment requires rejection_reply_body_hash")
			}
			if commentBlank(f.RejectionReplyAuthorLogin) {
				return reviewprotocol.NewError(reviewprotocol.ClassValueError, "rejecting an inline needs_pm_validation comment requires the verified rejection_reply_author_login")
			}
		}
	case "needs_user_judgment":
		if f.PMDecision != "needs_user_judgment" {
			return reviewprotocol.NewError(reviewprotocol.ClassValueError, "needs_user_judgment requires the explicit PM decision 'needs_user_judgment'")
		}
		if commentBlank(f.UserQuestion) {
			return reviewprotocol.NewError(reviewprotocol.ClassValueError, "needs_user_judgment requires a concrete user_question")
		}
	case "addressed":
		if f.PMDecision != "valid_must_fix" {
			return reviewprotocol.NewError(reviewprotocol.ClassValueError, "addressing a needs_pm_validation comment requires the explicit PM decision 'valid_must_fix'")
		}
	}
	return nil
}

func validateDurableCommentRefs(value any, message string) error {
	refs, err := ValidateVerificationRefs(value)
	if err != nil {
		return err
	}
	if len(refs) == 0 {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, message)
	}
	for _, ref := range refs {
		if _, ok := ref.(string); !ok || commentBlank(ref) {
			return reviewprotocol.NewError(reviewprotocol.ClassValueError, message)
		}
	}
	return nil
}
