package store

import (
	"encoding/json"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"strconv"
	"strings"
	"time"
)

func (s *Store) PMAdvisoryLock() (bool, error) {
	var held bool
	err := s.conn.QueryRow(reviewContext, `SELECT pg_try_advisory_lock(hashtextextended($1,0)) AS held`, "pm-step-service:"+s.Identity.Runner+"@"+s.Identity.Machine).Scan(&held)
	return held, err
}

// PMRuns deliberately has no ORDER BY (app/pm_step_service.py:199).
func (s *Store) PMRuns() ([]*PMRun, error) {
	return reviewAllTyped[PMRun](reviewContext, s.conn, `SELECT repository_full_name,github_issue_number FROM agent_runs WHERE metadata->>'orchestration_mode'='finite_steps' AND runner_id=$1 AND machine_id=$2 AND status NOT IN ('done','cancelled')`, s.Identity.Runner, s.Identity.Machine)
}
func (s *Store) PMRunID(id string) (*PMRun, error) {
	return reviewTyped[PMRun](s.conn, `SELECT repository_full_name,github_issue_number,worktree_basename FROM agent_runs WHERE run_id=$1`, id)
}
func (s *Store) pmClaim(owner string) (*pyjson.Object, error) {
	return reviewOne(s.conn, pmClaim1SQL, s.Identity.Runner, s.Identity.Machine, owner)
}
func (s *Store) PMRecover() error {
	_, err := reviewAll(s.conn, pmRecoverInterrupted1SQL, s.Identity.Runner, s.Identity.Machine)
	return err
}
func (s *Store) PMExpire() error {
	_, err := reviewAll(s.conn, pmExpireQueued1SQL, s.Identity.Runner, s.Identity.Machine)
	return err
}
func (s *Store) pmEffects(repo string, issue int) ([]*pyjson.Object, error) {
	return reviewAll(s.conn, pmListEffects1SQL, repo, issue)
}
func (s *Store) pmFailures(repo string, issue int) ([]*pyjson.Object, error) {
	return reviewAll(s.conn, pmListUnhandledFailures1SQL, repo, issue)
}
func (s *Store) PMRecordProcess(id, owner, generation string, pid, pgid int) error {
	row, err := reviewOne(s.conn, pmRecordProcess1SQL, pid, pgid, id, owner, generation)
	if err == nil && row == nil {
		return &reviewprotocol.Error{Code: string(reviewprotocol.CodeExecutionOwnershipChanged), Uncertain: true}
	}
	return err
}

// PMCheckPlanningOwner fences later provider calls without changing the first PID.
func (s *Store) PMCheckPlanningOwner(id, owner, generation string) error {
	row, err := reviewOne(s.conn, `SELECT s.step_execution_id FROM pm_step_executions s
		JOIN agent_runs r ON r.run_id=s.agent_run_id
		WHERE s.step_execution_id=$1 AND s.owner_token=$2 AND s.run_generation=$3
			AND s.step_kind='planning' AND s.state='running' AND s.process_pid IS NOT NULL
			AND s.run_generation::text=r.metadata->>'orchestration_generation'
			AND r.runner_id=$4 AND r.machine_id=$5 AND r.status='claimed'`, id, owner, generation, s.Identity.Runner, s.Identity.Machine)
	if err == nil && row == nil {
		return &reviewprotocol.Error{Code: string(reviewprotocol.CodeExecutionOwnershipChanged), Uncertain: true}
	}
	return err
}

