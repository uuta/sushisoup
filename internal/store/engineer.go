package store

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"time"

	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/pyuuid"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func EngineerRejected(message string) error {
	return reviewprotocol.NewError(reviewprotocol.ClassEngineerReportRejected, message)
}

// EngineerMalformed rejects arguments without changing the run or consulting its assignment.
func EngineerMalformed(message string) error {
	return reviewprotocol.NewError(reviewprotocol.ClassEngineerReportMalformed, message)
}
func CommandHash(value any) (string, error) {
	raw, err := pyjson.EncodeEvidence(value, pyjson.Canonical)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}
func finiteFence(s *Store, run *pyjson.Object) error {
	if reviewObject(run.Get("metadata")).Get("orchestration_mode") != "finite_steps" {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "refusing to mix legacy and finite orchestration")
	}
	if run.Get("runner_id") != s.Identity.Runner || run.Get("machine_id") != s.Identity.Machine {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "finite orchestration run belongs to another runner")
	}
	return nil
}
func (s *Store) finiteLocked(repo string, issue int, fn func(*ReviewTx, *pyjson.Object) error) error {
	tx, err := s.conn.Begin(reviewContext)
	if err != nil {
		return err
	}
	defer tx.Rollback(reviewContext)
	run, err := reviewOne(tx, "SELECT * FROM agent_runs WHERE repository_full_name=$1 AND github_issue_number=$2 FOR UPDATE", repo, issue)
	if err != nil {
		return err
	}
	if run == nil {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "agent run must already exist")
	}
	if err = finiteFence(s, run); err != nil {
		return err
	}
	if err = fn(&ReviewTx{tx}, run); err != nil {
		return err
	}
	return tx.Commit(reviewContext)
}
func (s *Store) engineerStep(id string) (*pyjson.Object, error) {
	normal, err := pyuuid.Parse(id)
	if err != nil {
		return nil, err
	}
	return reviewOne(s.conn, "SELECT * FROM pm_step_executions WHERE step_execution_id=$1", normal)
}
func (s *Store) EngineerPlanning(repo string, issue int, generation string, fallback bool) (*EngineerPlan, error) {
	row, err := reviewTyped[EngineerPlan](s.conn, `SELECT s.* FROM pm_step_executions s JOIN agent_runs r ON r.run_id=s.agent_run_id WHERE r.repository_full_name=$1 AND r.github_issue_number=$2 AND s.step_kind='planning' AND s.dedupe_key=$3`, repo, issue, "claim:"+generation)
	if err != nil || row != nil || !fallback {
		return row, err
	}
	return reviewTyped[EngineerPlan](s.conn, `SELECT s.* FROM pm_step_executions s JOIN agent_runs r ON r.run_id=s.agent_run_id WHERE r.repository_full_name=$1 AND r.github_issue_number=$2 AND s.step_kind='planning' ORDER BY s.enqueued_at DESC LIMIT 1`, repo, issue)
}
func latestEngineer(db reviewDB, runID, generation any) (*pyjson.Object, error) {
	return reviewOne(db, `SELECT * FROM pm_step_executions WHERE agent_run_id=$1 AND run_generation=$2 AND step_kind IN ('planning','fix_handoff') ORDER BY enqueued_at DESC,step_execution_id DESC LIMIT 1`, runID, generation)
}

type engineerSubmission struct {
	Repo                               string
	Issue                              int
	Step, Generation, Base, Head, Kind string
	Evidence                           any
	Details                            *pyjson.Object
	IDs                                [4]string
	Input                              *pyjson.Object
	ActualHead                         func() (string, error)
}

// CurrentEngineerHead requests CLI resolution of the current worktree HEAD.
const CurrentEngineerHead = "HEAD"

var commandSHA = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

func ValidateEngineerHead(head string) error {
	if !commandSHA.MatchString(head) {
		return EngineerMalformed("submitted_head_sha must be a lowercase 40-64 character SHA")
	}
	return nil
}

