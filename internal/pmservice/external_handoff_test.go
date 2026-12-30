package pmservice

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pmprotocol"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func TestExternalEngineerHandoffUsesApprovedTaskAndRunID(t *testing.T) {
	run := fixtureRow[store.PMRun](t, passRun())
	run.SourceRepository = "upstream/project"
	run.Metadata.Generation = "10000000-0000-4000-8000-000000000007"
	input := pyjson.O("issue_title", "Approved title", "issue_contract", "Owner replacement body",
		"issue_url", run.TaskName(), "source_repository", run.SourceRepository, "run_id", run.RunID,
		"source_review_status", "fix_required", "must_fix", []any{}, "verification", []any{})
	for _, kind := range []string{"planning", "fix_handoff"} {
		job := passJob(kind, "pending")
		job.Set("input", input)
		typed := fixtureRow[store.PMStep](t, job)
		text, err := handoffText(typed)
		require.NoError(t, err)
		require.Contains(t, text, run.RunID)
		require.Contains(t, text, "Approved title")
		require.Contains(t, text, "Owner replacement body")
		prompt, err := pmprotocol.Prompt(kind, input)
		require.NoError(t, err)
		require.Contains(t, prompt, "Keep the assigned repository and base")
		require.Contains(t, prompt, "Owner replacement body")
		require.NotContains(t, prompt, "github.com/upstream/project/issues/")
	}
	tail, err := completion(run, "/fork/.worktrees/1-external", passID, strings.Repeat("a", 40), "/bin/sushisoup")
	require.NoError(t, err)
	require.Contains(t, tail, "engineer-result --run "+run.RunID)
	require.Contains(t, tail, "work PR when available")
	require.NotContains(t, tail, "issues?labels=observation")
}