func (s *Store) pmComplete(id, owner, generation string, value any, competition ...PlanningCompetition) (*pyjson.Object, error) {
	job, err := s.engineerStep(id)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, &reviewprotocol.Error{Code: string(reviewprotocol.CodeExecutionNotFound), Uncertain: true}
	}
	kind := pyjson.Str(job.Get("step_kind"))
	input := reviewObject(job.Get("input"))
	var primary, challenger []string
	if kind == "planning" {
		primary = RecordedPolicy(job, "pm", "")
		challenger = pmprotocol.ChallengerPolicy(input, primary)
	}
	if (challenger != nil) != (len(competition) == 1) {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "planning competition completion requires its audit evidence")
	}
	validate := func() (*pyjson.Object, error) {
		if challenger != nil {
			return pmprotocol.ValidatePlanningSynthesis(value)
		}
		return pmprotocol.Validate(kind, value, input)
	}
	result, err := validate()
	if err != nil {
		return nil, err
	}
	raw, err := reviewJSON(result)
	if err != nil {
		return nil, err
	}
	hash, err := CommandHash(result)
	if err != nil {
		return nil, err
	}
	if challenger == nil {
		return reviewOne(s.conn, pmComplete1SQL, raw, hash, id, owner, generation)
	}
	record := competition[0]
	var completed *pyjson.Object
	err = s.pmTransaction(func(tx *ReviewTx) error {
		var err error
		completed, err = reviewOne(tx.tx, pmComplete1SQL, raw, hash, id, owner, generation)
		if err != nil || completed == nil {
			return err
		}
		attempt := 1
		if strings.HasSuffix(pyjson.Str(completed.Get("dedupe_key")), ":retry") {
			attempt = 2
		}
		var usageCount int
		err = tx.tx.QueryRow(reviewContext, `SELECT count(*) FROM model_call_usage
			WHERE source='pm' AND source_execution_id=$1 AND run_generation=$2 AND attempt=$3
				AND outcome='completed' AND call_name IN ('planning_primary','planning_challenger','planning_synthesis')`,
			id, generation, attempt).Scan(&usageCount)
		if err != nil {
			return err
		}
		if usageCount != 3 {
			return &reviewprotocol.Error{Code: string(reviewprotocol.CodePlanningUsageMissing)}
		}
		return appendRunEvent(reviewContext, tx.tx, pyjson.Str(completed.Get("agent_run_id")),
			RunEventPlanningCompetition, runEventKinds[RunEventPlanningCompetition], generation,
			pyjson.O("step_id", id, "primary_policy", primary, "challenger_policy", challenger,
				"primary_summary", record.PrimarySummary, "challenger_summary", record.ChallengerSummary,
				"primary_touched_paths", record.PrimaryTouchedPaths, "challenger_touched_paths", record.ChallengerTouchedPaths,
				"final_action", result.Get("action")))
	})
	return completed, err
}
func (s *Store) PMFail(id, owner, generation, code string, uncertain bool) error {
	state := "failed"
	if uncertain {
		state = "uncertain"
	}
	_, err := reviewOne(s.conn, pmFail1SQL, state, code, id, owner, generation)
	return err
}

