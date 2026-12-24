package pmservice

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func TestPlanningCompetition(t *testing.T) {
	for _, action := range []string{"handoff_engineer", "human_attention", "invalid_proof"} {
		t.Run(action, func(t *testing.T) {
			w, job, db, model := executeFixture(t, "planning")
			object(job.Get("input")).Set("challenger_policy", []any{"claude", "claude-opus-5-5", "high"})
			job.Set("deadline_at", w.d.Now().Add(time.Minute).Format(time.RFC3339Nano))
			candidate := func(summary, path string) *pyjson.Object {
				return pyjson.O("action", "handoff_engineer", "summary", summary, "minimal_approach", "Validate at the entry point",
					"touched_paths", []any{path}, "unrequested_scope_to_avoid", []any{},
					"proof_matrix", []any{pyjson.O("surface", "handler", "required_behavioral_proof", "Missing input returns 400", "regression_anchor", "Valid input returns 200")},
					"human_attention_reason", nil)
			}
			primary := candidate("primary plan sentinel", "handler.go")
			challenger := candidate("challenger plan sentinel", "input.go")
			challenger.Set("action", "human_attention")
			challenger.Set("human_attention_reason", "Owner must choose anonymous access")
			result := executeResult("handoff_engineer")
			switch action {
			case "human_attention":
				result.Set("action", action)
				result.Set("human_attention_reason", "Owner must choose anonymous access")
			case "invalid_proof":
				result.Set("instructions", "Proof Matrix:\n- behavioral_test | handler | Confirm the route declaration exists in handler.go | route declaration is present | existing routes")
			case "handoff_engineer":
				result.Set("instructions", "Proof Matrix:\n- behavioral_test | handler | test TestMissingInput | returns 400 | TestValidInput")
			}

			var deadline time.Time
			started := db.EXPECT().PMRecordProcess(passID, "owner", "generation", 100, 100).Return(nil).Once()
			db.EXPECT().PMCheckPlanningOwner(passID, "owner", "generation").Return(nil).Times(4).NotBefore(started)
			for i, name := range []string{"planning_primary", "planning_challenger", "planning_synthesis"} {
				engine, selectedModel, effort := "codex", "gpt-6.1-sol", "low"
				value := primary
				if i == 1 {
					engine, selectedModel, effort, value = "claude", "claude-opus-5-5", "high", challenger
				}
				if i == 2 {
					value = result
				}
				model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
					require.True(t, o.PlanningCompetition)
					require.Equal(t, w.serviceCwd, o.Worktree)
					require.NotContains(t, o.Prompt, "challenger_policy")
					require.Equal(t, engine, o.Engine)
					require.Contains(t, o.Argv, selectedModel)
					if i == 0 {
						deadline = o.Deadline
					}
					require.Equal(t, deadline, o.Deadline)
					if i < 2 {
						require.NotContains(t, o.Prompt, "primary plan sentinel")
						require.NotContains(t, o.Prompt, "challenger plan sentinel")
						require.Contains(t, o.Prompt, "planning candidate")
					} else {
						require.Contains(t, o.Prompt, "primary plan sentinel")
						require.Contains(t, o.Prompt, "challenger plan sentinel")
						require.Contains(t, o.Prompt, "planning synthesis")
					}
					require.NoError(t, o.OnStarted(100+i, 100+i))
					o.OnUsage(reviewprocess.Usage{Output: 10})
					if err := o.Validate(value); err != nil {
						return nil, &reviewprotocol.Error{Code: string(reviewprotocol.CodeInvalidFinalResult)}
					}
					return value, nil
				}).Once()
				outcome := "completed"
				if name == "planning_synthesis" && action == "invalid_proof" {
					outcome = "failed"
				}
				db.EXPECT().RecordModelCallUsage(mock.MatchedBy(func(u store.ModelCallUsage) bool {
					return u.Source == "pm" && u.ExecutionID == passID && u.CallName == name && u.Attempt == 1 &&
						u.Engine == engine && u.Model == selectedModel && u.Effort == effort && u.Outcome == outcome && u.Usage.Output == 10
				})).Return(nil).Once().NotBefore(started)
			}
			if action == "invalid_proof" {
				db.EXPECT().PMFail(passID, "owner", "generation", string(reviewprotocol.CodeInvalidFinalResult), false).Return(nil).Once()
				var failure *reviewprotocol.Error
				require.True(t, errors.As(w.execute(fixtureRow[store.PMStep](t, job), w.serviceCwd), &failure))
				require.Equal(t, string(reviewprotocol.CodeInvalidFinalResult), failure.Code)
				return
			}
			db.EXPECT().PMCompletePlanning(passID, "owner", "generation", fixtureJSON(t, result), store.PlanningCompetition{
				PrimarySummary: "primary plan sentinel", ChallengerSummary: "challenger plan sentinel",
				PrimaryTouchedPaths: []any{"handler.go"}, ChallengerTouchedPaths: []any{"input.go"},
			}).Return(fixtureRow[store.PMStep](t, job), nil).Once()
			require.NoError(t, w.execute(fixtureRow[store.PMStep](t, job), w.serviceCwd))
		})
	}
}

func TestPlanningCompetitionStopsBeforeUnauthorizedOrUnaccountedCalls(t *testing.T) {
	for _, failure := range []reviewprotocol.Code{
		reviewprotocol.CodePlanningUsageMissing,
		reviewprotocol.CodePlanningUsageSaveFailed,
		reviewprotocol.CodeExecutionOwnershipChanged,
	} {
		t.Run(string(failure), func(t *testing.T) {
			w, job, db, model := executeFixture(t, "planning")
			object(job.Get("input")).Set("challenger_policy", []any{"claude", "claude-opus-5-5", "high"})
			started := db.EXPECT().PMRecordProcess(passID, "owner", "generation", 100, 100).Return(nil).Once()
			outcome := &reviewprotocol.Error{Code: string(failure), Uncertain: failure == reviewprotocol.CodeExecutionOwnershipChanged}
			candidate := pyjson.O("action", "human_attention", "summary", "Need a decision", "minimal_approach", "Check approval",
				"touched_paths", []any{}, "unrequested_scope_to_avoid", []any{}, "proof_matrix", []any{},
				"human_attention_reason", "Owner must decide whether to allow anonymous access")
			model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
				require.NoError(t, o.OnStarted(100, 100))
				require.NoError(t, o.Validate(candidate))
				if failure != reviewprotocol.CodePlanningUsageMissing {
					o.OnUsage(reviewprocess.Usage{Output: 10})
				}
				return candidate, nil
			}).Once()
			switch failure {
			case reviewprotocol.CodePlanningUsageSaveFailed:
				db.EXPECT().RecordModelCallUsage(mock.Anything).Return(errors.New("usage write refused")).Once().NotBefore(started)
			case reviewprotocol.CodeExecutionOwnershipChanged:
				saved := db.EXPECT().RecordModelCallUsage(mock.Anything).Return(nil).Once().NotBefore(started)
				db.EXPECT().PMCheckPlanningOwner(passID, "owner", "generation").Return(outcome).Once().NotBefore(saved)
			}
			db.EXPECT().PMFail(passID, "owner", "generation", outcome.Code, outcome.Uncertain).Return(nil).Once()
			var got *reviewprotocol.Error
			require.ErrorAs(t, w.execute(fixtureRow[store.PMStep](t, job), w.serviceCwd), &got)
			require.Equal(t, outcome.Code, got.Code)
		})
	}
}
