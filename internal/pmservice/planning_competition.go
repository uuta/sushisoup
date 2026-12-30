package pmservice

import (
	"errors"
	"fmt"
	"time"

	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func (w *worker) runPlanningCompetition(job *store.PMStep, wt string, deadline time.Time, input *pyjson.Object, challenger []string) (any, store.PlanningCandidates, error) {
	primary := job.Policy()
	contract := input.Copy()
	contract.Delete("challenger_policy")
	var candidates store.PlanningCandidates
	first, err := w.runModelCall(job, wt, deadline, pmprotocol.PlanningCandidate, pmprotocol.PlanningPrimary, contract, primary, "")
	if err != nil {
		return nil, candidates, err
	}
	second, err := w.runModelCall(job, wt, deadline, pmprotocol.PlanningCandidate, pmprotocol.PlanningChallenger, contract, challenger, "")
	if err != nil {
		return nil, candidates, err
	}
	candidates.Primary, candidates.Challenger = first, second
	synthesis := pyjson.O("issue_input", contract, "primary_candidate", first, "challenger_candidate", second)
	result, err := w.runModelCall(job, wt, deadline, pmprotocol.PlanningSynthesis, pmprotocol.PlanningSynthesis, synthesis, primary, "")
	refusal, ok := errors.AsType[*reviewprotocol.Error](err)
	if !ok || refusal.Uncertain || refusal.Code != string(reviewprotocol.CodeInvalidFinalResult) {
		return result, candidates, err
	}
	fmt.Fprintf(w.errout, "finite PM step %s planning synthesis attempt 1 rejected: %s\n", job.ID, refusal.Message)
	if w.stopping() || !time.Now().Before(deadline) {
		return nil, candidates, err
	}
	if err := w.db.PMCheckPlanningOwnership(job.ID, w.owner, job.Generation); err != nil {
		return nil, candidates, err
	}
	result, err = w.runModelCall(job, wt, deadline, pmprotocol.PlanningSynthesis, pmprotocol.PlanningSynthesis, synthesis, primary, refusal.Message)
	return result, candidates, err
}
