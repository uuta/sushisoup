package store

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

type ReviewRunSnapshot struct {
	RunID            string            `json:"run_id"`
	Repository       string            `json:"repository_full_name"`
	SourceRepository string            `json:"source_repository"`
	Issue            int               `json:"github_issue_number"`
	Status           string            `json:"status"`
	RunnerID         string            `json:"runner_id"`
	MachineID        string            `json:"machine_id"`
	WorktreeBasename string            `json:"worktree_basename"`
	PRNumber         *int              `json:"pr_number"`
	Metadata         ReviewRunMetadata `json:"metadata"`
}

func (run ReviewRunSnapshot) Dispatchable() bool {
	return run.Metadata.OrchestrationMode == "finite_steps" && run.Metadata.Backend == "noninteractive"
}

type ReviewRunMetadata struct {
	OrchestrationMode string
	Backend           string
	ExecutionID       *string
	Generation        int64

	// Only needed to reproduce historical status output for non-string values.
	oldBackend json.RawMessage
}

func (m *ReviewRunMetadata) UnmarshalJSON(raw []byte) error {
	*m = ReviewRunMetadata{Backend: "tmux"}
	// The old reader treated unexpected metadata values as absent for dispatch.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		fields = nil
	}
	_ = json.Unmarshal(fields["review_execution_id"], &m.ExecutionID)
	_ = json.Unmarshal(fields["orchestration_mode"], &m.OrchestrationMode)
	rawBackend := fields["review_backend"]
	var backend *string
	switch {
	case len(rawBackend) == 0:
	case json.Unmarshal(rawBackend, &backend) == nil && backend != nil:
		m.Backend = *backend
	default:
		m.Backend = ""
		m.oldBackend = rawBackend
	}
	var generation int64
	if err := json.Unmarshal(fields["local_review_generation"], &generation); err == nil && generation >= 0 {
		m.Generation = generation
	}
	return nil
}

func (m ReviewRunMetadata) StatusBackend() any {
	if m.oldBackend != nil {
		value, _ := pyjson.Decode(m.oldBackend)
		return value
	}
	return m.Backend
}

// ReviewTimestamp retains PostgreSQL's original timestamp spelling for status.
type ReviewTimestamp string

func (t ReviewTimestamp) Time() (time.Time, error) {
	return time.Parse(time.RFC3339Nano, string(t))
}

// Field order follows the execution table and the status query's budget columns.
type ReviewExecution struct {
	ExecutionID           string           `json:"execution_id"`
	RunID                 string           `json:"agent_run_id"`
	Generation            int64            `json:"generation"`
	HeadSHA               string           `json:"head_sha"`
	RequestSHA256         string           `json:"request_sha256"`
	State                 string           `json:"state"`
	OwnerToken            *string          `json:"owner_token"`
	ArtifactRelativePath  string           `json:"artifact_relative_path"`
	ResultSHA256          *string          `json:"result_sha256"`
	ErrorCode             *string          `json:"error_code"`
	EnqueuedAt            ReviewTimestamp  `json:"enqueued_at"`
	StartedAt             *ReviewTimestamp `json:"started_at"`
	DeadlineAt            ReviewTimestamp  `json:"deadline_at"`
	CompletedAt           *ReviewTimestamp `json:"completed_at"`
	ConsumedAt            *ReviewTimestamp `json:"consumed_at"`
	Events                ReviewEvents     `json:"events"`
	Outcome               *string          `json:"outcome"`
	NextAction            *string          `json:"next_action"`
	AttemptCount          int              `json:"attempt_count"`
	RetryNotBefore        *ReviewTimestamp `json:"retry_not_before"`
	CandidateSubmissionID *string          `json:"candidate_submission_id"`
	BudgetCycle           int              `json:"local_review_budget_cycle"`
	FixRoundsUsed         int              `json:"local_review_fix_rounds_used"`
}

type ReviewArtifactHashes struct {
	Version int               `json:"version"`
	Manager string            `json:"manager"`
	Lenses  map[string]string `json:"lenses"`
}

func (a ReviewArtifactHashes) valid() bool {
	isSHA := func(value string) bool {
		return len(value) == 64 && strings.Trim(value, "0123456789abcdef") == ""
	}
	if a.Version != 1 || !isSHA(a.Manager) || len(a.Lenses) == 0 {
		return false
	}
	for name, hash := range a.Lenses {
		if pytext.Strip(name) == "" || !isSHA(hash) {
			return false
		}
	}
	return true
}

