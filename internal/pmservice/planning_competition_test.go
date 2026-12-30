package pmservice

import (
	"bytes"
	"errors"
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
	for _, scenario := range []string{
		"handoff", "attention", "usage missing", "usage write failed", "ownership changed",
		"proof corrected", "JSON corrected", "refused twice", "provider failure", "uncertain end", "timeout", "ownership lost before correction", "deadline exhausted before correction",
	} {
		t.Run(scenario, func(t *testing.T) {
			w, job, db, model := executeFixture(t, "planning")
			var log bytes.Buffer
			w.errout = &log
			remaining := time.Minute
			if scenario == "deadline exhausted before correction" {
				remaining = time.Nanosecond
			}
			job.Set("deadline_at", w.d.Now().Add(remaining).Format(time.RFC3339Nano))
			candidateAttempt := 1
			if scenario == "JSON corrected" {
				job.Set("dedupe_key", "step:fixture:retry")
				candidateAttempt = 2
			}
			job.Set("input", pyjson.O("issue_contract", "fixture issue", "challenger_policy", []any{"claude", "fixture-model", "high"}))
			candidate := func(summary string) *pyjson.Object {
				return pyjson.O("action", "handoff_engineer", "summary", summary, "minimal_approach", "Reuse the owner",
					"touched_paths", []any{"app.go"}, "unrequested_scope_to_avoid", []any{}, "proof_matrix", []any{}, "human_attention_reason", nil)
			}
			primary, challenger := candidate("unique primary plan"), candidate("unique challenger plan")
			synthesis := executeResult("handoff_engineer")
			instructions := func(surface, proof string) string {
				raw := fixtureJSON(t, []any{pyjson.O("surface", surface, "required_behavioral_proof", proof, "regression_anchor", "Compare base vs worktree")})
				return "Proof Matrix:\n```json\n" + string(raw) + "\n```"
			}
			synthesis.Set("instructions", instructions("HTTP API", "http GET / => status is 200"))
			refused := executeResult("handoff_engineer")
			const sentinel = "model-answer-sentinel"
			const invalidJSONReason = "planning synthesis must return one valid JSON result matching the schema"
			refused.Set("instructions", instructions(sentinel, "git diff --raw -p base HEAD => output mentions "+sentinel))
			reason := "Proof Matrix: row 1: only source inspection"
			failureCode := ""
			switch scenario {
			case "proof corrected", "refused twice", "ownership lost before correction", "deadline exhausted before correction":
				failureCode = string(reviewprotocol.CodeInvalidFinalResult)
			case "JSON corrected":
				reason = invalidJSONReason
				failureCode = string(reviewprotocol.CodeInvalidFinalResult)
			case "provider failure":
				failureCode = string(reviewprotocol.CodeProviderFailure)
			case "uncertain end":
				failureCode = string(reviewprotocol.CodeInvalidFinalResult)
			case "timeout":
				failureCode = string(reviewprotocol.CodeDeadlineExceeded)
			}
			correction := scenario == "proof corrected" || scenario == "JSON corrected" || scenario == "refused twice"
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
			if correction {
				calls = append(calls, calls[2])
			}
			var firstSynthesisPrompt string
			var previous *mock.Call
			for i, call := range calls {
				if i == 3 {
					fence := db.EXPECT().PMCheckPlanningOwnership(passID, "owner", "generation").Return(nil).Once().NotBefore(previous)
					previous = fence
				}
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
						require.Equal(t, i >= 2, strings.Contains(o.Prompt, summary))
					}
					if i < 2 || scenario != "usage missing" {
						o.OnUsage(reviewprocess.Usage{InputFresh: 17})
					}
					if i == 2 {
						firstSynthesisPrompt = o.Prompt
					}
					if i == 3 {
						require.True(t, strings.HasPrefix(o.Prompt, firstSynthesisPrompt))
						require.Contains(t, o.Prompt, reason)
						require.NotContains(t, o.Prompt, sentinel)
					}
					switch {
					case i == 2 && failureCode != "", i == 3 && scenario == "refused twice":
						if scenario == "deadline exhausted before correction" {
							require.False(t, time.Now().Before(o.Deadline))
						}
						if i == 2 && failureCode == string(reviewprotocol.CodeInvalidFinalResult) && scenario != "JSON corrected" && scenario != "uncertain end" {
							require.EqualError(t, o.Validate(refused), reason)
						}
						return nil, &reviewprotocol.Error{Code: failureCode, Uncertain: scenario == "uncertain end", Message: sentinel}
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
				if i == 2 && failureCode != "" || i == 3 && scenario == "refused twice" {
					wantOutcome = "failed"
				}
				if i == 2 && scenario == "usage write failed" {
					usageErr = errors.New("usage insert failed")
				}
				attempt := 1
				switch {
				case i < 2:
					attempt = candidateAttempt
				case i == 3:
					attempt = 2
				}
				previous = db.EXPECT().RecordModelCallUsage(mock.MatchedBy(func(u store.ModelCallUsage) bool {
					return u.Source == "pm" && u.ExecutionID == passID && u.Attempt == attempt &&
						u.CallName == call.name && u.Engine == call.engine && u.Model == call.model && u.Effort == call.effort &&
						u.InputFresh == 17 && u.Outcome == wantOutcome
				})).Return(usageErr).Once().NotBefore(previous)
			}
			step := fixtureRow[store.PMStep](t, job)
			switch scenario {
			case "handoff", "attention", "proof corrected", "JSON corrected":
				db.EXPECT().PMCompletePlanning(passID, "owner", "generation", fixtureJSON(t, synthesis),
					store.PlanningCandidates{Primary: primary, Challenger: challenger}).Return(step, nil).Once().NotBefore(previous)
				require.NoError(t, w.execute(step, w.serviceCwd))
			default:
				uncertain := scenario == "ownership changed" || scenario == "ownership lost before correction" || scenario == "uncertain end"
				var code any = mock.Anything
				if failureCode != "" {
					code = failureCode
				}
				if scenario == "ownership lost before correction" {
					code = string(reviewprotocol.CodeExecutionOwnershipChanged)
					db.EXPECT().PMCheckPlanningOwnership(passID, "owner", "generation").
						Return(&reviewprotocol.Error{Code: code.(string), Uncertain: true}).Once().NotBefore(previous)
				}
				db.EXPECT().PMFail(passID, "owner", "generation", code, uncertain).Return(nil).Once()
				require.Error(t, w.execute(step, w.serviceCwd))
			}
			if correction || scenario == "ownership lost before correction" || scenario == "deadline exhausted before correction" {
				require.Contains(t, log.String(), "synthesis attempt 1 rejected: "+reason)
			}
			if scenario == "refused twice" {
				require.Contains(t, log.String(), "synthesis attempt 2 rejected: "+invalidJSONReason)
			}
			require.NotContains(t, log.String(), sentinel)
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
