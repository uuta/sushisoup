package store

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEngineerReads(t *testing.T) {
	s, _ := testStore(t)
	run, err := s.AcquireClaim(context.Background(), launcherClaim(t, s, 1))
	require.NoError(t, err)
	generation := run.Generation()
	const first = "4bc248c1-2bf1-420e-b4c5-6b3b7c93d827"
	const second = "4bc248c1-2bf1-420e-b4c5-6b3b7c93d828"
	insert := func(t *testing.T, id, key, kind, at string, issue int) {
		t.Helper()
		launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input_sha256,input,state,deadline_at,enqueued_at,parent_step_execution_id) SELECT $1::uuid,run_id,(metadata->>'orchestration_generation')::uuid,$2,$3,repeat('0',64),'{"issue_contract":"Fixture contract","worktree":"/fixture"}','queued',now()+interval '1 hour',$4::timestamptz,CASE WHEN $2='review_selection' THEN $6::uuid END FROM agent_runs WHERE github_issue_number=$5`, id, kind, key, at, issue, first)
	}
	insert(t, first, "claim:"+generation, "planning", "2026-01-01T00:00:00Z", 1)
	insert(t, second, "later", "planning", "2026-01-02T00:00:00Z", 1)
	t.Run("step", func(t *testing.T) {
		for _, id := range []string{first, strings.ToUpper(first), "{" + first + "}"} {
			row, err := s.engineerStep(id)
			require.NoError(t, err)
			require.Equal(t, first, row.Get("step_execution_id"))
			require.Equal(t, "planning", row.Get("step_kind"))
			require.Equal(t, generation, row.Get("run_generation"))
			require.Equal(t, "Fixture contract", reviewObject(row.Get("input")).Get("issue_contract"))
		}
		row, err := s.engineerStep("bad")
		require.Error(t, err)
		require.Nil(t, row)
		row, err = s.engineerStep("4bc248c1-2bf1-420e-b4c5-6b3b7c93d829")
		require.NoError(t, err)
		require.Nil(t, row)
	})
	t.Run("planning", func(t *testing.T) {
		// Exact generation wins over newer planning, regardless of fallback.
		for _, fallback := range []bool{false, true} {
			row, err := s.EngineerPlanning(testRunID(t, s, "o/r", 1), generation, fallback)
			require.NoError(t, err)
			require.Equal(t, first, row.ID)
		}
		row, err := s.EngineerPlanning(testRunID(t, s, "o/r", 1), "missing", false)
		require.NoError(t, err)
		require.Nil(t, row)
		row, err = s.EngineerPlanning(testRunID(t, s, "o/r", 1), "missing", true)
		require.NoError(t, err)
		require.Equal(t, second, row.ID)
		// Neither other issues/repos nor a later selection may supply planning.
		_, err = s.AcquireClaim(context.Background(), launcherClaim(t, s, 2))
		require.NoError(t, err)
		insert(t, "4bc248c1-2bf1-420e-b4c5-6b3b7c93d830", "other", "planning", "2026-01-04T00:00:00Z", 2)
		insert(t, "4bc248c1-2bf1-420e-b4c5-6b3b7c93d831", "selection", "review_selection", "2026-01-03T00:00:00Z", 1)
		row, err = s.EngineerPlanning(testRunID(t, s, "o/r", 1), "missing", true)
		require.NoError(t, err)
		require.Equal(t, second, row.ID)
		row, err = s.EngineerPlanning(testRunID(t, s, "other/repo", 1), generation, true)
		require.NoError(t, err)
		require.Nil(t, row)
		row, err = s.EngineerPlanning(testRunID(t, s, "o/r", 99), generation, true)
		require.NoError(t, err)
		require.Nil(t, row)
	})
}