func validateEngineer(a engineerSubmission, resolveHead bool) (*pyjson.Object, error) {
	if !commandSHA.MatchString(a.Base) {
		return nil, EngineerMalformed("base_sha must be a lowercase 40-64 character SHA")
	}
	if err := ValidateEngineerHead(a.Head); err != nil && (!resolveHead || a.Head != CurrentEngineerHead) {
		return nil, err
	}
	if !reviewMember(a.Kind, "candidate", "blocked", "failure", "uncertainty") {
		return nil, EngineerMalformed("result kind must be candidate, blocked, failure, or uncertainty")
	}
	evidence, ok := a.Evidence.(*pyjson.Object)
	if !ok || evidence == nil || len(evidence.Fields) == 0 {
		return nil, EngineerMalformed("verification evidence must be a non-empty JSON object")
	}
	if a.Details == nil {
		a.Details = pyjson.O()
	}
	if a.Kind != "candidate" {
		summary, ok := a.Details.Get("summary").(string)
		if !ok || pytext.Strip(summary) == "" {
			return nil, EngineerMalformed(a.Kind + " submission requires a specific non-empty summary")
		}
	}
	if _, err := pyjson.EncodeEvidence(pyjson.O("verification_evidence", a.Evidence, "details", a.Details), pyjson.Canonical); err != nil {
		return nil, EngineerMalformed("submission evidence must be JSON serializable")
	}
	return pyjson.O("base_sha", a.Base, "submitted_head_sha", a.Head, "result_kind", a.Kind, "verification_evidence", a.Evidence, "details", a.Details), nil
}
func (a engineerSubmission) ValidateArguments() error {
	_, _, _, err := a.validate(true)
	return err
}

func (a engineerSubmission) validate(resolveHead bool) (string, string, *pyjson.Object, error) {
	step, err := pyuuid.Parse(a.Step)
	if err != nil {
		return "", "", nil, EngineerMalformed("step and generation must be UUIDs")
	}
	generation, err := pyuuid.Parse(a.Generation)
	if err != nil {
		return "", "", nil, EngineerMalformed("step and generation must be UUIDs")
	}
	payload, err := validateEngineer(a, resolveHead)
	return step, generation, payload, err
}

