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
	return reviewOneRaw(s.conn, pmClaim1SQL, s.Identity.Runner, s.Identity.Machine, owner)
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
func (s *Store) pmComplete(id, owner, generation string, value any) (*pyjson.Object, error) {
	return s.completePM(id, owner, generation, value, nil)
}

func (s *Store) completePM(id, owner, generation string, value any, candidates *PlanningCandidates) (*pyjson.Object, error) {
	job, err := s.engineerStep(id)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, &reviewprotocol.Error{Code: string(reviewprotocol.CodeExecutionNotFound), Uncertain: true}
	}
	kind := pyjson.Str(job.Get("step_kind"))
	input := reviewObject(job.Get("input"))
	var primary []string
	challenger := pmprotocol.ChallengerPolicy(kind, input, func() []string {
		primary = RecordedPolicy(job, "pm", "")
		return primary
	})
	if challenger != nil {
		kind = pmprotocol.PlanningSynthesis
	}
	result, err := pmprotocol.Validate(kind, value, input)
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
	if challenger == nil && candidates == nil {
		return reviewOne(s.conn, pmComplete1SQL, raw, hash, id, owner, generation)
	}
	if challenger == nil || candidates == nil {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "planning competition completion requires candidates and a distinct policy")
	}
	return s.completePlanningCompetition(id, owner, generation, raw, hash, primary, challenger, result, *candidates)
}
func (s *Store) PMFail(id, owner, generation, code string, uncertain bool) error {
	state := "failed"
	if uncertain {
		state = "uncertain"
	}
	_, err := reviewOne(s.conn, pmFail1SQL, state, code, id, owner, generation, nil)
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

// PMRetryBeforeStart retries pre-start failures and handles rejected PR descriptions.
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
		if rejectedPRDescription(row) {
			handled = true
			return retryPRDescription(tx.tx, row)
		}
		if row.Get("state") != "failed" || row.Get("process_pid") != nil || !reviewMember(row.Get("step_kind"), "planning", "triage", "fix_handoff", "pr_preparation") || !reviewMember(row.Get("error_code"), string(reviewprotocol.CodeQueueDeadlineExceeded), string(reviewprotocol.CodeServiceShutdownBeforeStart), string(reviewprotocol.CodeDeadlineExceededBeforeStart)) || strings.HasSuffix(pyjson.Str(row.Get("dedupe_key")), ":retry") {
			return nil
		}
		if _, e = copyPMStep(tx.tx, id, pyjson.Str(row.Get("dedupe_key"))+":retry"); e != nil {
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

// copyPMStep preserves nullable policy columns without resolving live overrides.
func copyPMStep(db reviewDB, id, key string) (string, error) {
	retry, err := UUID()
	if err != nil {
		return "", err
	}
	_, err = db.Exec(reviewContext, `INSERT INTO pm_step_executions
   (step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input,input_sha256,source_review_execution_id,parent_step_execution_id,engine,model,effort,state,deadline_at)
   SELECT $1::uuid,agent_run_id,run_generation,step_kind,$3,input,input_sha256,source_review_execution_id,parent_step_execution_id,engine,model,effort,'queued',now()+interval '900 seconds'
   FROM pm_step_executions WHERE step_execution_id=$2 ON CONFLICT DO NOTHING`, retry, id, key)
	return retry, err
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
