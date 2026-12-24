package pmservice

import (
	"time"

	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func (w *worker) runPlanningCompetition(job *store.PMStep, wt string, input *pyjson.Object, challenger []string, deadline time.Time) error {
	input.Delete("challenger_policy")
	primary := job.Policy()
	checkOwner := func() error { return w.db.PMCheckPlanningOwner(job.ID, w.owner, job.Generation) }
	started := false
	onStarted := func(pid, pgid int) error {
		if started {
			return checkOwner()
		}
		started = true
		return w.db.PMRecordProcess(job.ID, w.owner, job.Generation, pid, pgid)
	}
	// Run sequentially with the same issue input. Candidate output stays in
	// runner memory and is introduced only after both candidates validate.
	plan, err := w.modelCall(job, wt, deadline, "planning_candidate", "planning_primary", primary, input, pmprotocol.ValidatePlanningCandidate, onStarted)
	if err != nil {
		return err
	}
	if err := checkOwner(); err != nil {
		return err
	}
	challenge, err := w.modelCall(job, wt, deadline, "planning_candidate", "planning_challenger", challenger, input, pmprotocol.ValidatePlanningCandidate, onStarted)
	if err != nil {
		return err
	}
	if err := checkOwner(); err != nil {
		return err
	}
	input.Set("primary_candidate", plan)
	input.Set("challenger_candidate", challenge)
	value, err := w.modelCall(job, wt, deadline, "planning_synthesis", "planning_synthesis", primary, input,
		func(value any) error { _, err := pmprotocol.ValidatePlanningSynthesis(value); return err }, onStarted)
	if err != nil {
		return err
	}
	raw, err := pyjson.Encode(value, pyjson.Unicode)
	if err != nil {
		return err
	}
	paths := func(value any) []any {
		items, _ := object(value).Get("touched_paths").([]any)
		return items
	}
	completed, err := w.db.PMCompletePlanning(job.ID, w.owner, job.Generation, raw, store.PlanningCompetition{
		PrimarySummary: text(object(plan), "summary"), ChallengerSummary: text(object(challenge), "summary"),
		PrimaryTouchedPaths: paths(plan), ChallengerTouchedPaths: paths(challenge),
	})
	if err != nil {
		return err
	}
	return requirePMCompletion(completed)
}