// pmTransaction preserves each operation's own statement and lock order.
func (s *Store) pmTransaction(fn func(*ReviewTx) error) error {
	tx, err := s.conn.Begin(reviewContext)
	if err != nil {
		return err
	}
	defer tx.Rollback(reviewContext)
	if err = fn(&ReviewTx{tx}); err != nil {
		return err
	}
	return tx.Commit(reviewContext)
}
func (s *Store) pmBeginEffect(id string) (row *pyjson.Object, err error) {
	err = s.pmTransaction(func(tx *ReviewTx) error {
		current, e := reviewOne(tx.tx, pmBeginEffect1SQL, id)
		if e != nil || current == nil {
			return e
		}
		allowed := map[string][]string{"planning": {"claimed"}, "review_selection": {"engineering", "fixing"}, "triage": {"fixing", "reviewing", "blocked"}, "fix_handoff": {"fixing"}, "pr_preparation": {"reviewing"}}
		meta := reviewObject(current.Get("run_metadata"))
		validStatus := false
		for _, status := range allowed[pyjson.Str(current.Get("step_kind"))] {
			if current.Get("run_status") == status {
				validStatus = true
			}
		}
		if current.Get("state") != "completed" || current.Get("effect_state") != "pending" || meta.Get("orchestration_mode") != "finite_steps" || current.Get("run_generation") != meta.Get("orchestration_generation") || current.Get("runner_id") != s.Identity.Runner || current.Get("machine_id") != s.Identity.Machine || !validStatus {
			return nil
		}
		row, e = reviewOne(tx.tx, pmBeginEffect2SQL, id)
		if e != nil || row == nil || row.Get("step_kind") != "pr_preparation" || reviewObject(row.Get("input")).Get("review_status") != "residual" {
			return e
		}
		return appendRunEvent(reviewContext, tx.tx, pyjson.Str(row.Get("agent_run_id")), RunEventResidualPRStarted,
			runEventKinds[RunEventResidualPRStarted], pyjson.Str(row.Get("run_generation")),
			pyjson.O("step_id", id, "review_execution_id", row.Get("source_review_execution_id")))
	})
	return
}
func (s *Store) PMDefer(id, generation string) error {
	_, err := reviewOne(s.conn, pmDeferEngineerEffect1SQL, id, generation, s.Identity.Runner, s.Identity.Machine)
	return err
}
func (s *Store) PMRecordEffectProcess(id string, pid, pgid int, deadline time.Time) error {
	row, err := reviewOne(s.conn, pmRecordEffectProcess1SQL, pid, pgid, deadline, id)
	if err == nil && row == nil {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "PR effect ownership changed before process start")
	}
	return err
}
func (s *Store) PMCompleteEffectProcess(id string) error {
	_, err := reviewOne(s.conn, pmCompleteEffectProcess1SQL, id)
	return err
}
func (s *Store) pmBlock(id, reason, code string, uncertain bool, delivery *pyjson.Object) (blocked bool, err error) {
	err = s.pmTransaction(func(tx *ReviewTx) error {
		row, e := reviewOne(tx.tx, pmBlockEffectIfCurrent1SQL, id)
		if e != nil || row == nil {
			return e
		}
		meta := reviewObject(row.Get("run_metadata"))
		expected := map[string]string{"planning": "claimed", "fix_handoff": "fixing", "pr_preparation": "reviewing"}[pyjson.Str(row.Get("step_kind"))]
		if !uncertain && (expected == "" || row.Get("state") != "completed" || row.Get("effect_state") != "applying" || row.Get("effect_process_pid") != nil || row.Get("run_generation") != meta.Get("orchestration_generation") || row.Get("runner_id") != s.Identity.Runner || row.Get("machine_id") != s.Identity.Machine || row.Get("run_status") != expected) {
			return nil
		}
		effectState := "applied"
		if uncertain {
			effectState = "uncertain"
		}
		if _, e = tx.tx.Exec(reviewContext, pmBlockEffectIfCurrent2SQL, effectState, code, effectState, id); e != nil {
			return e
		}
		// Python updates the step even when the run generation has changed.
		if row.Get("run_generation") != meta.Get("orchestration_generation") {
			return nil
		}
		patch := pyjson.O()
		if delivery != nil {
			patch.Set("engineer_delivery", delivery)
		}
		raw, e := pyjson.EncodeEvidence(patch, pyjson.Unicode)
		if e != nil {
			return e
		}
		tag, e := tx.tx.Exec(reviewContext, pmBlockEffectIfCurrent3SQL, reason, string(raw), row.Get("run_id"), row.Get("run_generation"))
		blocked = tag.RowsAffected() == 1
		return e
	})
	return
}
func (s *Store) PMFinishHuman(id, reason string) error {
	return s.pmTransaction(func(tx *ReviewTx) error {
		row, e := reviewOne(tx.tx, pmFinishHumanEffect1SQL, id)
		if e != nil {
			return e
		}
		if row == nil {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "human-attention authorization changed")
		}
		tag, e := tx.tx.Exec(reviewContext, pmFinishHumanEffect2SQL, reason, row.Get("run_id"))
		if e == nil && tag.RowsAffected() != 1 {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "run lifecycle changed before human escalation")
		}
		return e
	})
}
func (s *Store) PMFinishPR(id string, number int) error {
	return s.pmTransaction(func(tx *ReviewTx) error {
		row, e := reviewOne(tx.tx, pmFinishPrEffect1SQL, id, strconv.Itoa(number))
		if e != nil {
			return e
		}
		if row == nil {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review PR authorization changed")
		}
		tag, e := tx.tx.Exec(reviewContext, pmFinishPrEffect2SQL, number, row.Get("execution_id"), number, row.Get("run_id"))
		if e == nil && tag.RowsAffected() != 1 {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review PR authorization changed")
		}
		return e
	})
}
func (s *Store) PMFinishEngineer(id, generation, blocker string) (applied bool, err error) {
	err = s.pmTransaction(func(tx *ReviewTx) error {
		current, e := reviewOne(tx.tx, pmFinishEngineerEffect1SQL, id, generation, generation, s.Identity.Runner, s.Identity.Machine)
		if e != nil || current == nil {
			return e
		}
		if blocker != "" && current.Get("status") != map[string]string{"planning": "claimed", "fix_handoff": "fixing"}[pyjson.Str(current.Get("step_kind"))] {
			return nil
		}
		row, e := reviewOne(tx.tx, pmFinishEngineerEffect2SQL, id)
		if e != nil || row == nil {
			return e
		}
		if row.Get("step_kind") == "planning" {
			tag, e := tx.tx.Exec(reviewContext, pmFinishEngineerEffect3SQL, row.Get("run_id"))
			if e != nil {
				return e
			}
			if tag.RowsAffected() != 1 {
				return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "planning lifecycle changed before completion")
			}
		}
		applied = true
		base, e := engineerBase(tx.tx, row)
		if e != nil {
			return e
		}
		if _, e = tx.tx.Exec(reviewContext, pmFinishEngineerEffect4SQL, id, base, base, row.Get("run_id")); e != nil {
			return e
		}
		if blocker != "" {
			_, e = tx.tx.Exec(reviewContext, pmFinishEngineerEffect5SQL, blocker, row.Get("run_id"))
		}
		return e
	})
	return applied, err
}

