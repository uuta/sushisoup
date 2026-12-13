package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

const CIRetryValidationMetadataKey = "ci_retry_validation_unavailable"
const CIRetryValidationMaxRetainedEpisodes = 32

var ciFailureKeyRE = regexp.MustCompile(`^[0-9a-f]{16}$`)
var ciHeadRE = regexp.MustCompile(`^[0-9A-Fa-f]{7,64}$`)
var ciRunIDRE = regexp.MustCompile(`^[1-9][0-9]*$`)

func validateCIFailureKey(key string) error {
	if !ciFailureKeyRE.MatchString(key) {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "failure_key must be 16 lowercase hexadecimal characters")
	}
	return nil
}

func CIRetryValidationEpisodeKey(pr int, head, id string) (string, error) {
	if pr <= 0 {
		return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, "github_issue_number must be a positive integer")
	}
	if !ciHeadRE.MatchString(head) {
		return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, "head_sha must be a 7-64 character hexadecimal SHA")
	}
	if !ciRunIDRE.MatchString(id) {
		return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, "actions_run_id must be a positive decimal id")
	}
	return fmt.Sprintf("%d:%s:%s", pr, pytext.Lower(head), id), nil
}

type CheckFailureEvidence struct {
	recorded json.RawMessage
	Source   string          `json:"source"`
	Message  string          `json:"message"`
	Level    *string         `json:"level,omitempty"`
	Path     *string         `json:"path,omitempty"`
	Line     json.RawMessage `json:"line,omitempty"`
}

// Older writers accepted any JSON array item. Keep recorded evidence intact
// for serialization and decode the fields we recognize for typed readers.
func (e *CheckFailureEvidence) UnmarshalJSON(raw []byte) error {
	type fields CheckFailureEvidence
	var decoded fields
	err := json.Unmarshal(raw, &decoded)
	var wrongType *json.UnmarshalTypeError
	if err != nil && !errors.As(err, &wrongType) {
		return err
	}
	*e = CheckFailureEvidence(decoded)
	e.recorded = append(json.RawMessage(nil), raw...)
	return nil
}

func (e CheckFailureEvidence) MarshalJSON() ([]byte, error) {
	if e.recorded != nil {
		return e.recorded, nil
	}
	type fields CheckFailureEvidence
	return json.Marshal(fields(e))
}

type RequiredCheckFailure struct {
	FailureKey   string                 `json:"failure_key"`
	PRNumber     int                    `json:"pr_number"`
	HeadSHA      string                 `json:"head_sha"`
	CheckName    string                 `json:"check_name"`
	CheckURL     string                 `json:"check_url"`
	CheckState   string                 `json:"check_state"`
	CheckBucket  string                 `json:"check_bucket"`
	WorkflowName *string                `json:"workflow_name"`
	Evidence     []CheckFailureEvidence `json:"evidence"`
}

type CIFailure struct {
	Key              string                 `json:"failure_key"`
	PRNumber         int                    `json:"pr_number"`
	HeadSHA          string                 `json:"head_sha"`
	CheckName        string                 `json:"check_name"`
	CheckURL         string                 `json:"check_url"`
	CheckState       string                 `json:"check_state"`
	CheckBucket      string                 `json:"check_bucket"`
	WorkflowName     *string                `json:"workflow_name"`
	Evidence         []CheckFailureEvidence `json:"evidence"`
	Classification   string                 `json:"classification"`
	ResolutionStatus string                 `json:"resolution_status"`
	DecisionSummary  *string                `json:"decision_summary"`
	DecisionRefs     json.RawMessage        `json:"decision_refs"`
	UserAction       *string                `json:"user_action"`
	HandoffAttempts  int                    `json:"handoff_attempts"`
	AttemptCount     int                    `json:"attempt_count"`
	HandedOffAt      *string                `json:"handed_off_at"`
	ResolvedAt       *string                `json:"resolved_at"`
	FirstSeenAt      string                 `json:"first_seen_at"`
	LastSeenAt       string                 `json:"last_seen_at"`
	UpdatedAt        string                 `json:"updated_at"`
	AgentRunID       string                 `json:"agent_run_id"`
}

