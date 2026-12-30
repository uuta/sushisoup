package store

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"

	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
)

type WatcherRun struct {
	PMRun
	Metadata          WatcherMetadata `json:"metadata"`
	Approval          *ApprovedTask   `json:"approved_task,omitempty"`
	HasWorkRecord     bool            `json:"has_work_record"`
	FirstClaimAt      string          `json:"first_claim_at"`
	CreatedAt         string          `json:"created_at"`
	PRReviewFixRounds int             `json:"pr_review_fix_rounds"`
	CIFixAttempts     int             `json:"ci_fix_attempts"`
	CIRetryAttempts   int             `json:"ci_retry_attempts"`
	LockedBy          *string         `json:"locked_by"`
	LeaseUntil        *string         `json:"lease_until"`
}

// WatcherMetadata is the subset read and written by the watcher. SQL merges
// patches into existing JSONB so metadata owned by other writers survives.
type WatcherMetadata struct {
	Generation        string                   `json:"orchestration_generation,omitempty"`
	Mode              string                   `json:"orchestration_mode,omitempty"`
	ReviewBackend     string                   `json:"review_backend,omitempty"`
	ReviewExecutionID string                   `json:"review_execution_id,omitempty"`
	Watcher           *PRWatcherObservation    `json:"pr_watcher,omitempty"`
	Delivery          *WatcherDelivery         `json:"pr_watcher_delivery,omitempty"`
	Judgments         map[string][]string      `json:"pr_watcher_judgments,omitempty"`
	Conflict          *PRConflict              `json:"pr_conflict,omitempty"`
	FixLimitReason    *string                  `json:"pr_review_fix_limit_reason,omitempty"`
	ReviewContract    *PRReviewContract        `json:"pr_review_contract,omitempty"`
	Projection        *IssueLabelProjection    `json:"github_issue_label_projection,omitempty"`
	ExternalMerge     *MergeObservation        `json:"external_merge,omitempty"`
	MergeRecord       *MergeObservation        `json:"merge_record,omitempty"`
	WorkspaceClose    *WorkspaceClose          `json:"herdr_workspace_close,omitempty"`
	CancelReason      string                   `json:"cancel_reason,omitempty"`
	ReadyMarker       *ReadyNotificationMarker `json:"slack_ready_to_merge_notified,omitempty"`
}

func (m *WatcherMetadata) UnmarshalJSON(raw []byte) error {
	type fields WatcherMetadata
	wire := struct {
		*fields
		Delivery json.RawMessage `json:"pr_watcher_delivery"`
	}{fields: (*fields)(m)}
	err := json.Unmarshal(raw, &wire)
	if len(wire.Delivery) > 0 && wire.Delivery[0] == '{' {
		m.Delivery = new(WatcherDelivery)
		if deliveryErr := json.Unmarshal(wire.Delivery, m.Delivery); err == nil {
			err = deliveryErr
		}
	}
	var wrongType *json.UnmarshalTypeError
	if errors.As(err, &wrongType) {
		return nil
	}
	return err
}

type PRWatcherObservation struct {
	Verified        bool                        `json:"verified"`
	PRNumber        *big.Int                    `json:"pr_number,omitempty"`
	HeadBranch      *string                     `json:"head_branch,omitempty"`
	HeadSHA         *string                     `json:"head_sha,omitempty"`
	BaseBranch      *string                     `json:"base_branch,omitempty"`
	CIGreen         *bool                       `json:"ci_green,omitempty"`
	Merged          *bool                       `json:"merged,omitempty"`
	Closed          *bool                       `json:"closed,omitempty"`
	Conflicting     *bool                       `json:"conflicting,omitempty"`
	ReadyEntryCount *big.Int                    `json:"ready_to_merge_entry_count,omitempty"`
	ReviewComments  *ReviewReconciliation       `json:"review_comments,omitempty"`
	RequiredChecks  *[]RequiredCheckObservation `json:"required_checks,omitempty"`
}

func (o *PRWatcherObservation) UnmarshalJSON(raw []byte) error {
	type fields PRWatcherObservation
	wire := struct {
		*fields
		Count json.RawMessage `json:"ready_to_merge_entry_count"`
	}{fields: (*fields)(o)}
	err := json.Unmarshal(raw, &wire)
	if count := watcherJSONInteger(wire.Count, false); count != nil && count.Sign() >= 0 {
		o.ReadyEntryCount = count
	}
	return err
}