// PMRetryBeforeStart handles a failure without replaying any recorded process.
// A changed fence is handled without writes, so callers must not fall through to PMBlock.
func (s *Store) PMRetryBeforeStart(id string) (handled bool, err error) {
	err = s.pmTransaction(func(tx *ReviewTx) error {
		row, e := reviewOne(tx.tx, pmBlockEffectIfCurrent1SQL, id)
		if e != nil {
			return e
		}
		handled = true
		if row == nil || row.Get("run_generation") != reviewObject(row.Get("run_metadata")).Get("orchestration_generation") || row.Get("runner_id") != s.Identity.Runner || row.Get("machine_id") != s.Identity.Machine || reviewMember(row.Get("run_status"), "done", "cancelled") || row.Get("effect_state") != "pending" {
			return nil
		}
		handled = false
		if row.Get("state") != "failed" || row.Get("process_pid") != nil || !reviewMember(row.Get("step_kind"), "planning", "triage", "fix_handoff", "pr_preparation") || !reviewMember(row.Get("error_code"), string(reviewprotocol.CodeQueueDeadlineExceeded), string(reviewprotocol.CodeServiceShutdownBeforeStart), string(reviewprotocol.CodeDeadlineExceededBeforeStart)) || strings.HasSuffix(pyjson.Str(row.Get("dedupe_key")), ":retry") {
			return nil
		}
		retry, e := UUID()
		if e != nil {
			return e
		}
		// Copy nullable policy columns directly; InsertFiniteStep resolves live overrides.
		_, e = tx.tx.Exec(reviewContext, `INSERT INTO pm_step_executions
   (step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input,input_sha256,source_review_execution_id,parent_step_execution_id,engine,model,effort,state,deadline_at)
   SELECT $1::uuid,agent_run_id,run_generation,step_kind,dedupe_key||':retry',input,input_sha256,source_review_execution_id,parent_step_execution_id,engine,model,effort,'queued',now()+interval '900 seconds'
   FROM pm_step_executions WHERE step_execution_id=$2 ON CONFLICT DO NOTHING`, retry, id)
		if e != nil {
			return e
		}
		tag, e := tx.tx.Exec(reviewContext, `UPDATE pm_step_executions SET effect_state='applied',effect_applied_at=now() WHERE step_execution_id=$1 AND effect_state='pending'`, id)
		if e != nil {
			return e
		}
		if tag.RowsAffected() != 1 {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "PM retry failure retirement changed")
		}
		handled = true
		return nil
	})
	return
}

func (s *Store) PMClaim(owner string) (*PMStep, error) {
	return convertRow[PMStep](s.pmClaim(owner))
}

func (s *Store) PMEffects(repo string, issue int) ([]*PMStep, error) {
	return convertRows[PMStep](s.pmEffects(repo, issue))
}

func (s *Store) PMFailures(repo string, issue int) ([]*PMStep, error) {
	return convertRows[PMStep](s.pmFailures(repo, issue))
}

func (s *Store) PMComplete(id, owner, generation string, raw json.RawMessage) (*PMStep, error) {
	value, err := pyjson.Decode(raw)
	if err != nil {
		return nil, err
	}
	return convertRow[PMStep](s.pmComplete(id, owner, generation, value))
}

type PlanningCompetition struct {
	PrimarySummary, ChallengerSummary           string
	PrimaryTouchedPaths, ChallengerTouchedPaths []any
}

func (s *Store) PMCompletePlanning(id, owner, generation string, raw json.RawMessage, competition PlanningCompetition) (*PMStep, error) {
	value, err := pyjson.Decode(raw)
	if err != nil {
		return nil, err
	}
	return convertRow[PMStep](s.pmComplete(id, owner, generation, value, competition))
}

func (s *Store) PMBeginEffect(id string) (*PMStep, error) {
	return convertRow[PMStep](s.pmBeginEffect(id))
}

func (s *Store) PMBlock(id, reason, code string, uncertain bool, receipt *DeliveryReceipt) (bool, error) {
	delivery, err := deliveryObject(receipt)
	if err != nil {
		return false, err
	}
	return s.pmBlock(id, reason, code, uncertain, delivery)
}