func (s *Store) UpsertRequiredCheckFailure(repo string, issue int, f RequiredCheckFailure) (*CIFailure, error) {
	if err := validateWatcherCoordinates(repo, issue); err != nil {
		return nil, err
	}
	if err := validateCIFailureKey(f.FailureKey); err != nil {
		return nil, err
	}
	if f.CheckBucket != "fail" && f.CheckBucket != "cancel" {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "check_bucket must be fail or cancel")
	}
	if !ciHeadRE.MatchString(f.HeadSHA) {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "head_sha must be a 7-64 character hexadecimal SHA")
	}
	if pytext.Strip(f.CheckName) == "" || pytext.Strip(f.CheckURL) == "" {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "check_name and check_url must be non-empty")
	}
	if f.Evidence == nil {
		f.Evidence = []CheckFailureEvidence{}
	}
	raw, err := json.Marshal(f.Evidence)
	if err != nil {
		return nil, err
	}
	row, err := reviewTyped[CIFailure](s.conn, ciUpsertSQL, f.FailureKey, f.PRNumber, f.HeadSHA, f.CheckName, f.CheckURL, f.CheckState, f.CheckBucket, f.WorkflowName, raw, repo, issue)
	if err == nil && row == nil {
		err = reviewprotocol.NewError(reviewprotocol.ClassAgentRunNotFound, "agent_runs row was not found for CI failure upsert")
	}
	return row, err
}

func (s *Store) MarkRequiredCheckFailuresObsolete(repo string, issue, pr int, head string) ([]*CIFailure, error) {
	return reviewAllTyped[CIFailure](reviewContext, s.conn, ciObsoleteSQL, head, repo, issue, pr)
}

func (s *Store) RecordRequiredCheckHandoffAttempt(repo string, issue int, key string, delivered bool) (*CIFailure, error) {
	if err := validateCIFailureKey(key); err != nil {
		return nil, err
	}
	row, err := reviewTyped[CIFailure](s.conn, ciHandoffSQL, delivered, repo, issue, key)
	if err == nil && row == nil {
		err = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("required-check failure %s not found", pyjson.Repr(key)))
	}
	return row, err
}

func ciAllowance(value int, positive bool, name string) (int, error) {
	bound := " >= 0"
	if positive {
		bound = " > 0"
	}
	if value < 0 || (positive && value == 0) {
		return 0, reviewprotocol.NewError(reviewprotocol.ClassValueError, name+" must be an integer"+bound)
	}
	return value, nil
}
func ciDedup(values []string) []string {
	result := []string{}
	seen := map[string]bool{}
	for _, value := range values {
		if !seen[value] {
			result = append(result, value)
			seen[value] = true
		}
	}
	return result
}

func (s *Store) BeginCIRemediation(repo string, issue int, keys []string, kind string, maximum int) (*WatcherRun, error) {
	if kind != "fix" && kind != "retry" {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "kind must be fix or retry")
	}
	max, err := ciAllowance(maximum, false, "maximum")
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		if err := validateCIFailureKey(key); err != nil {
			return nil, err
		}
	}
	keys = ciDedup(keys)
	if len(keys) == 0 {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "at least one failure_key is required")
	}
	counter, classification, resolution := "ci_fix_attempts", "valid_must_fix", "remediation_started"
	if kind == "retry" {
		counter, classification, resolution = "ci_retry_attempts", "retryable_external", "retry_requested"
	}
	sql := strings.NewReplacer("{counter}", counter).Replace(ciBeginSQL)
	row, err := reviewTypedRaw[WatcherRun](s.conn, sql, repo, issue, max, keys, classification, len(keys), resolution)
	if err == nil && row == nil {
		err = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "CI "+kind+" allowance exhausted or failures are stale/unclassified")
	}
	return row, err
}

// Nil RetainedCap and empty ExpectedStatus use Python's defaults; explicit zero
// is invalid. Maximum is a positive limit.
type CIRetryUnavailable struct {
	PRNumber                                                      int
	HeadSHA, ActionsRunID, LastError, BlockReason, ExpectedStatus string
	Maximum                                                       int
	RetainedCap                                                   *int
	Metadata                                                      *WatcherMetadata
}
type CIRetryPrune struct {
	PRNumber             int
	CurrentHeadSHA       string
	CurrentActionsRunIDs []string
	ExpectedStatus       string
	RetainedCap          *int
}
type CIRetryMutation struct {
	Run                     *WatcherRun
	Applied, EnteredBlocked bool
}