type ReviewReconciliation struct {
	Total                  int                      `json:"total"`
	MustFixUnresolved      []string                 `json:"must_fix_unresolved,omitzero"`
	JudgmentUnresolved     []string                 `json:"needs_user_judgment_unresolved,omitzero"`
	ValidationUnresolved   []string                 `json:"needs_pm_validation_unresolved,omitzero"`
	AwaitingDecision       []string                 `json:"awaiting_durable_pm_decision,omitzero"`
	Escalated              []string                 `json:"escalated_to_user,omitzero"`
	UserQuestions          []ReviewQuestion         `json:"user_questions,omitzero"`
	HandedOff              []string                 `json:"handed_off,omitzero"`
	Addressed              []string                 `json:"addressed,omitzero"`
	Rejected               []string                 `json:"rejected,omitzero"`
	RejectedDivergent      []ReviewDiscrepancy      `json:"rejected_divergent,omitzero"`
	RejectedUnverifiable   []ReviewDiscrepancy      `json:"rejected_unverifiable,omitzero"`
	RejectedBlocking       []string                 `json:"rejected_blocking,omitzero"`
	AddressedDivergent     []ReviewDiscrepancy      `json:"addressed_divergent,omitzero"`
	AddressedUnverifiable  []ReviewDiscrepancy      `json:"addressed_unverifiable,omitzero"`
	ThreadStateUnavailable *ReviewThreadUnavailable `json:"thread_state_unavailable,omitempty"`
}

type ReviewQuestion struct {
	CommentKey string  `json:"comment_key"`
	Question   *string `json:"question"`
}

type ReviewDiscrepancy struct {
	CommentKey string `json:"comment_key"`
	Reason     string `json:"reason"`
}

type ReviewThreadUnavailable struct {
	CommentKeys []string `json:"comment_keys"`
	Reason      string   `json:"reason"`
}

type RequiredCheckObservation struct {
	FailureKey     string  `json:"failure_key"`
	Name           string  `json:"name"`
	URL            string  `json:"url"`
	State          string  `json:"state"`
	Classification *string `json:"classification"`
	AttemptCount   int     `json:"attempt_count"`
}

type PRConflict struct {
	PRNumber         *big.Int `json:"pr_number,omitempty"`
	HeadSHA          *string  `json:"head_sha,omitempty"`
	BaseBranch       *string  `json:"base_branch,omitempty"`
	DeliveryFailures *big.Int `json:"delivery_failures,omitempty"`
}

func (c *PRConflict) UnmarshalJSON(raw []byte) error {
	type fields PRConflict
	wire := struct {
		*fields
		PRNumber json.RawMessage `json:"pr_number"`
		Failures json.RawMessage `json:"delivery_failures"`
	}{fields: (*fields)(c)}
	err := json.Unmarshal(raw, &wire)
	c.PRNumber = watcherJSONInteger(wire.PRNumber, true)
	c.DeliveryFailures = watcherJSONInteger(wire.Failures, false)
	return err
}

func watcherJSONInteger(raw []byte, allowEquivalentNumber bool) *big.Int {
	value, err := pyjson.Decode(raw)
	if err != nil {
		return nil
	}
	if n, ok := value.(*big.Int); ok {
		return n
	}
	if allowEquivalentNumber {
		switch n := value.(type) {
		case float64:
			if !math.IsInf(n, 0) && !math.IsNaN(n) {
				value, exact := new(big.Float).SetFloat64(n).Int(nil)
				if exact == big.Exact {
					return value
				}
			}
		case bool:
			if n {
				return big.NewInt(1)
			}
			return new(big.Int)
		}
	}
	return nil
}

type PRReviewContract struct {
	saved          json.RawMessage
	BodySHA256     string `json:"body_sha256"`
	LastEditedAt   string `json:"last_edited_at"`
	PreviousRounds int    `json:"previous_rounds"`
	CommentPending bool   `json:"comment_pending"`
}

func (c *PRReviewContract) UnmarshalJSON(raw []byte) error {
	type fields PRReviewContract
	err := json.Unmarshal(raw, (*fields)(c))
	c.saved = append(json.RawMessage(nil), raw...)
	return err
}

type IssueAttention struct {
	CIFailed bool  `json:"attention:ci-failed"`
	Conflict bool  `json:"attention:conflict"`
	Review   *bool `json:"attention:review"`
}

type IssueLabelProjection struct {
	HeadSHA    *string         `json:"head_sha,omitempty"`
	Attention  *IssueAttention `json:"attention,omitempty"`
	ObservedAt *string         `json:"observed_at,omitempty"`
}

type MergeObservation struct {
	Outcome        string   `json:"outcome,omitempty"`
	PRState        *string  `json:"pr_state,omitempty"`
	PRNumber       *big.Int `json:"pr_number,omitempty"`
	PRURL          *string  `json:"pr_url,omitempty"`
	HeadBranch     *string  `json:"head_branch,omitempty"`
	HeadSHA        string   `json:"head_sha,omitempty"`
	BaseBranch     string   `json:"base_branch,omitempty"`
	BaseSHA        string   `json:"base_sha,omitempty"`
	MergedAt       string   `json:"merged_at,omitempty"`
	ObservedAt     string   `json:"observed_at,omitempty"`
	MergeCommitSHA string   `json:"merge_commit_sha,omitempty"`
	MergedBy       *string  `json:"merged_by"`
	LandingSHAs    []string `json:"landing_shas,omitempty"`
	MergeMethod    string   `json:"merge_method,omitempty"`
}

