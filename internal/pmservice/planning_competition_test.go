package pmservice

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func TestPlanningCompetition(t *testing.T) {
	for _, scenario := range []string{"handoff", "attention", "source-only", "usage missing", "usage write failed", "ownership changed"} {
		t.Run(scenario, func(t *testing.T) {
			w, job, db, model := executeFixture(t, "planning")
			w.errout = io.Discard
			job.Set("deadline_at", w.d.Now().Add(time.Minute).Format(time.RFC3339Nano))
			job.Set("input", pyjson.O("issue_contract", "fixture issue", "challenger_policy", []any{"claude", "fixture-model", "high"}))
			candidate := func(summary string) *pyjson.Object {
				return pyjson.O("action", "handoff_engineer", "summary", summary, "minimal_approach", "Reuse the owner",
					"touched_paths", []any{"app.go"}, "unrequested_scope_to_avoid", []any{}, "proof_matrix", []any{}, "human_attention_reason", nil)
			}
			primary, challenger := candidate("unique primary plan"), candidate("unique challenger plan")
			synthesis := executeResult("handoff_engineer")
			proof := "http GET / => status is 200"
			if scenario == "source-only" {
				proof = "go test -run TestRoute => assert that the source code contains a route"
			}
			synthesis.Set("instructions", "Proof Matrix:\n```json\n"+
				`[{"surface":"HTTP API","required_behavioral_proof":"`+proof+`","regression_anchor":"Compare base vs worktree"}]`+"\n```")
			if scenario == "attention" {
				synthesis = executeResult("human_attention")
				synthesis.Set("human_attention_reason", "Owner must choose the API compatibility policy")
				challenger.Set("action", "human_attention")
				challenger.Set("human_attention_reason", synthesis.Get("human_attention_reason"))
			}
			db.EXPECT().PMRecordProcess(passID, "owner", "generation", 111, 112).Return(nil).Once()
			var ownershipErr error
			if scenario == "ownership changed" {
				ownershipErr = &reviewprotocol.Error{Code: string(reviewprotocol.CodeExecutionOwnershipChanged), Uncertain: true}
			}
			var deadline time.Time
			calls := []struct {
				name, engine, model, effort string
				result                      *pyjson.Object
			}{
				{pmprotocol.PlanningPrimary, "codex", store.DefaultPMModel, store.DefaultPMEffort, primary},
				{pmprotocol.PlanningChallenger, "claude", "fixture-model", "high", challenger},
				{pmprotocol.PlanningSynthesis, "codex", store.DefaultPMModel, store.DefaultPMEffort, synthesis},
			}
			var previous *mock.Call
			for i, call := range calls {
				if i > 0 {
					db.EXPECT().PMCheckPlanningOwnership(passID, "owner", "generation").Return(ownershipErr).Once()
				}
				callMock := model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
					require.True(t, o.PlanningCompetition)
					require.Equal(t, w.serviceCwd, o.Worktree)
					require.Equal(t, call.engine, o.Engine)
					require.NotContains(t, o.Prompt, "challenger_policy")
					if i == 0 {
						deadline = o.Deadline
					}
					require.Equal(t, deadline, o.Deadline)
					if err := o.OnStarted(111+i, 112+i); err != nil {
						return nil, err
					}
					require.Contains(t, o.Prompt, "fixture issue")
					for _, summary := range []string{"unique primary plan", "unique challenger plan"} {
						require.Equal(t, i == 2, strings.Contains(o.Prompt, summary))
					}
					if i < 2 || scenario != "usage missing" {
						o.OnUsage(reviewprocess.Usage{InputFresh: 17})
					}
					if err := o.Validate(call.result); err != nil {
						return nil, err
					}
					return call.result, nil
				}).Once()
				if previous != nil {
					callMock.NotBefore(previous)
				}
				if scenario == "ownership changed" && i == 1 {
					break
				}
				previous = callMock
				if i == 2 && scenario == "usage missing" {
					break
				}
				wantOutcome := "completed"
				var usageErr error
				if i == 2 {
					switch scenario {
					case "source-only":
						wantOutcome = "failed"
					case "usage write failed":
						usageErr = errors.New("usage insert failed")
					}
				}
				previous = db.EXPECT().RecordModelCallUsage(mock.MatchedBy(func(u store.ModelCallUsage) bool {
					return u.Source == "pm" && u.ExecutionID == passID && u.Attempt == 1 &&
						u.CallName == call.name && u.Engine == call.engine && u.Model == call.model && u.Effort == call.effort &&
						u.InputFresh == 17 && u.Outcome == wantOutcome
				})).Return(usageErr).Once().NotBefore(previous)
			}
			step := fixtureRow[store.PMStep](t, job)
			switch scenario {
			case "handoff", "attention":
				db.EXPECT().PMCompletePlanning(passID, "owner", "generation", fixtureJSON(t, synthesis),
					store.PlanningCandidates{Primary: primary, Challenger: challenger}).Return(step, nil).Once().NotBefore(previous)
				require.NoError(t, w.execute(step, w.serviceCwd))
			default:
				db.EXPECT().PMFail(passID, "owner", "generation", mock.Anything, scenario == "ownership changed").Return(nil).Once()
				require.Error(t, w.execute(step, w.serviceCwd))
			}
		})
	}
}

func TestPlanningCompetitionRequiresDistinctValidSnapshot(t *testing.T) {
	for _, policy := range []any{nil, []any{"codex", store.DefaultPMModel, "high"}, []any{"unknown", "model", "high"}, []any{"claude", "model", 1}} {
		w, job, db, model := executeFixture(t, "planning")
		job.Set("input", pyjson.O("challenger_policy", policy))
		result := executeResult("handoff_engineer")
		step := fixtureRow[store.PMStep](t, job)
		db.EXPECT().PMComplete(passID, "owner", "generation", fixtureJSON(t, result)).Return(step, nil).Once()
		model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
			require.False(t, o.PlanningCompetition)
			require.Contains(t, o.Prompt, "STEP KIND: planning\n")
			return result, o.Validate(result)
		}).Once()
		require.NoError(t, w.execute(step, w.serviceCwd))
	}
}
