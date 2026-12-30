package store

import (
	"encoding/json"
	"strings"

	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/redact"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

type PlanningCandidates struct {
	Primary, Challenger any
}

const planningOwnershipSQL = `SELECT r.run_id FROM agent_runs r
	JOIN pm_step_executions s ON s.agent_run_id=r.run_id
	WHERE s.step_execution_id=$1 AND s.owner_token=$2 AND s.run_generation=$3
	  AND s.step_kind='planning' AND s.state='running' AND s.process_pid IS NOT NULL
	  AND r.status='claimed' AND r.metadata->>'orchestration_generation'=s.run_generation::text
	  AND r.runner_id=$4 AND r.machine_id=$5`

func (s *Store) checkPlanningOwnership(db reviewDB, id, owner, generation, lock string) (*pyjson.Object, error) {
	row, err := reviewOne(db, planningOwnershipSQL+lock, id, owner, generation, s.Identity.Runner, s.Identity.Machine)
	if err == nil && row == nil {
		err = &reviewprotocol.Error{Code: string(reviewprotocol.CodeExecutionOwnershipChanged), Uncertain: true}
	}
	return row, err
}

// PMCheckPlanningOwnership fences later prompts without replacing the first
// subprocess identity used by the pre-start retry and recovery paths.
func (s *Store) PMCheckPlanningOwnership(id, owner, generation string) error {
	_, err := s.checkPlanningOwnership(s.conn, id, owner, generation, "")
	return err
}

func (s *Store) PMCompletePlanning(id, owner, generation string, raw json.RawMessage, candidates PlanningCandidates) (*PMStep, error) {
	value, err := pyjson.Decode(raw)
	if err != nil {
		return nil, err
	}
	return convertRow[PMStep](s.completePM(id, owner, generation, value, &candidates))
}

func (s *Store) completePlanningCompetition(id, owner, generation string, raw any, hash string, primary, challenger []string, result *pyjson.Object, candidates PlanningCandidates) (completed *pyjson.Object, err error) {
	first, err := pmprotocol.Validate(pmprotocol.PlanningCandidate, candidates.Primary, nil)
	if err != nil {
		return nil, err
	}
	second, err := pmprotocol.Validate(pmprotocol.PlanningCandidate, candidates.Challenger, nil)
	if err != nil {
		return nil, err
	}
	paths := func(candidate *pyjson.Object) []any {
		paths := candidate.Get("touched_paths").([]any)
		out := make([]any, len(paths))
		for i, path := range paths {
			out[i] = redact.Credentials(path.(string))
		}
		return out
	}
	event := pyjson.O(
		"step_id", id, "primary_policy", primary, "challenger_policy", challenger,
		"primary_summary", redact.Credentials(pmprotocol.Text(first, "summary")),
		"challenger_summary", redact.Credentials(pmprotocol.Text(second, "summary")),
		"primary_touched_paths", paths(first), "challenger_touched_paths", paths(second),
		"final_action", result.Get("action"),
	)
	err = s.pmTransaction(func(tx *ReviewTx) error {
		run, err := s.checkPlanningOwnership(tx.tx, id, owner, generation, " FOR UPDATE OF r")
		if err != nil {
			return err
		}
		job, err := reviewOne(tx.tx, pmComplete1SQL, raw, hash, id, owner, generation)
		if err != nil || job == nil {
			return err
		}
		attempt := 1
		if strings.HasSuffix(pyjson.Str(job.Get("dedupe_key")), ":retry") {
			attempt = 2
		}
		var hasUsage bool
		err = tx.tx.QueryRow(reviewContext, `SELECT
			count(*) FILTER (WHERE call_name=ANY($4) AND attempt=$3 AND outcome='completed') = 2
			AND (
				count(*) FILTER (WHERE call_name=$5 AND attempt=1 AND outcome='completed') = 1
				OR (
					count(*) FILTER (WHERE call_name=$5 AND attempt=1 AND outcome='failed') = 1
					AND count(*) FILTER (WHERE call_name=$5 AND attempt=2 AND outcome='completed') = 1
				)
			)
			FROM model_call_usage
			WHERE source='pm' AND source_execution_id=$1 AND run_generation=$2`, id, generation, attempt,
			[]string{pmprotocol.PlanningPrimary, pmprotocol.PlanningChallenger}, pmprotocol.PlanningSynthesis).Scan(&hasUsage)
		if err != nil {
			return err
		}
		if !hasUsage {
			return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "planning competition requires completed candidate and synthesis usage records, including the failed first synthesis when corrected")
		}
		if err := appendRunEvent(reviewContext, tx.tx, pyjson.Str(run.Get("run_id")), RunEventPlanningCompetition, runEventKinds[RunEventPlanningCompetition], generation, event); err != nil {
			return err
		}
		completed = job
		return nil
	})
	return completed, err
}
