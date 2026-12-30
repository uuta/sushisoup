package pmservice

import (
	"bytes"
	"errors"
	"io"
	"strconv"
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

func planningCandidateFixture(summary string) *pyjson.Object {
	return pyjson.O("action", "handoff_engineer", "summary", summary, "minimal_approach", "Reuse the owner",
		"touched_paths", []any{"app.go"}, "unrequested_scope_to_avoid", []any{}, "proof_matrix", []any{}, "human_attention_reason", nil)
}

func TestPlanningCompetition(t *testing.T) {
	for _, scenario := range []string{"handoff", "attention", "usage missing", "usage write failed", "ownership changed"} {
		t.Run(scenario, func(t *testing.T) {
			w, job, db, model := executeFixture(t, "planning")
			w.errout = io.Discard
			job.Set("deadline_at", w.d.Now().Add(time.Minute).Format(time.RFC3339Nano))
			job.Set("input", pyjson.O("issue_contract", "fixture issue", "challenger_policy", []any{"claude", "fixture-model", "high"}))
			primary, challenger := planningCandidateFixture("unique primary plan"), planningCandidateFixture("unique challenger plan")
			synthesis := executeResult("handoff_engineer")
			proof := "http GET / => status is 200"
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
	t.Run("synthesis correction", testPlanningSynthesisCorrection)
}

func testPlanningSynthesisCorrection(t *testing.T) {
	const credential = "ghp_111111111111111111111111"
	const oauthFixture = "fixture-opaque-oauth-value"
	const sessionFixture = "fixture-opaque-session-value"
	const marker = "PRIVATE-ANSWER-TEXT"
	surface := "API\n" + strings.Repeat("界", 181) + " " + credential + " " + strings.Repeat("z", 30)
	redactedLabel := "API\n" + strings.Repeat("界", 181) + " [REDACTED] zzz"
	reasonForSurface := func(label string) string {
		return "Proof Matrix only source inspection for surface " + strconv.Quote(label)
	}
	sourceReason := reasonForSurface(redactedLabel)
	const actionReason = "planning synthesis action must be handoff_engineer or human_attention"
	const jsonReason = "planning synthesis must return one valid JSON result matching the schema"
	for _, tc := range []struct {
		name, reason, surface string
		refusal               reviewprotocol.Code
		uncertain             bool
		correct               bool
		final                 reviewprotocol.Code
	}{
		{name: "source only", reason: sourceReason, correct: true},
		{name: "opaque OAuth secret", surface: `API {"clientSecret":"` + oauthFixture + `"}`, reason: reasonForSurface(`API {"clientSecret":"[REDACTED]"}`), correct: true},
		{name: "opaque Cookie header", surface: "API Cookie: custom=" + sessionFixture + "; sid=" + oauthFixture, reason: reasonForSurface("API Cookie: [REDACTED]"), correct: true},
		{name: "opaque session assignment", surface: "API sessionid=" + sessionFixture, reason: reasonForSurface("API sessionid=[REDACTED]"), correct: true},
		{name: "invalid action", reason: actionReason, correct: true},
		{name: "malformed JSON", reason: jsonReason, correct: true},
		{name: "pre-start retry execution", reason: sourceReason, correct: true},
		{name: "two refusals", reason: sourceReason, correct: true, final: reviewprotocol.CodeInvalidFinalResult},
		{name: "provider failure", refusal: reviewprotocol.CodeProviderFailure, final: reviewprotocol.CodeProviderFailure},
		{name: "uncertain refusal", refusal: reviewprotocol.CodeInvalidFinalResult, uncertain: true, final: reviewprotocol.CodeInvalidFinalResult},
		{name: "timeout", refusal: reviewprotocol.CodeDeadlineExceeded, final: reviewprotocol.CodeDeadlineExceeded},
		{name: "expired after refusal", reason: sourceReason, final: reviewprotocol.CodeInvalidFinalResult},
		{name: "ownership lost", reason: sourceReason, correct: true, final: reviewprotocol.CodeExecutionOwnershipChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, job, db, model := executeFixture(t, "planning")
			var log bytes.Buffer
			w.errout = &log
			window := time.Minute
			if tc.name == "expired after refusal" {
				window = 50 * time.Millisecond
			}
			job.Set("deadline_at", w.d.Now().Add(window).Format(time.RFC3339Nano))
			job.Set("input", pyjson.O("issue_contract", "fixture issue", "challenger_policy", []any{"claude", "fixture-model", "high"}))
			candidateAttempt := 1
			if tc.name == "pre-start retry execution" {
				job.Set("dedupe_key", "fixture:retry")
				candidateAttempt = 2
			}
			step := fixtureRow[store.PMStep](t, job)
			primary, challenger := planningCandidateFixture("unique primary"), planningCandidateFixture("unique challenger")
			handoff := func(label, proof string) *pyjson.Object {
				result := executeResult("handoff_engineer")
				rows := []any{pyjson.O("surface", label, "required_behavioral_proof", proof, "regression_anchor", marker)}
				result.Set("instructions", "Proof Matrix:\n```json\n"+string(fixtureJSON(t, rows))+"\n```")
				return result
			}
			valid := handoff("API", "http GET / => status is 200")
			label := tc.surface
			if label == "" {
				label = surface
			}
			rejected := handoff(label, "git grep "+marker+" => prints the matching line")
			if tc.name == "invalid action" {
				rejected.Set("action", marker)
			}

			recordUsage := func(name string, attempt int, outcome string) *mock.Call {
				return db.EXPECT().RecordModelCallUsage(mock.MatchedBy(func(u store.ModelCallUsage) bool {
					return u.Source == "pm" && u.ExecutionID == passID && u.CallName == name &&
						u.Attempt == attempt && u.Outcome == outcome && u.InputFresh == int64(100+attempt)
				})).Return(nil).Once()
			}
			db.EXPECT().PMRecordProcess(passID, "owner", "generation", 111, 112).Return(nil).Once()
			db.EXPECT().PMCheckPlanningOwnership(passID, "owner", "generation").Return(nil).Twice()
			recordUsage(pmprotocol.PlanningPrimary, candidateAttempt, "completed")
			recordUsage(pmprotocol.PlanningChallenger, candidateAttempt, "completed")
			firstUsage := recordUsage(pmprotocol.PlanningSynthesis, 1, "failed")

			var fence error
			callCount := 3
			if tc.correct {
				callCount++
				if tc.final == reviewprotocol.CodeExecutionOwnershipChanged {
					fence = &reviewprotocol.Error{Code: string(tc.final), Uncertain: true}
				} else {
					outcome := "completed"
					if tc.final != "" {
						outcome = "failed"
					}
					recordUsage(pmprotocol.PlanningSynthesis, 2, outcome).NotBefore(firstUsage)
				}
				db.EXPECT().PMCheckPlanningOwnership(passID, "owner", "generation").Return(fence).Once().NotBefore(firstUsage)
			}
			calls, submitted := 0, 0
			var firstSynthesis reviewprocess.Options
			var deadline time.Time
			model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
				calls++
				if calls == 1 {
					deadline = o.Deadline
				}
				require.Equal(t, deadline, o.Deadline)
				if err := o.OnStarted(111, 112); err != nil {
					return nil, err
				}
				submitted++
				attempt := candidateAttempt
				if calls >= 3 {
					attempt = calls - 2
				}
				o.OnUsage(reviewprocess.Usage{InputFresh: int64(100 + attempt)})
				switch calls {
				case 1:
					return primary, o.Validate(primary)
				case 2:
					return challenger, o.Validate(challenger)
				case 3:
					firstSynthesis = o
					require.Contains(t, o.Prompt, "unique primary")
					require.Contains(t, o.Prompt, "unique challenger")
					if tc.refusal != "" {
						return nil, &reviewprotocol.Error{Code: string(tc.refusal), Uncertain: tc.uncertain}
					}
					if tc.reason != jsonReason {
						require.EqualError(t, o.Validate(rejected), tc.reason)
					}
					if tc.name == "expired after refusal" {
						time.Sleep(time.Until(o.Deadline))
					}
					return nil, &reviewprotocol.Error{Code: string(reviewprotocol.CodeInvalidFinalResult), Message: marker}
				default:
					require.Equal(t, firstSynthesis.Argv, o.Argv)
					require.Equal(t, firstSynthesis.Engine, o.Engine)
					require.Contains(t, o.Prompt, tc.reason)
					require.Equal(t, firstSynthesis.Prompt, strings.Replace(o.Prompt, "\n\nThe previous planning synthesis was rejected. Correct this rule and return a new result: "+tc.reason, "", 1))
					require.Contains(t, log.String(), tc.reason)
					require.NotContains(t, o.Prompt, marker)
					for _, secret := range []string{credential, oauthFixture, sessionFixture} {
						require.NotContains(t, o.Prompt, secret)
					}
					if tc.final != "" {
						require.EqualError(t, o.Validate(rejected), tc.reason)
						return nil, &reviewprotocol.Error{Code: string(tc.final)}
					}
					return valid, o.Validate(valid)
				}
			}).Times(callCount)
			if tc.final == "" {
				db.EXPECT().PMCompletePlanning(passID, "owner", "generation", fixtureJSON(t, valid),
					store.PlanningCandidates{Primary: primary, Challenger: challenger}).Return(step, nil).Once()
				require.NoError(t, w.execute(step, w.serviceCwd))
			} else {
				db.EXPECT().PMFail(passID, "owner", "generation", string(tc.final), tc.uncertain || fence != nil).Return(nil).Once()
				require.Equal(t, string(tc.final), errorCode(w.execute(step, w.serviceCwd)))
			}
			require.Equal(t, callCount, calls)
			if fence != nil {
				callCount--
			}
			require.Equal(t, callCount, submitted)
			wantLogs := 0
			if tc.reason != "" {
				wantLogs = 1
			}
			if tc.name == "two refusals" {
				wantLogs = 2
			}
			require.Equal(t, wantLogs, strings.Count(log.String(), " rejected: "))
			require.Equal(t, wantLogs, strings.Count(log.String(), " rejected: "+tc.reason+"\n"))
			require.NotContains(t, log.String(), marker)
			for _, secret := range []string{credential, oauthFixture, sessionFixture} {
				require.NotContains(t, log.String(), secret)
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
