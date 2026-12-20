package agentrun

import (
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
	f.db.EXPECT().EngineerPlanning(a.Repo, 1, engineerGeneration, true).Return(fixtureRow[store.EngineerPlan](t, f.step), nil).Once()
	f.db.EXPECT().ReadPMRun(a.Repo, 1).Return(fixtureRow[store.PMRun](t, f.run), nil).Once()
	f.db.EXPECT().ReviewLineageStandard(a.Repo, 1).Return(false, nil).Once()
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
}