// External observations without a work record did not include a merge actor.
func (m MergeObservation) MarshalJSON() ([]byte, error) {
	type fields MergeObservation
	if m.Outcome != "" && m.MergeMethod == "" && m.MergedBy == nil {
		return json.Marshal(struct {
			fields
			OmitActor *string `json:"merged_by,omitempty"`
		}{fields: fields(m)})
	}
	return json.Marshal(fields(m))
}

type WorkspaceClose struct {
	State       string `json:"state"`
	At          string `json:"at,omitempty"`
	WorkspaceID string `json:"workspace_id,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

type WorktreeCleanup struct {
	Path               string `json:"path"`
	Outcome            string `json:"outcome"`
	Reason             string `json:"reason,omitempty"`
	HeadSHA            string `json:"head_sha,omitempty"`
	StoppedProcesses   *int   `json:"stopped_processes,omitempty"`
	RemainingProcesses *int   `json:"remaining_processes,omitempty"`
}

type ReadyNotification struct {
	PRNumber   int      `json:"pr_number"`
	EntryCount *big.Int `json:"entry_count"`
}

// ReadyNotificationMarker accepts historic JSON number representations.
type ReadyNotificationMarker struct {
	PRNumber   json.RawMessage `json:"pr_number"`
	EntryCount json.RawMessage `json:"entry_count"`
}

func (m *ReadyNotificationMarker) Matches(n ReadyNotification) bool {
	if m == nil {
		return false
	}
	pr, prErr := pyjson.Decode(m.PRNumber)
	entry, entryErr := pyjson.Decode(m.EntryCount)
	return prErr == nil && entryErr == nil && pyjson.Equal(pr, n.PRNumber) && pyjson.Equal(entry, n.EntryCount)
}

type ForeignCommitObservation struct {
	PRNumber           int      `json:"pr_number"`
	HeadSHA            string   `json:"head_sha"`
	BaseBranch         string   `json:"base_branch"`
	ParentBranch       string   `json:"parent_branch"`
	RunCreatedAt       string   `json:"run_created_at"`
	PRCommitCount      int      `json:"pr_commit_count"`
	ForeignCommitCount int      `json:"foreign_commit_count"`
	ForeignCommitSHAs  []string `json:"foreign_commit_shas"`
	ConfirmedByResume  string   `json:"confirmed_by_resume,omitempty"`
}

type WatcherDelivery struct {
	Evidence          json.RawMessage `json:"-"`
	saved             json.RawMessage
	Kind              string               `json:"kind"`
	State             string               `json:"state"`
	Keys              []string             `json:"keys"`
	PRNumber          *big.Int             `json:"pr_number"`
	HeadSHA           string               `json:"head_sha"`
	Generation        string               `json:"orchestration_generation"`
	JudgmentReplyIDs  []string             `json:"judgment_reply_ids,omitempty"`
	TerminalError     string               `json:"terminal_error,omitempty"`
	Reason            string               `json:"reason,omitempty"`
	Identity          *herdr.AuditIdentity `json:"identity,omitempty"`
	BlockReason       string               `json:"block_reason,omitempty"`
	InspectionBlocker string               `json:"inspection_blocker,omitempty"`
	SessionID         string               `json:"session_id,omitempty"`
}

func (r WatcherDelivery) IdentityDescription() string {
	raw, _ := json.Marshal(r.Identity)
	if len(r.saved) != 0 {
		var receipt struct {
			Identity json.RawMessage `json:"identity"`
		}
		_ = json.Unmarshal(r.saved, &receipt)
		raw = receipt.Identity
	}
	identity, _ := pyjson.Decode(raw)
	return pyjson.Str(identity)
}

// Herdr evidence is a protocol document. Preserve its fields verbatim alongside
// the typed receipt, including the explicit null blocker on a normal delivery.
func (r WatcherDelivery) MarshalJSON() ([]byte, error) {
	type fields WatcherDelivery
	var values map[string]json.RawMessage
	if len(r.saved) != 0 {
		if err := json.Unmarshal(r.saved, &values); err != nil {
			return nil, err
		}
	} else {
		if len(r.Evidence) != 0 {
			if err := json.Unmarshal(r.Evidence, &values); err != nil {
				return nil, err
			}
		}
		if values == nil {
			values = make(map[string]json.RawMessage)
		}
		raw, err := json.Marshal(fields(r))
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &values); err != nil {
			return nil, err
		}
	}
	if r.SessionID == "" {
		delete(values, "session_id")
	}
	return json.Marshal(values)
}

func (r *WatcherDelivery) UnmarshalJSON(raw []byte) error {
	type fields WatcherDelivery
	wire := struct {
		*fields
		Number json.RawMessage `json:"pr_number"`
	}{fields: (*fields)(r)}
	err := json.Unmarshal(raw, &wire)
	r.PRNumber = watcherJSONInteger(wire.Number, true)
	r.saved = append(json.RawMessage(nil), raw...)
	return err
}
