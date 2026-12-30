package pmservice

import (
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
	candidateAttempt := modelCallAttempt(job)
	first, err := w.runModelCall(job, wt, deadline, pmprotocol.PlanningCandidate, pmprotocol.PlanningPrimary, contract, primary, candidateAttempt, "")
	if err != nil {
		return nil, candidates, err
	}
	second, err := w.runModelCall(job, wt, deadline, pmprotocol.PlanningCandidate, pmprotocol.PlanningChallenger, contract, challenger, candidateAttempt, "")
	if err != nil {
		return nil, candidates, err
	}
	candidates.Primary, candidates.Challenger = first, second
	synthesis := pyjson.O("issue_input", contract, "primary_candidate", first, "challenger_candidate", second)
	reason := ""
	for attempt := 1; ; attempt++ {
		result, err := w.runModelCall(job, wt, deadline, pmprotocol.PlanningSynthesis, pmprotocol.PlanningSynthesis, synthesis, primary, attempt, reason)
		if reviewprotocol.IsUncertain(err) || errorCode(err) != string(reviewprotocol.CodeInvalidFinalResult) {
			return result, candidates, err
		}
		reason = err.Error()
		fmt.Fprintf(w.errout, "finite PM step %s planning synthesis attempt %d rejected: %s\n", job.ID, attempt, reason)
		if attempt == 2 || !time.Now().Before(deadline) {
			return nil, candidates, err
		}
	}
}
