package store

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// PMRun is the operational view of a run. Metadata updates still use the
// persisted document so keys outside this view survive writes.
type PMRun struct {
	RunID            string        `json:"run_id"`
	Repository       string        `json:"repository_full_name"`
	SourceRepository string        `json:"source_repository"`
	Issue            int           `json:"github_issue_number"`
	Status           string        `json:"status"`
	BlockReason      *string       `json:"block_reason"`
	RunnerID         string        `json:"runner_id"`
	MachineID        string        `json:"machine_id"`
	WorktreeBasename string        `json:"worktree_basename"`
	Branch           string        `json:"branch_name"`
	ParentBranch     string        `json:"parent_branch"`
	PRNumber         *int          `json:"pr_number"`
	Metadata         PMRunMetadata `json:"metadata"`
	herdr.Binding
	Rewrite        *ReviewRewrite `json:"local_review_rewrite"`
	EngineerEngine string         `json:"engineer_engine"`
	EngineerModel  string         `json:"engineer_model"`
	EngineerEffort string         `json:"engineer_effort"`
}

func (r PMRun) HasWritableTaskIssue() bool { return HasWritableTaskIssue(r.SourceRepository) }

func (r PMRun) TaskName() string {
	if !r.HasWritableTaskIssue() {
		return "run " + r.RunID
	}
	return fmt.Sprintf("%s#%d", r.Repository, r.Issue)
}

func (r PMRun) EngineerPolicy() []string {
	return recordedPolicy("engineer", r.EngineerEngine, r.EngineerModel, r.EngineerEffort)
}

type PMRunMetadata struct {
	Mode                    string                          `json:"orchestration_mode"`
	Generation              string                          `json:"orchestration_generation"`
	EngineerBackend         string                          `json:"engineer_terminal_backend"`
	Assignment              *EngineerAssignment             `json:"engineer_assignment"`
	Delivery                DeliveryReceipt                 `json:"engineer_delivery"`
	SubmissionID            string                          `json:"engineer_submission_id"`
	ReviewBackend           string                          `json:"review_backend"`
	ReviewExecutionID       *string                         `json:"review_execution_id"`
	ReviewExecutionConsumed string                          `json:"review_execution_consumed"`
	PreparedInputs          map[string]*PreparedReviewInput `json:"prepared_review_inputs"`
}

// Operational metadata has accumulated fields from older runners. Read the
// fields this runner recognizes and leave incompatible historical values unset.
func (m *PMRunMetadata) UnmarshalJSON(raw []byte) error {
	type fields PMRunMetadata
	wire := struct {
		*fields
		Assignment json.RawMessage `json:"engineer_assignment"`
	}{fields: (*fields)(m)}
	err := json.Unmarshal(raw, &wire)
	var wrongType *json.UnmarshalTypeError
	if err != nil && !errors.As(err, &wrongType) {
		return err
	}
	if len(wire.Assignment) != 0 {
		value, err := pyjson.Decode(wire.Assignment)
		if err != nil {
			return err
		}
		if pyjson.Truthy(value) {
			m.Assignment = &EngineerAssignment{}
			_ = json.Unmarshal(wire.Assignment, m.Assignment)
		}
	}
	return nil
}

type EngineerAssignment struct {
	StepID     string  `json:"step_id"`
	Generation string  `json:"generation"`
	BaseSHA    *string `json:"base_sha"`
}

// PM step input and result are versioned protocol documents. Keep their JSON
// intact for protocol validation, prompt rendering, and hashing.
type PMStep struct {
	ID              string          `json:"step_execution_id"`
	RunID           string          `json:"agent_run_id"`
	Generation      string          `json:"run_generation"`
	Kind            string          `json:"step_kind"`
	State           string          `json:"state"`
	EffectState     string          `json:"effect_state"`
	ErrorCode       string          `json:"error_code"`
	DedupeKey       string          `json:"dedupe_key"`
	Deadline        ReviewTimestamp `json:"deadline_at"`
	SourceReviewID  string          `json:"source_review_execution_id"`
	Engine          string          `json:"engine"`
	Model           string          `json:"model"`
	Effort          string          `json:"effort"`
	Input           json.RawMessage `json:"input"`
	Result          json.RawMessage `json:"result"`
	PRFormatRequest string          `json:"pr_format_request"`
}

func (s PMStep) Policy() []string {
	return recordedPolicy("pm", s.Engine, s.Model, s.Effort)
}

type EngineerPlan struct {
	ID    string            `json:"step_execution_id"`
	Input EngineerPlanInput `json:"input"`
}

type EngineerPlanInput struct {
	Worktree *string `json:"worktree"`
	Title    string  `json:"issue_title"`
	Contract string  `json:"issue_contract"`
}