type ReviewCall struct {
	Role        string `json:"role,omitempty"`
	Engine      string `json:"engine,omitempty"`
	Model       string `json:"model,omitempty"`
	Effort      string `json:"effort,omitempty"`
	Call        string `json:"call,omitempty"`
	Attempt     int    `json:"attempt,omitempty"`
	ErrorCode   string `json:"error_code,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	CompletedAt string `json:"completed_at,omitempty"`
}

type ReviewRetryRejection struct {
	Reason string `json:"reason"`
}

type ReviewEvents struct {
	Artifacts                 *ReviewArtifactHashes
	FailedCall                *ReviewCall
	ManagerFormatRetried      bool
	Calls                     map[string]ReviewCall
	RetryRejected             ReviewRetryRejection
	InvalidFinalResultMustFix string

	// Audit JSON includes timestamps and historical event keys that this worker
	// does not interpret. Keep their order and values for status serialization.
	audit json.RawMessage
}

func (e *ReviewEvents) UnmarshalJSON(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	e.audit = append(e.audit[:0], raw...)
	e.Calls = make(map[string]ReviewCall)
	for key, value := range fields {
		switch key {
		case "review_artifacts":
			var anchors ReviewArtifactHashes
			if err := json.Unmarshal(value, &anchors); err == nil && anchors.Version == 1 && anchors.Lenses != nil {
				e.Artifacts = &anchors
			}
		case "failed_call":
			var failed ReviewCall
			if err := json.Unmarshal(value, &failed); err == nil && failed != (ReviewCall{}) {
				e.FailedCall = &failed
			}
		case "manager_format_retry":
			e.ManagerFormatRetried = true
		case "retry_rejected":
			_ = json.Unmarshal(value, &e.RetryRejected)
		case "invalid_final_result_must_fix":
			_ = json.Unmarshal(value, &e.InvalidFinalResultMustFix)
		default:
			if strings.Contains(key, "_completed_attempt_") {
				var call ReviewCall
				if err := json.Unmarshal(value, &call); err == nil {
					e.Calls[key] = call
				}
			}
		}
	}
	return nil
}

// MarshalJSON emits the stored event document used by the status command.
func (e ReviewEvents) MarshalJSON() ([]byte, error) {
	if e.audit == nil {
		return []byte("{}"), nil
	}
	return e.audit, nil
}

type ReviewSelection struct {
	WorkflowIdentifier string `json:"workflow_identifier"`
	WorkflowVersion    string `json:"workflow_version"`
	InputSHA256        string `json:"input_sha256"`
	// The candidate input is a protocol document hashed in canonical JSON.
	Input         json.RawMessage             `json:"review_input"`
	Configuration ReviewWorkflowConfiguration `json:"workflow_configuration"`
}

type ReviewModelPolicy struct {
	Engine, Model, Effort string
}

type ReviewLensPolicy struct {
	Name string
	ReviewModelPolicy
}

type ReviewWorkflowConfiguration struct {
	Profile     string
	Floor       []string
	Lenses      []ReviewLensPolicy
	Manager     ReviewModelPolicy
	OptionalCap int
}

func (c *ReviewWorkflowConfiguration) UnmarshalJSON(raw []byte) error {
	value, err := pyjson.Decode(raw)
	if err != nil {
		return err
	}
	*c = ReviewWorkflowConfiguration{}
	if o, ok := value.(*pyjson.Object); ok && len(o.Fields) == 0 {
		return nil
	}
	spec, err := reviewprotocol.ValidateSpecification(value)
	if err != nil {
		return err
	}
	c.Profile = spec.Get("profile").(string)
	for _, lens := range spec.Get("floor").([]any) {
		c.Floor = append(c.Floor, lens.(string))
	}
	for _, field := range spec.Get("lenses").(*pyjson.Object).Fields {
		c.Lenses = append(c.Lenses, ReviewLensPolicy{Name: field.Key, ReviewModelPolicy: modelPolicy(field.Value)})
	}
	c.Manager = modelPolicy(spec.Get("manager"))
	c.OptionalCap = int(reviewInt(spec.Get("optional_cap")))
	return nil
}

func modelPolicy(value any) ReviewModelPolicy {
	p := value.([]any)
	return ReviewModelPolicy{Engine: p[0].(string), Model: p[1].(string), Effort: p[2].(string)}
}

func (c ReviewWorkflowConfiguration) ProtocolObject() *pyjson.Object {
	if c.Profile == "" {
		return pyjson.O()
	}
	lenses := pyjson.O()
	for _, p := range c.Lenses {
		lenses.Set(p.Name, []any{p.Engine, p.Model, p.Effort})
	}
	floor := make([]any, 0, len(c.Floor))
	for _, name := range c.Floor {
		floor = append(floor, name)
	}
	return pyjson.O("profile", c.Profile, "floor", floor, "lenses", lenses,
		"manager", []any{c.Manager.Engine, c.Manager.Model, c.Manager.Effort}, "optional_cap", c.OptionalCap)
}
