package store

import (
	"encoding/json"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"math/big"
	"time"
)

// RecordedPolicy follows recorded_policy's per-column truthy fallback.
func RecordedPolicy(row *pyjson.Object, role, prefix string) []string {
	values := make([]string, 3)
	for i, key := range []string{"engine", "model", "effort"} {
		if v := row.Get(prefix + key); pyjson.Truthy(v) {
			values[i] = pyjson.Str(v)
		}
	}
	return recordedPolicy(role, values...)
}

func recordedPolicy(role string, values ...string) []string {
	defaults := RoleDefaults().Get(role).([]any)
	for i := range values {
		if values[i] == "" {
			values[i] = defaults[i].(string)
		}
	}
	return values
}
func (s *Store) PMRecordTerminal(run *PMRun, id string, identity *herdr.SessionIdentity, receipt *DeliveryReceipt) (policy []string, err error) {
	delivery, err := deliveryObject(receipt)
	if err != nil {
		return nil, err
	}
	err = s.finiteLocked(run.RunID, func(tx *ReviewTx, current *pyjson.Object) error {
		generation := run.Metadata.Generation
		if reviewObject(current.Get("metadata")).Get("orchestration_generation") != generation {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "Engineer terminal generation changed")
		}
		step, e := reviewOne(tx.tx, pmRecordEngineerTerminal1SQL, id, current.Get("run_id"), generation)
		if e != nil {
			return e
		}
		if step == nil || reviewMember(current.Get("status"), "done", "cancelled", "blocked") {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "Engineer terminal effect no longer authorized")
		}
		policy = RecordedPolicy(current, "engineer", "engineer_")
		if identity != nil {
			fields := []struct{ key, value string }{
				{"session", identity.Session}, {"workspace_id", identity.WorkspaceID},
				{"pane_id", identity.PaneID}, {"agent_name", identity.AgentName}, {"terminal_id", identity.TerminalID},
			}
			bound := false
			for _, field := range fields {
				v := current.Get("herdr_" + field.key)
				if !pyjson.Truthy(v) {
					continue
				}
				if v != field.value {
					return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "Engineer terminal identity already bound")
				}
				bound = true
			}
			if !bound && step.Get("rewrite") != true {
				overrides, e := modelOverrides(tx.tx)
				if e != nil {
					return e
				}
				setting := RoleDefaults().Get("engineer").([]any)
				if override, ok := overrides.Lookup("engineer"); ok {
					setting = override.([]any)
				}
				for i, value := range setting {
					policy[i] = pyjson.Str(value)
				}
			}
			_, e = tx.tx.Exec(reviewContext, `UPDATE agent_runs SET herdr_session=$1,herdr_workspace_id=$2,herdr_pane_id=$3,herdr_agent_name=$4,herdr_terminal_id=$5,engineer_engine=$6,engineer_model=$7,engineer_effort=$8 WHERE run_id=$9`, identity.Session, identity.WorkspaceID, identity.PaneID, identity.AgentName, identity.TerminalID, policy[0], policy[1], policy[2], current.Get("run_id"))
			if e != nil {
				return e
			}
		}
		if delivery == nil {
			return nil
		}
		sessionID, _ := delivery.Get("session_id").(string)
		if delivery.Get("state") != "delivered" {
			sessionID = ""
		}
		if e := recordEngineerSession(tx.tx, current, policy[0], id, sessionID); e != nil {
			return e
		}
		// Session observations live only in run_events, not in metadata.
		delivery.Delete("session_id")
		raw, e := pyjson.EncodeEvidence(delivery, pyjson.Unicode)
		if e != nil {
			return e
		}
		_, e = tx.tx.Exec(reviewContext, pmRecordEngineerTerminal2SQL, string(raw), current.Get("run_id"))
		return e
	})
	return
}
func (s *Store) PMFinishTriage(runID string, stepID, kind string, document json.RawMessage) error {
	input, err := protocolObject(document)
	if err != nil {
		return err
	}
	return s.finiteLocked(runID, func(tx *ReviewTx, run *pyjson.Object) error {
		parent, e := reviewOne(tx.tx, pmFinishTriageEffect1SQL, stepID)
		if e != nil {
			return e
		}
		expected := map[string][2]string{"fix_handoff": {"fix", "fixing"}, "pr_preparation": {"prepare_pr", "reviewing"}}[kind]
		if parent == nil || parent.Get("step_kind") != "triage" || parent.Get("effect_state") != "applying" || parent.Get("run_generation") != reviewObject(run.Get("metadata")).Get("orchestration_generation") || reviewObject(parent.Get("result")).Get("action") != expected[0] || run.Get("status") != expected[1] || parent.Get("agent_run_id") != run.Get("run_id") || parent.Get("source_review_execution_id") != reviewObject(run.Get("metadata")).Get("review_execution_id") {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "triage effect authorization changed")
		}
		review, e := reviewOne(tx.tx, pmFinishTriageEffect2SQL, parent.Get("source_review_execution_id"), run.Get("run_id"))
		if e != nil {
			return e
		}
		authorized := review != nil
		if authorized {
			if kind == "fix_handoff" {
				authorized = reviewprotocol.RequiresEngineerFollowup(review.Get("status"), review.Get("blocker_kind"))
			} else {
				authorized = review.Get("status") == "clean" || review.Get("residual") == true
			}
			next := "open_pr"
			if kind == "fix_handoff" {
				next = "fix"
			}
			authorized = authorized && review.Get("next_step") == next && review.Get("applied_at") != nil && input.Get("review_status") == pmprotocol.AppliedReviewStatus(next, pyjson.Str(review.Get("status")))
		}
		if !authorized {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "triage review authorization changed")
		}
		if source, _ := run.Get("source_repository").(string); !HasWritableTaskIssue(source) {
			snapshot, err := reviewOne(tx.tx, `SELECT i.title,i.body FROM work_records w
                JOIN issue_snapshots i ON i.work_record_id=w.id
                WHERE w.agent_run_id=$1 AND i.run_generation=$2`, run.Get("run_id"), parent.Get("run_generation"))
			if err != nil {
				return err
			}
			if snapshot == nil {
				return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "external task handoff requires its approved snapshot")
			}
			input.Set("run_id", run.Get("run_id"))
			input.Set("source_repository", source)
			input.Set("issue_title", snapshot.Get("title"))
			input.Set("issue_contract", snapshot.Get("body"))
		}
		input.Delete("rewrite")
		if kind == "fix_handoff" && review.Get("rewrite_authorized") == true {
			input.Set("rewrite", true)
		}
		if input.Get("review_status") == "residual" {
			parentInput := reviewObject(parent.Get("input"))
			for _, key := range []string{"head_sha", "must_fix"} {
				input.Set(key, parentInput.Get(key))
			}
		}
		id, e := UUID()
		if e != nil {
			return e
		}
		hash, e := CommandHash(input)
		if e != nil {
			return e
		}
		if _, e = tx.insertFiniteStep(pyjson.Str(run.Get("run_id")), pyjson.Str(reviewObject(run.Get("metadata")).Get("orchestration_generation")), id, kind, "step:"+pyjson.Str(parent.Get("step_execution_id")), input, hash, time.Now().UTC().Add(900*time.Second), parent.Get("source_review_execution_id"), parent.Get("step_execution_id")); e != nil {
			return e
		}
		_, e = tx.tx.Exec(reviewContext, pmFinishTriageEffect3SQL, parent.Get("step_execution_id"))
		return e
	})
}
func (tx *ReviewTx) PMEnqueueReviewTriage(run *PMRun, id string, raw json.RawMessage) error {
	input, err := protocolObject(raw)
	if err != nil {
		return err
	}
	review, e := reviewOne(tx.tx, pmEnqueueReviewTriageLocked1SQL, id, run.RunID)
	if e != nil {
		return e
	}
	meta := run.Metadata
	if review == nil || review.Get("state") != "completed" || review.Get("applied_at") == nil || input.Get("review_status") != pmprotocol.AppliedReviewStatus(pyjson.Str(review.Get("next_step")), pyjson.Str(review.Get("result_status"))) || input.Get("source_review_status") != review.Get("result_status") || (meta.ReviewExecutionID == nil || *meta.ReviewExecutionID != id) || meta.ReviewExecutionConsumed != id {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "triage requires the applied current review result")
	}
	if input.Get("review_status") == "residual" {
		if review.Get("residual") != true {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "residual PR preparation requires a completed post-rewrite fix")
		}
		doc, _, e := reviewResultContext(tx.tx, id, false)
		if e != nil {
			return e
		}
		input.Set("head_sha", review.Get("head_sha"))
		input.Set("must_fix", doc.Get("must_fix"))
	}
	input.Delete("rewrite")
	if review.Get("rewrite_authorized") == true {
		input.Set("rewrite", true)
	}
	key := "review:" + id
	existing, e := reviewOne(tx.tx, `SELECT * FROM pm_step_executions WHERE agent_run_id=$1 AND step_kind=$2 AND dedupe_key=$3`, run.RunID, "triage", key)
	if e != nil {
		return e
	}
	if existing != nil {
		old := reviewObject(existing.Get("input"))
		_, hasEvidence := old.Lookup("submission_evidence")
		_, hasCandidate := old.Lookup("candidate_submission_id")
		before := input.Copy()
		before.Delete("submission_evidence")
		before.Delete("candidate_submission_id")
		hash, e := CommandHash(before)
		if e != nil {
			return e
		}
		if !hasEvidence && !hasCandidate && existing.Get("input_sha256") == hash {
			if existing.Get("run_generation") != meta.Generation {
				return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "PM step belongs to a superseded run generation")
			}
			return nil
		}
	}
	step, e := UUID()
	if e != nil {
		return e
	}
	hash, e := CommandHash(input)
	if e != nil {
		return e
	}
	_, e = tx.insertFiniteStep(run.RunID, meta.Generation, step, "triage", key, input, hash, time.Now().UTC().Add(900*time.Second), id, nil)
	return e
}
func (s *Store) PMFinishSelection(runID string, job *PMStep, observation *EngineerSessionObservation) error {
	input, err := protocolObject(job.Input)
	if err != nil {
		return err
	}
	document, err := pyjson.Decode(job.Result)
	if err != nil {
		return err
	}
	result, err := pmprotocol.Validate("review_selection", document, input)
	if err != nil {
		return err
	}
	if result.Get("action") != "select_review" {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review selection did not choose a workflow")
	}
	return s.finiteLocked(runID, func(tx *ReviewTx, run *pyjson.Object) error {
		step, e := reviewOne(tx.tx, pmFinishReviewSelectionEffect1SQL, job.ID)
		if e != nil {
			return e
		}
		selection, e := reviewOne(tx.tx, pmFinishReviewSelectionEffect2SQL, job.ID)
		if e != nil {
			return e
		}
		if step == nil || selection == nil || step.Get("agent_run_id") != run.Get("run_id") || selection.Get("agent_run_id") != run.Get("run_id") || step.Get("state") != "completed" || step.Get("effect_state") != "applying" || step.Get("step_kind") != "review_selection" || step.Get("run_generation") != reviewObject(run.Get("metadata")).Get("orchestration_generation") || !reviewMember(run.Get("status"), "engineering", "fixing") || run.Get("pr_number") != nil {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review selection authorization changed")
		}
		input := reviewObject(selection.Get("review_input"))
		hash, e := CommandHash(input)
		if e != nil {
			return e
		}
		if selection.Get("input_sha256") != hash || selection.Get("input_sha256") != reviewObject(step.Get("input")).Get("review_input_sha256") {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "persisted review selection input changed")
		}
		if _, e = pmprotocol.Validate("review_selection", result, reviewObject(step.Get("input"))); e != nil {
			return e
		}
		chosen := reviewObject(result.Get("configuration"))
		if options, ok := input.Lookup("profile_options"); ok {
			chosen = reviewObject(reviewObject(options).Get(pyjson.Str(chosen.Get("profile"))))
		}
		request, e := reviewprotocol.ResolveRequest(input, chosen)
		if e != nil {
			return e
		}
		if _, e = reviewprotocol.ValidateRequest(request); e != nil {
			return e
		}
		if selection.Get("selected_at") != nil && (!pyjson.Equal(selection.Get("workflow_identifier"), result.Get("workflow_identifier")) || !pyjson.Equal(selection.Get("workflow_version"), result.Get("workflow_version")) || !pyjson.Equal(selection.Get("workflow_configuration"), chosen)) {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review workflow selection is immutable")
		}
		raw, e := reviewJSON(chosen)
		if e != nil {
			return e
		}
		selection, e = reviewOne(tx.tx, pmFinishReviewSelectionEffect3SQL, result.Get("workflow_identifier"), result.Get("workflow_version"), raw, selection.Get("selection_id"))
		if e != nil {
			return e
		}
		tag, e := tx.tx.Exec(reviewContext, pmFinishReviewSelectionEffect4SQL, job.ID)
		if e != nil {
			return e
		}
		if tag.RowsAffected() != 1 {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review selection effect ownership changed")
		}
		hash, e = CommandHash(request)
		if e != nil {
			return e
		}
		if e = s.pmEnqueueReview(tx, run, selection, pyjson.Str(reviewObject(step.Get("input")).Get("head_sha")), hash); e != nil {
			return e
		}
		candidate, e := reviewOne(tx.tx, "SELECT pm_step_execution_id FROM engineer_submissions WHERE submission_id=$1 AND agent_run_id=$2 AND run_generation=$3", selection.Get("candidate_submission_id"), run.Get("run_id"), step.Get("run_generation"))
		if e != nil {
			return e
		}
		if candidate == nil || candidate.Get("pm_step_execution_id") != reviewObject(step.Get("input")).Get("assignment_step_id") || selection.Get("candidate_submission_id") != reviewObject(step.Get("input")).Get("candidate_submission_id") {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review selection candidate changed")
		}
		if observation.matches(run) {
			if e = recordEngineerSession(tx.tx, run, observation.Engine, pyjson.Str(candidate.Get("pm_step_execution_id")), observation.SessionID); e != nil {
				return e
			}
		}
		_, e = tx.tx.Exec(reviewContext, pmFinishReviewSelectionEffect5SQL, selection.Get("selection_id"))
		return e
	})
}
func (s *Store) pmEnqueueReview(tx *ReviewTx, run, selection *pyjson.Object, head, hash string) error {
	id := selection.Get("review_execution_id")
	candidate := selection.Get("candidate_submission_id")
	if run.Get("runner_id") != s.Identity.Runner || run.Get("machine_id") != s.Identity.Machine {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "run belongs to another runner/machine")
	}
	meta := reviewObject(run.Get("metadata"))
	if meta.Get("review_backend") != "noninteractive" {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "historical tmux reviewer runs are read-only and cannot start or recover a reviewer execution")
	}
	existing, e := reviewOne(tx.tx, pmEnqueueLocked1SQL, id)
	if e != nil {
		return e
	}
	if existing != nil {
		if existing.Get("agent_run_id") != run.Get("run_id") || existing.Get("head_sha") != head || existing.Get("request_sha256") != hash || existing.Get("candidate_submission_id") != candidate {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "request identity was reused with different inputs")
		}
		return nil
	}
	if meta.Get("orchestration_mode") == "finite_steps" {
		recorded, e := reviewOne(tx.tx, pmEnqueueLocked2SQL, id, candidate, run.Get("run_id"))
		if e != nil {
			return e
		}
		if recorded == nil {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review dispatch requires its persisted candidate selection")
		}
		request, e := reviewprotocol.ResolveRequest(reviewObject(recorded.Get("review_input")), reviewObject(recorded.Get("workflow_configuration")))
		if e != nil {
			return e
		}
		actual, e := CommandHash(request)
		if e != nil {
			return e
		}
		if request.Get("head_sha") != head || actual != hash {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review dispatch input differs from the persisted selection")
		}
	}
	active, e := reviewOne(tx.tx, pmEnqueueLocked3SQL, run.Get("run_id"))
	if e != nil {
		return e
	}
	if active != nil {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "prior review remains active or uncertain; inspect before a new request")
	}
	if !reviewMember(run.Get("status"), "engineering", "fixing") || run.Get("pr_number") != nil {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "run is not eligible for a new pre-PR review")
	}
	generation := new(big.Int)
	generation.SetString(pyjson.Str(ReviewGeneration(meta)), 10)
	generation.Add(generation, big.NewInt(1))
	if !generation.IsInt64() {
		return reviewprotocol.NewError(reviewprotocol.ClassNumericValueOutOfRange, "bigint out of range")
	}
	if _, e = reviewOne(tx.tx, pmEnqueueLocked4SQL, id, run.Get("run_id"), generation.Int64(), head, hash, "tmp/review-executions/"+pyjson.Str(id), time.Now().UTC().Add(3600*time.Second), candidate); e != nil {
		return e
	}
	raw, e := reviewJSON(pyjson.O("local_review_generation", generation, "review_execution_id", id, "engineer_submission_id", candidate))
	if e != nil {
		return e
	}
	_, e = tx.tx.Exec(reviewContext, pmEnqueueLocked5SQL, raw, run.Get("run_id"))
	return e
}

func deliveryObject(receipt *DeliveryReceipt) (*pyjson.Object, error) {
	if receipt == nil {
		return nil, nil
	}
	out := pyjson.O()
	if len(receipt.previous) != 0 {
		value, err := pyjson.Decode(receipt.previous)
		if err != nil {
			return nil, err
		}
		out = reviewObject(value)
	}
	out.Set("step_id", receipt.StepID)
	out.Set("state", receipt.State)
	if receipt.StartAttempted != nil {
		out.Set("start_attempted", *receipt.StartAttempted)
	}
	if receipt.Error != "" || receipt.Reason != "" {
		out.Set("error", receipt.Error)
		out.Set("reason", receipt.Reason)
	}
	if len(receipt.FallbackIdentity) != 0 {
		id, err := protocolObject(receipt.FallbackIdentity)
		if err != nil {
			return nil, err
		}
		out.Set("identity", id)
	}
	if len(receipt.Payload) != 0 {
		value, err := pyjson.DecodeWithOptions(receipt.Payload, pyjson.DecodeOptions{Evidence: true})
		if err != nil {
			return nil, err
		}
		for _, field := range reviewObject(value).Fields {
			out.Set(field.Key, field.Value)
		}
	}
	return out, nil
}