func (s *Store) submitEngineer(a engineerSubmission, replayOnly bool) (submission *pyjson.Object, created bool, err error) {
	step, generation, payload, e := a.validate(false)
	if e != nil {
		return nil, false, e
	}
	payload.Set("pm_step_execution_id", step)
	payload.Set("run_generation", generation)
	err = s.finiteLocked(a.Repo, a.Issue, func(tx *ReviewTx, run *pyjson.Object) error {
		payload.Set("agent_run_id", run.Get("run_id"))
		hash, e := CommandHash(payload)
		if e != nil {
			return e
		}
		meta := reviewObject(run.Get("metadata"))
		if meta.Get("orchestration_generation") != generation {
			return EngineerRejected("stale engineer generation")
		}
		existing, e := reviewOne(tx.tx, `SELECT * FROM engineer_submissions WHERE agent_run_id=$1 AND pm_step_execution_id=$2 AND run_generation=$3 FOR UPDATE`, run.Get("run_id"), step, generation)
		if e != nil {
			return e
		}
		if existing != nil {
			if existing.Get("payload_sha256") != hash {
				return EngineerRejected("this Engineer assignment already has a different submission")
			}
			submission = existing
			return nil
		}
		// Apply new admission rules only after checking for a committed receipt.
		if a.Kind == "candidate" {
			if err := pmprotocol.ValidateSubmissionEvidence(reviewObject(payload.Get("verification_evidence"))); err != nil {
				return EngineerMalformed(fmt.Sprintf("verification evidence rejected: %s. Include a recorded outcome, for example %s", err, `{"commands":["go test ./..."],"outcomes":["passed"]}`))
			}
		}
		if replayOnly {
			return nil
		}
		job, e := latestEngineer(tx.tx, run.Get("run_id"), generation)
		if e != nil {
			return e
		}
		if job == nil || job.Get("step_execution_id") != step || job.Get("state") != "completed" || reviewObject(job.Get("result")).Get("action") != "handoff_engineer" {
			return EngineerRejected("superseded or invalid engineer handoff")
		}
		if job.Get("effect_state") == "applying" {
			return reviewprotocol.NewError(reviewprotocol.ClassEngineerHandoffPending, "engineer handoff acknowledgment is pending")
		}
		if job.Get("effect_state") != "applied" {
			return EngineerRejected("engineer handoff is not acknowledged")
		}
		assignment := reviewObject(meta.Get("engineer_assignment"))
		base := assignment.Get("base_sha")
		if a.Kind == "candidate" && base == nil {
			return EngineerRejected("Engineer assignment has no recorded base SHA")
		}
		if base != nil && base != a.Base {
			return EngineerRejected("base SHA does not match the Engineer assignment")
		}
		expected := pyjson.O("step_id", step, "generation", generation, "review_execution_id", meta.Get("review_execution_id"))
		if base != nil {
			expected.Set("base_sha", a.Base)
		}
		status := "fixing"
		if job.Get("step_kind") == "planning" {
			status = "engineering"
		}
		if run.Get("status") != status || run.Get("pr_number") != nil || !pyjson.Equal(assignment, expected) {
			return EngineerRejected("engineer assignment has advanced")
		}
		if job.Get("step_kind") == "fix_handoff" {
			prior, e := reviewOne(tx.tx, "SELECT rr.status,rr.blocker_kind,rr.next_step,rr.applied_at FROM review_results rr WHERE rr.execution_id=$1", job.Get("source_review_execution_id"))
			if e != nil {
				return e
			}
			if job.Get("source_review_execution_id") != assignment.Get("review_execution_id") || prior == nil || !reviewprotocol.RequiresEngineerFollowup(prior.Get("status"), prior.Get("blocker_kind")) || prior.Get("next_step") != "fix" || prior.Get("applied_at") == nil {
				return EngineerRejected("repair submission is not tied to the accepted current review")
			}
		}
		actual, e := a.ActualHead()
		if e != nil {
			return EngineerRejected("could not re-verify the committed worktree HEAD")
		}
		if actual != a.Head {
			return EngineerRejected("submitted HEAD changed before durable acknowledgment")
		}
		evidence, e := pyjson.EncodeEvidence(a.Evidence, pyjson.ASCII)
		if e != nil {
			return e
		}
		details, e := pyjson.EncodeEvidence(a.Details, pyjson.ASCII)
		if e != nil {
			return e
		}
		submission, e = reviewOne(tx.tx, `INSERT INTO engineer_submissions(submission_id,agent_run_id,pm_step_execution_id,run_generation,base_sha,submitted_head_sha,result_kind,verification_evidence,details,payload_sha256) VALUES($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9::jsonb,$10) RETURNING *`, a.IDs[0], run.Get("run_id"), step, generation, a.Base, a.Head, a.Kind, string(evidence), string(details), hash)
		if e != nil {
			return e
		}
		if a.Kind == "candidate" {
			if a.Input == nil {
				return EngineerRejected("candidate submission requires an immutable review input")
			}
			if a.Input.Get("head_sha") != a.Head {
				return EngineerRejected("immutable review input is not bound to the submitted HEAD")
			}
			for i, label := range []string{"selection step", "selection", "review execution"} {
				if _, e := pyuuid.Parse(a.IDs[i+1]); e != nil {
					return EngineerRejected(label + " identity must be a UUID")
				}
			}
			inputHash, e := CommandHash(a.Input)
			if e != nil {
				return e
			}
			input := pyjson.O("candidate_submission_id", a.IDs[0], "assignment_step_id", step, "run_generation", generation, "base_sha", a.Base, "head_sha", a.Head, "review_execution_id", a.IDs[3], "review_input_sha256", inputHash, "allowlisted_workflows", pyjson.O("noninteractive", pyjson.O("version", "v1", "configuration", pyjson.O())), "default_workflow", "noninteractive")
			if value, present := a.Input.Lookup("profile_options"); present {
				options, ok := value.(*pyjson.Object)
				if !ok || options.Get(reviewprotocol.Standard) == nil {
					return EngineerRejected("candidate has no standard review profile")
				}
				for _, f := range options.Fields {
					spec, e := reviewprotocol.ValidateSpecification(f.Value)
					if e != nil {
						return e
					}
					if f.Key != spec.Get("profile") {
						return EngineerRejected("candidate profile identity mismatch")
					}
				}
				assessment := reviewObject(a.Input.Get("profile_assessment"))
				if options.Get(pyjson.Str(assessment.Get("profile"))) == nil {
					return EngineerRejected("candidate default is not eligible")
				}
				profiles := []any{reviewprotocol.Standard}
				if options.Get(reviewprotocol.Lightweight) != nil {
					profiles = append(profiles, reviewprotocol.Lightweight)
				}
				input.Set("profile_options", profiles)
				input.Set("default_profile", reviewprotocol.Standard)
				input.Set("profile_reason", assessment.Get("reason"))
				input.Set("profile_context", a.Input.Get("profile_context"))
			}
			inputDigest, e := CommandHash(input)
			if e != nil {
				return e
			}
			selection, e := tx.insertFiniteStep(pyjson.Str(run.Get("run_id")), pyjson.Str(reviewObject(run.Get("metadata")).Get("orchestration_generation")), a.IDs[1], "review_selection", "candidate:"+a.IDs[0], input, inputDigest, time.Now().UTC().Add(900*time.Second), job.Get("source_review_execution_id"), step)
			if e != nil {
				return e
			}
			raw, e := reviewJSON(a.Input)
			if e != nil {
				return e
			}
			_, e = tx.tx.Exec(reviewContext, `INSERT INTO review_workflow_selections(selection_id,candidate_submission_id,agent_run_id,pm_step_execution_id,review_execution_id,dedupe_key,review_input,input_sha256) VALUES($1,$2,$3,$4,$5,$6,$7::jsonb,$8)`, a.IDs[2], a.IDs[0], run.Get("run_id"), selection.Get("step_execution_id"), a.IDs[3], "candidate:"+a.IDs[0], raw, inputHash)
			if e != nil {
				return e
			}
		} else {
			prefix := map[string]string{"blocked": "", "failure": "Engineer reported failure: ", "uncertainty": "Engineer writer outcome is uncertain: "}[a.Kind]
			_, e = tx.tx.Exec(reviewContext, "UPDATE agent_runs SET "+transitionAssignment("agent_runs.status", "'blocked'")+",block_reason=$1,locked_by=NULL,lease_until=NULL,metadata=metadata || jsonb_build_object('engineer_submission_id',$2::text) WHERE run_id=$3", prefix+pytext.Strip(pyjson.Str(a.Details.Get("summary"))), a.IDs[0], run.Get("run_id"))
			if e != nil {
				return e
			}
		}
		created = true
		return nil
	})
	return
}