func ciSourceStatus(status string) (string, error) {
	if status == "" {
		status = "pr_watching"
	}
	if !reviewMember(status, watcherStatuses...) {
		return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, "status must be one of: "+strings.Join(watcherStatuses, ", "))
	}
	if !reviewMember(status, commandActive...) {
		return "", reviewprotocol.NewError(reviewprotocol.ClassValueError, "expected_status must be a non-terminal observation status: "+strings.Join(commandActive, ", "))
	}
	return status, nil
}
func ciRetainedCap(cap *int) (int, error) {
	if cap == nil {
		return CIRetryValidationMaxRetainedEpisodes, nil
	}
	return ciAllowance(*cap, true, "retained_cap")
}
func (s *Store) ciMutation(repo string, issue int, row *WatcherRun, err error) (CIRetryMutation, error) {
	if err != nil {
		return CIRetryMutation{}, err
	}
	if row == nil {
		row, err = s.watcherCurrent(repo, issue)
		return CIRetryMutation{Run: row}, err
	}
	return CIRetryMutation{Run: row, Applied: true, EnteredBlocked: row.Status == "blocked"}, nil
}

func (s *Store) RecordCIRetryValidationUnavailable(repo string, issue int, f CIRetryUnavailable) (CIRetryMutation, error) {
	if err := validateWatcherCoordinates(repo, issue); err != nil {
		return CIRetryMutation{}, err
	}
	status, err := ciSourceStatus(f.ExpectedStatus)
	if err != nil {
		return CIRetryMutation{}, err
	}
	key, err := CIRetryValidationEpisodeKey(f.PRNumber, f.HeadSHA, f.ActionsRunID)
	if err != nil {
		return CIRetryMutation{}, err
	}
	max, err := ciAllowance(f.Maximum, true, "maximum")
	if err != nil {
		return CIRetryMutation{}, err
	}
	cap, err := ciRetainedCap(f.RetainedCap)
	if err != nil {
		return CIRetryMutation{}, err
	}
	if pytext.Strip(f.LastError) == "" || pytext.Strip(f.BlockReason) == "" {
		return CIRetryMutation{}, reviewprotocol.NewError(reviewprotocol.ClassValueError, "last_error and block_reason must be non-empty")
	}
	raw, err := watcherMetadata(f.Metadata)
	if err != nil {
		return CIRetryMutation{}, err
	}
	row, err := reviewTyped[WatcherRun](s.conn, ciRecordUnavailableSQL, []string{CIRetryValidationMetadataKey, key, "attempts"}, repo, issue, status, CIRetryValidationMetadataKey, key, f.PRNumber, pytext.Lower(f.HeadSHA), f.ActionsRunID, pytext.Strip(f.LastError), cap, raw, max, pytext.Strip(f.BlockReason))
	return s.ciMutation(repo, issue, row, err)
}

func (s *Store) ClearCIRetryValidationUnavailable(repo string, issue, pr int, head, id string) (*WatcherRun, error) {
	if err := validateWatcherCoordinates(repo, issue); err != nil {
		return nil, err
	}
	key, err := CIRetryValidationEpisodeKey(pr, head, id)
	if err != nil {
		return nil, err
	}
	return requireCommandRow(reviewTyped[WatcherRun](s.conn, ciClearUnavailableSQL, CIRetryValidationMetadataKey, key, repo, issue))
}

func (s *Store) PruneCIRetryValidationUnavailable(repo string, issue int, f CIRetryPrune) (CIRetryMutation, error) {
	if err := validateWatcherCoordinates(repo, issue); err != nil {
		return CIRetryMutation{}, err
	}
	if f.PRNumber <= 0 {
		return CIRetryMutation{}, reviewprotocol.NewError(reviewprotocol.ClassValueError, "github_issue_number must be a positive integer")
	}
	status, err := ciSourceStatus(f.ExpectedStatus)
	if err != nil {
		return CIRetryMutation{}, err
	}
	if !ciHeadRE.MatchString(f.CurrentHeadSHA) {
		return CIRetryMutation{}, reviewprotocol.NewError(reviewprotocol.ClassValueError, "current_head_sha must be a 7-64 character hexadecimal SHA")
	}
	ids := ciDedup(f.CurrentActionsRunIDs)
	for _, id := range ids {
		if !ciRunIDRE.MatchString(id) {
			return CIRetryMutation{}, reviewprotocol.NewError(reviewprotocol.ClassValueError, "current_actions_run_ids must contain positive decimal ids")
		}
	}
	cap, err := ciRetainedCap(f.RetainedCap)
	if err != nil {
		return CIRetryMutation{}, err
	}
	row, err := reviewTyped[WatcherRun](s.conn, ciPruneUnavailableSQL, repo, issue, status, fmt.Sprint(f.PRNumber), pytext.Lower(f.CurrentHeadSHA), ids, CIRetryValidationMetadataKey, cap)
	return s.ciMutation(repo, issue, row, err)
}
