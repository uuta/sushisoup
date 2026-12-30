package agentrun

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/uuta/sushisoup/internal/reviewprocess"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

func TestConfirmingReviewStartsAtRestore(t *testing.T) {
	f := newEngineerFixture(t)
	// Restore the base tree as a new commit in the fixture, then rewrite it.
	f.git(t, "rm", "notes.md")
	f.git(t, "commit", "--quiet", "-m", "append restore")
	restore := f.git(t, "rev-parse", "HEAD")
	f.write(t, "rewrite.md", "Rewritten work.\n")
	f.git(t, "add", "rewrite.md")
	f.git(t, "commit", "--quiet", "-m", "rewrite candidate")
	f.head = f.git(t, "rev-parse", "HEAD")
	f.o.values["head-sha"] = f.head
	f.base = restore
	a := f.submission()
	f.run.Set("local_review_rewrite", pyjson.O("step_id", a.Step, "restore_sha", restore))
	f.db.EXPECT().EngineerPlanning("selected-run", engineerGeneration, true).Return(fixtureRow[store.EngineerPlan](t, f.step), nil).Once()
	f.db.EXPECT().ReadPMRun("selected-run").Return(fixtureRow[store.PMRun](t, f.run), nil).Once()
	f.db.EXPECT().ReviewLineageStandard("selected-run").Return(false, nil).Once()
	f.anchor(t, f.run)
	request, err := prepareCandidate(f.db, a, fixtureRow[store.PMRun](t, f.run), f.tree, f.d)
	require.NoError(t, err)
	require.Equal(t, "initial", request.Get("review_mode"))
	require.Equal(t, restore, request.Get("reviewed_from_sha"))
	require.Equal(t, reviewprotocol.Standard, obj(request.Get("profile_assessment")).Get("profile"))
	require.Empty(t, request.Get("prior_accepted_findings"))
	require.Empty(t, request.Get("prior_review_dispositions"))
	require.Empty(t, request.Get("prior_verification_evidence"))
	require.Contains(t, request.Get("diff"), "+Rewritten work.")
	require.NotContains(t, request.Get("diff"), "notes.md")
	// This follow-up supplies new verification without changing the commit.
	a.Step = "71990bd6-b087-449a-9be4-540b94275aff"
	a.Base = f.head
	a.IDs[3] = "71990bd6-b087-449a-9be4-540b94275a99"
	priorID := "71990bd6-b087-449a-9be4-540b94275a98"
	priorPath := "tmp/review-executions/" + priorID
	require.NoError(t, os.MkdirAll(filepath.Join(f.tree, priorPath), 0700))
	previous := pyjson.O("execution_id", priorID, "artifact_relative_path", priorPath, "head_sha", f.head, "state", "completed")
	result := pyjson.O("status", "blocked", "blocker_kind", "verification", "summary", "Test needed",
		"must_fix", []any{}, "optional", []any{}, "verification", []any{"New verification required"})
	for name, value := range map[string]*pyjson.Object{"request": request, "result": result} {
		raw, err := pyjson.Encode(value, pyjson.Canonical)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(f.tree, priorPath, name+".json"), raw, 0600))
		previous.Set(name+"_sha256", reviewprocess.Digest(raw))
	}
	f.db.EXPECT().EngineerPlanning("selected-run", engineerGeneration, true).Return(fixtureRow[store.EngineerPlan](t, f.step), nil).Once()
	f.db.EXPECT().ReadPMRun("selected-run").Return(fixtureRow[store.PMRun](t, f.run), nil).Once()
	f.db.EXPECT().ReviewLatestCompleted("selected-run", a.IDs[3]).Return(fixtureRow[store.ReviewExecution](t, previous), nil).Once()
	f.db.EXPECT().ReviewDispositionHistory("selected-run", a.IDs[3]).Return(json.RawMessage("[]"), nil).Once()
	f.db.EXPECT().ReviewLineageStandard("selected-run").Return(true, nil).Once()
	f.anchor(t, f.run)
	final, err := prepareCandidate(f.db, a, fixtureRow[store.PMRun](t, f.run), f.tree, f.d)
	require.NoError(t, err)
	require.Equal(t, "follow_up", final.Get("review_mode"))
	require.Equal(t, f.head, final.Get("reviewed_from_sha"))
	require.Empty(t, final.Get("diff"))
	require.Empty(t, final.Get("directly_affected_paths"))

}
