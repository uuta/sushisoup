package reviewprotocol

import (
	"errors"
	"slices"
)

// Class identifies a known error class. Error stores its external spelling as a string.
type Class string

const (
	ClassAgentRunNotFound        Class = "AgentRunNotFound"
	ClassAttributeError          Class = "AttributeError"
	ClassBaseSyncError           Class = "BaseSyncError"
	ClassBlockingIOError         Class = "BlockingIOError"
	ClassConfigError             Class = "ConfigError"
	ClassDataError               Class = "DataError"
	ClassDatabaseError           Class = "DatabaseError"
	ClassEngineerHandoffPending  Class = "EngineerHandoffPending"
	ClassEngineerReportMalformed Class = "EngineerReportMalformed"
	ClassEngineerReportRejected  Class = "EngineerReportRejected"
	ClassFileExistsError         Class = "FileExistsError"
	ClassFileNotFoundError       Class = "FileNotFoundError"
	ClassGitExecutionError       Class = "GitExecutionError"
	ClassIntegrityError          Class = "IntegrityError"
	ClassInternalError           Class = "InternalError"
	ClassIsADirectoryError       Class = "IsADirectoryError"
	ClassJSONDecodeError         Class = "JSONDecodeError"
	ClassKeyError                Class = "KeyError"
	ClassNotADirectoryError      Class = "NotADirectoryError"
	ClassNotImplementedError     Class = "NotImplementedError"
	ClassNotSupportedError       Class = "NotSupportedError"
	ClassNumericValueOutOfRange  Class = "NumericValueOutOfRange"
	ClassOSError                 Class = "OSError"
	ClassOperationalError        Class = "OperationalError"
	ClassOverflowError           Class = "OverflowError"
	ClassPermissionError         Class = "PermissionError"
	ClassProgrammingError        Class = "ProgrammingError"
	ClassRecursionError          Class = "RecursionError"
	ClassReviewExecutionError    Class = "ReviewExecutionError"
	ClassReviewResultError       Class = "ReviewResultError"
	ClassRuntimeError            Class = "RuntimeError"
	ClassTimeoutError            Class = "TimeoutError"
	ClassTypeError               Class = "TypeError"
	ClassUnicodeDecodeError      Class = "UnicodeDecodeError"
	ClassUnicodeEncodeError      Class = "UnicodeEncodeError"
	ClassUnicodeError            Class = "UnicodeError"
	ClassUnicodeTranslateError   Class = "UnicodeTranslateError"
	ClassValueError              Class = "ValueError"
)

// Code identifies a known execution error code.
type Code string

const (
	CodeBudgetExhausted                    Code = "budget_exhausted"
	CodeCancelled                          Code = "cancelled"
	CodePlanningUsageMissing               Code = "planning_usage_missing"
	CodePlanningUsageSaveFailed            Code = "planning_usage_save_failed"
	CodeCodexReadOnlySandboxUnavailable    Code = "codex_read_only_sandbox_unavailable"
	CodeClaudeReadOnlySandboxUnavailable   Code = "claude_read_only_sandbox_unavailable"
	CodeDeadlineExceeded                   Code = "deadline_exceeded"
	CodeDeadlineExceededBeforeStart        Code = "deadline_exceeded_before_start"
	CodeDescendantsRemaining               Code = "descendants_remaining"
	CodeDiffArtifactInvalid                Code = "diff_artifact_invalid"
	CodeDiffArtifactMissing                Code = "diff_artifact_missing"
	CodeDiffArtifactValidationCancelled    Code = "diff_artifact_validation_cancelled"
	CodeEventLimitExceeded                 Code = "event_limit_exceeded"
	CodeExecutionNotFound                  Code = "execution_not_found"
	CodeExecutionOwnershipChanged          Code = "execution_ownership_changed"
	CodeInvalidFinalResult                 Code = "invalid_final_result"
	CodeMalformedStream                    Code = "malformed_stream"
	CodeMissingOrDuplicateTerminal         Code = "missing_or_duplicate_terminal"
	CodeNonzeroExit                        Code = "nonzero_exit"
	CodeAgyReadOnlySandboxUnavailable      Code = "agy_read_only_sandbox_unavailable"
	CodeOpencodeReadOnlySandboxUnavailable Code = "opencode_read_only_sandbox_unavailable"
	CodeSakanaReadOnlySandboxUnavailable   Code = "sakana_read_only_sandbox_unavailable"
	CodeOutputLimitExceeded                Code = "output_limit_exceeded"
	CodePermissionRequired                 Code = "permission_required"
	CodeProcessCleanupUncertain            Code = "process_cleanup_uncertain"
	CodeProductDecisionRequired            Code = "product_decision_required"
	CodeProviderFailure                    Code = "provider_failure"
	CodeQueueDeadlineExceeded              Code = "queue_deadline_exceeded"
	CodeRequestOrHeadChanged               Code = "request_or_head_changed"
	CodeSavedResultInvalid                 Code = "saved_result_invalid"
	CodeSavedResultMissing                 Code = "saved_result_missing"
	CodeServiceShutdownBeforeStart         Code = "service_shutdown_before_start"
	CodeTruncatedStream                    Code = "truncated_stream"
)

// Error carries the existing CLI and execution failure payload.
type Error struct {
	Class, Code, Message, MustFixDetails string
	Uncertain                            bool
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Code != "" {
		return e.Code
	}
	return e.Class
}

// NewError constructs a class-and-message failure.
func NewError(class Class, message string) error {
	return &Error{Class: string(class), Message: message}
}

// IsClass matches a review protocol error in the chain against known classes.
func IsClass(err error, classes ...Class) bool {
	typed, ok := errors.AsType[*Error](err)
	return ok && slices.Contains(classes, Class(typed.Class))
}

// IsUncertain reports whether an error in the chain carries the uncertainty flag.
func IsUncertain(err error) bool {
	typed, ok := errors.AsType[*Error](err)
	return ok && typed.Uncertain
}
