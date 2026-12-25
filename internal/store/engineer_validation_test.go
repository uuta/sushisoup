package store

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// app.pm_steps.validate_engineer_submission: pure payload refusals precede DB access.
func TestEngineerValidation(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"reject-empty-evidence", "verification evidence must be a non-empty JSON object"},
		{"reject-array-evidence", "verification evidence must be a non-empty JSON object"},
		{"reject-surrogate-evidence", "submission evidence must be JSON serializable"},
		{"argv-invalid-inside", "submission evidence must be JSON serializable"},
		{"reject-bad-sha", "base_sha must be a lowercase 40-64 character SHA"},
		{"reject-bad-head", "submitted_head_sha must be a lowercase 40-64 character SHA"},
		{"reject-kind", "result kind must be candidate, blocked, failure, or uncertainty"},
		{"reject-missing-summary", "blocked submission requires a specific non-empty summary"},
	} {
		t.Run("commands-engineer-"+tc.name, func(t *testing.T) {
			a := engineerSubmission{Base: strings.Repeat("a", 40), Head: strings.Repeat("b", 40), Kind: "candidate", Evidence: pyjson.O("commands", []any{"fixture"}), Details: pyjson.O()}
			switch tc.name {
			case "reject-empty-evidence":
				a.Evidence = pyjson.O()
			case "reject-array-evidence":
				a.Evidence = []any{}
			case "reject-surrogate-evidence":
				var err error
				a.Evidence, err = pyjson.DecodeWithOptions([]byte(`{"x":"\ud800"}`), pyjson.DecodeOptions{Evidence: true})
				require.NoError(t, err)
			case "argv-invalid-inside":
				var err error
				a.Evidence, err = pyjson.DecodeWithOptions([]byte("{\"x\":\""+string([]byte{255})+"\"}"), pyjson.DecodeOptions{Evidence: true})
				require.NoError(t, err)
			case "reject-bad-sha":
				a.Base = "bad"
			case "reject-bad-head":
				a.Head = "bad"
			case "reject-kind":
				a.Kind = "other"
			case "reject-missing-summary":
				a.Kind = "blocked"
			}
			a.Step, a.Generation = submissionStep, submissionStep
			// A nil store and HEAD callback prove validation precedes DB/worktree access.
			var s *Store
			row, created, err := s.submitEngineer(a, true)
			require.Nil(t, row)
			require.False(t, created)
			require.EqualError(t, err, tc.reason)
			require.Equal(t, "EngineerReportMalformed", err.(*reviewprotocol.Error).Class)

		})
	}
}

func TestEngineerInvalidUUIDBeforePayload(t *testing.T) {
	t.Run("commands-engineer-reject-bad-uuid", func(t *testing.T) {
		// A nil receiver proves UUID refusal cannot start a transaction, even with bad payload.
		var s *Store
		for _, a := range []engineerSubmission{{Step: "bad"}, {Step: "4bc248c1-2bf1-420e-b4c5-6b3b7c93d827", Generation: "bad"}} {
			row, created, err := s.submitEngineer(a, true)
			require.Nil(t, row)
			require.False(t, created)
			require.EqualError(t, err, "step and generation must be UUIDs")
			require.Equal(t, "EngineerReportMalformed", err.(*reviewprotocol.Error).Class)
		}
	})
}

func TestCandidateVerificationOutcomes(t *testing.T) {
	s, _ := testStore(t)
	assignment := seedEngineerSubmission(t, s, false)
	for _, tc := range []struct {
		name, evidence string
		rejected       bool
	}{
		{"paired", `{"commands":[{"command":"go test ./...","outcome":"passed"}]}`, false},
		{"summarized", `{"commands":["go build ./...","go test ./..."],"outcomes":"Both commands passed"}`, false},
		{"missing", `{"commands":["go test ./..."],"evidence_paths":["tmp/test.log"]}`, true},
		{"pointers only", `{"commands":["go test ./..."],"outcomes":["See [results](tmp/test.log)"]}`, true},
		{"paired command not run", `{"commands":["go test ./..."],"outcomes":["not run"]}`, true},
		{"paired outcome unrecorded", `{"commands":[{"command":"go test ./...","outcome":"outcome not recorded"}]}`, true},
		{"mixed outcomes", `{"commands":["go build ./...","go test ./..."],"outcomes":["passed","not run"]}`, false},
		{"no commands", `{"summary":"Inspected the rendered result"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := EngineerReport{Repo: assignment.Repo, Issue: assignment.Issue, Step: assignment.Step, Generation: assignment.Generation, Base: assignment.Base, Head: assignment.Head, Kind: "candidate", Evidence: []byte(tc.evidence), Details: []byte("{}")}
			require.NoError(t, report.ValidateArguments())
			ack, created, err := s.SubmitEngineer(report, true)
			require.Nil(t, ack)
			require.False(t, created)
			if tc.rejected {
				require.ErrorContains(t, err, "requires a concrete outcome")
				require.ErrorContains(t, err, `{"commands":["go test ./..."],"outcomes":["passed"]}`)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestEngineerCorrectsCandidateOutcomes(t *testing.T) {
	s, _ := testStore(t)
	a := seedEngineerSubmission(t, s, false)
	corrected := a.Evidence
	a.Evidence = pyjson.O("commands", []any{"fixture check"})
	row, created, err := s.submitEngineer(a, false)
	require.ErrorContains(t, err, "requires a concrete outcome")
	require.Nil(t, row)
	require.False(t, created)
	require.Zero(t, engineerCount(t, s, "engineer_submissions"))
	a.Evidence = corrected
	row, created, err = s.submitEngineer(a, false)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.True(t, created)
}
