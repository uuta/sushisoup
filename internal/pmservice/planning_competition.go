package pmservice

import (
	"time"

	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func (w *worker) runPlanningCompetition(job *store.PMStep, wt string, deadline time.Time, input *pyjson.Object, challenger []string) (any, store.PlanningCandidates, error) {
	primary := job.Policy()
	contract := input.Copy()
	contract.Delete("challenger_policy")
	var candidates store.PlanningCandidates
	first, err := w.runModelCall(job, wt, deadline, pmprotocol.PlanningCandidate, pmprotocol.PlanningPrimary, contract, primary)
	if err != nil {
		return nil, candidates, err
	}
	second, err := w.runModelCall(job, wt, deadline, pmprotocol.PlanningCandidate, pmprotocol.PlanningChallenger, contract, challenger)
	if err != nil {
		return nil, candidates, err
	}
	candidates.Primary, candidates.Challenger = first, second
	synthesis := pyjson.O("issue_input", contract, "primary_candidate", first, "challenger_candidate", second)
	result, err := w.runModelCall(job, wt, deadline, pmprotocol.PlanningSynthesis, pmprotocol.PlanningSynthesis, synthesis, primary)
	return result, candidates, err
}
