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