// InsertFiniteStep snapshots PM settings in its single INSERT. 6b reuses the
// same implementation for triage and child kinds.
func (tx *ReviewTx) insertFiniteStep(runID, generation, id, kind, key string, input *pyjson.Object, hash string, deadline time.Time, source, parent any) (*pyjson.Object, error) {
	generation, err := pyuuid.Parse(generation)
	if err != nil {
		return nil, err
	}
	raw, err := reviewJSON(input)
	if err != nil {
		return nil, err
	}
	policy := RoleDefaults().Get("pm").([]any)
	_, err = tx.tx.Exec(reviewContext, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,source_review_execution_id,parent_step_execution_id,dedupe_key,input_sha256,input,state,deadline_at,engine,model,effort) SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,'queued',$10,COALESCE(s.engine,$11),COALESCE(s.model,$12),COALESCE(s.effort,$13) FROM (VALUES(1)) AS singleton(n) LEFT JOIN model_role_settings s ON s.role='pm' ON CONFLICT(agent_run_id,step_kind,dedupe_key) DO NOTHING`, id, runID, generation, kind, source, parent, key, hash, raw, deadline, policy[0], policy[1], policy[2])
	if err != nil {
		return nil, err
	}
	row, err := reviewOne(tx.tx, "SELECT * FROM pm_step_executions WHERE agent_run_id=$1 AND step_kind=$2 AND dedupe_key=$3", runID, kind, key)
	if err != nil {
		return nil, err
	}
	if row.Get("input_sha256") != hash {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "PM step identity already has different input")
	}
	if row.Get("run_generation") != generation {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "PM step belongs to a superseded run generation")
	}
	return row, nil
}
func (s *Store) blockEngineerRejection(repo string, issue int, step, generation, reason string) (blocked *pyjson.Object, err error) {
	step, e := pyuuid.Parse(step)
	if e != nil {
		return nil, nil
	}
	generation, e = pyuuid.Parse(generation)
	if e != nil {
		return nil, nil
	}
	err = s.finiteLocked(repo, issue, func(tx *ReviewTx, run *pyjson.Object) error {
		meta := reviewObject(run.Get("metadata"))
		assignment := reviewObject(meta.Get("engineer_assignment"))
		if !reviewMember(run.Get("status"), "engineering", "fixing") || meta.Get("orchestration_generation") != generation || assignment.Get("step_id") != step || assignment.Get("generation") != generation || !pyjson.Equal(assignment.Get("review_execution_id"), meta.Get("review_execution_id")) {
			return nil
		}
		job, e := latestEngineer(tx.tx, run.Get("run_id"), generation)
		if e != nil {
			return e
		}
		if job == nil || job.Get("step_execution_id") != step || job.Get("state") != "completed" || job.Get("effect_state") != "applied" || reviewObject(job.Get("result")).Get("action") != "handoff_engineer" {
			return nil
		}
		base, e := engineerBase(tx.tx, job)
		if e != nil {
			return e
		}
		if !pyjson.Equal(assignment.Get("base_sha"), base) {
			return nil
		}
		existing, e := reviewOne(tx.tx, "SELECT submission_id FROM engineer_submissions WHERE agent_run_id=$1 AND pm_step_execution_id=$2 AND run_generation=$3", run.Get("run_id"), step, generation)
		if e != nil {
			return e
		}
		if existing != nil {
			return nil
		}
		runes := []rune(reason)
		reason = string(runes[:min(len(runes), 2000)])
		blocked, e = reviewOne(tx.tx, "UPDATE agent_runs SET "+transitionAssignment("agent_runs.status", "'blocked'")+",block_reason=$1,locked_by=NULL,lease_until=NULL WHERE run_id=$2 RETURNING *", "Engineer report rejected: "+reason, run.Get("run_id"))
		return e
	})
	return
}

func (s *Store) EngineerStep(id string) (*PMStep, error) {
	return convertRow[PMStep](s.engineerStep(id))
}

func (s *Store) BlockEngineerRejection(repo string, issue int, step, generation, reason string) (*PMRun, error) {
	return convertRow[PMRun](s.blockEngineerRejection(repo, issue, step, generation, reason))
}

func (tx *ReviewTx) AnchorPrepared(runID, executionID string, anchor PreparedReviewInput) error {
	raw, err := json.Marshal(map[string]PreparedReviewInput{executionID: anchor})
	if err != nil {
		return err
	}
	_, err = tx.tx.Exec(reviewContext, `UPDATE agent_runs
	SET metadata=jsonb_set(metadata,'{prepared_review_inputs}',(CASE WHEN jsonb_typeof(metadata->'prepared_review_inputs') = 'object'
		THEN metadata->'prepared_review_inputs' ELSE '{}'::jsonb END) || $1::jsonb)
	WHERE run_id=$2`, string(raw), runID)
	return err
}

// EngineerReport carries opaque protocol documents as JSON across the store seam.
type EngineerReport struct {
	Repo                               string
	Issue                              int
	Step, Generation, Base, Head, Kind string
	Evidence, Details, Input           json.RawMessage
	IDs                                [4]string
	ActualHead                         func() (string, error)
}

func (r EngineerReport) submission() (engineerSubmission, error) {
	evidence, err := pyjson.DecodeWithOptions(r.Evidence, pyjson.DecodeOptions{Evidence: true, MaxIntegerDigits: 4300})
	if err != nil {
		return engineerSubmission{}, EngineerMalformed("verification evidence must be valid JSON")
	}
	details, err := protocolObject(r.Details)
	if err != nil {
		return engineerSubmission{}, err
	}
	var input *pyjson.Object
	if len(r.Input) != 0 {
		input, err = protocolObject(r.Input)
		if err != nil {
			return engineerSubmission{}, err
		}
	}
	return engineerSubmission{Repo: r.Repo, Issue: r.Issue, Step: r.Step, Generation: r.Generation, Base: r.Base, Head: r.Head, Kind: r.Kind,
		Evidence: evidence, Details: details, Input: input, IDs: r.IDs, ActualHead: r.ActualHead}, nil
}

func (r EngineerReport) ValidateArguments() error {
	a, err := r.submission()
	if err != nil {
		return err
	}
	return a.ValidateArguments()
}

func (s *Store) SubmitEngineer(report EngineerReport, replayOnly bool) (*EngineerAcknowledgment, bool, error) {
	a, err := report.submission()
	if err != nil {
		return nil, false, err
	}
	row, created, err := s.submitEngineer(a, replayOnly)
	result, err := convertRow[EngineerAcknowledgment](row, err)
	return result, created, err
}