func (i *EngineerPlanInput) UnmarshalJSON(raw []byte) error {
	type fields EngineerPlanInput
	err := json.Unmarshal(raw, (*fields)(i))
	var wrongType *json.UnmarshalTypeError
	if errors.As(err, &wrongType) {
		return nil
	}
	return err
}

type EngineerAcknowledgment struct {
	SubmissionID  string `json:"submission_id"`
	PayloadSHA256 string `json:"payload_sha256"`
	Kind          string `json:"result_kind"`
	Generation    string `json:"run_generation"`
}

type PreparedReviewInput struct {
	Generation     string          `json:"run_generation"`
	HeadSHA        string          `json:"head_sha"`
	InputSHA256    string          `json:"input_sha256"`
	ProfileOptions json.RawMessage `json:"profile_options"`
}

type DeliveryReceipt struct {
	StepID         string `json:"step_id"`
	State          string `json:"state"`
	StartAttempted *bool  `json:"start_attempted,omitempty"`
	Error          string `json:"error,omitempty"`
	Reason         string `json:"reason,omitempty"`
	herdr.Delivery
	FallbackIdentity json.RawMessage `json:"-"`
	previous         json.RawMessage
}

func (r *DeliveryReceipt) UnmarshalJSON(raw []byte) error {
	type fields DeliveryReceipt
	var value fields
	err := json.Unmarshal(raw, &value)
	*r = DeliveryReceipt(value)
	r.previous = append(r.previous, raw...)
	return err
}

type Observation struct {
	Summary       string `json:"summary"`
	Location      string `json:"location"`
	Concern       string `json:"concern"`
	Benefit       string `json:"benefit"`
	ExistingIssue *int   `json:"existing_issue,omitempty"`
}

type ReservedObservation struct {
	SubmissionID string      `json:"submission_id"`
	Observation  Observation `json:"observation"`
}

type CurrentReviewResult struct {
	Status             string           `json:"status"`
	ExecutionID        string           `json:"execution_id"`
	State              string           `json:"state"`
	HeadSHA            string           `json:"head_sha"`
	Generation         int64            `json:"generation"`
	AppliedAt          *ReviewTimestamp `json:"applied_at"`
	CandidateID        *string          `json:"candidate_submission_id"`
	SubmissionEvidence json.RawMessage  `json:"submission_evidence"`
}

type AppliedReviewResult struct {
	Status   string `json:"status"`
	NextStep string `json:"next_step"`
}

type ResumeResult struct {
	Status         string          `json:"status"`
	PreviousStatus string          `json:"previous_status"`
	ResumedAt      string          `json:"resumed_at"`
	Audit          json.RawMessage `json:"-"`
}

// convertRow is for operations that also serve an existing untyped consumer,
// or whose transactional implementation still uses the original row reader.
func convertRow[T any](row *pyjson.Object, err error) (*T, error) {
	if err != nil || row == nil {
		return nil, err
	}
	raw, err := pyjson.EncodeEvidence(row, pyjson.Unicode)
	if err != nil {
		return nil, err
	}
	var result T
	if err = json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

type CatalogModel struct {
	Engine string `json:"engine"`
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

type ModelRoleSetting struct {
	Role               string
	Default, Effective ReviewModelPolicy
	Override           *ReviewModelPolicy
}

type ModelSettingsSnapshot struct {
	Catalog []*CatalogModel
	Roles   []ModelRoleSetting
}

// JSON preserves the display format and ordering of the model-settings CLI.
func (s ModelSettingsSnapshot) JSON() ([]byte, error) {
	catalog := make([]any, 0, len(s.Catalog))
	for _, model := range s.Catalog {
		catalog = append(catalog, pyjson.O("engine", model.Engine, "model", model.Model, "effort", model.Effort))
	}
	policy := func(p ReviewModelPolicy) []any { return []any{p.Engine, p.Model, p.Effort} }
	roles := pyjson.O()
	for _, role := range s.Roles {
		var override any
		if role.Override != nil {
			override = policy(*role.Override)
		}
		roles.Set(role.Role, pyjson.O("default", policy(role.Default), "override", override, "effective", policy(role.Effective)))
	}
	return pyjson.Encode(pyjson.O("catalog", catalog, "roles", roles), pyjson.ASCIIIndent)
}

func convertRows[T any](rows []*pyjson.Object, err error) ([]*T, error) {
	if err != nil {
		return nil, err
	}
	converted := make([]*T, 0, len(rows))
	for _, row := range rows {
		value, err := convertRow[T](row, nil)
		if err != nil {
			return nil, err
		}
		converted = append(converted, value)
	}
	return converted, nil
}

func protocolObject(raw json.RawMessage) (*pyjson.Object, error) {
	value, err := pyjson.Decode(raw)
	if err != nil {
		return nil, err
	}
	if object, ok := value.(*pyjson.Object); ok && object != nil {
		return object, nil
	}
	return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "expected a JSON object")
}
