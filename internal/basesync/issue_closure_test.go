package basesync

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
)

func TestNonClosingIssueReferences(t *testing.T) {
	require.Equal(t, "Refs #145; Refs O/R#145; Refs https://github.com/o/r/issues/145; resolves #1450; fixes other/r#145",
		NonClosingIssueReferences("CLOSES: #145; fixed O/R#145; Resolve https://github.com/o/r/issues/145; resolves #1450; fixes other/r#145", "o/r", 145))
}

func TestSuffixedConflictRecoveryGuardsFollowUpPush(t *testing.T) {
	f := newFixture(t, true)
	branch := "feat/145-71bea99c"
	f.git(f.wt, "branch", "-m", branch)
	f.git(f.wt, "commit", "--allow-empty", "-m", "Closes #145")
	f.git(f.wt, "push", "origin", branch)
	f.git(f.wt, "config", "remote.origin.fetch", "+refs/heads/develop:refs/remotes/origin/develop")
	f.git(f.wt, "update-ref", "-d", "refs/remotes/origin/main")
	result, err := f.r.Integrate(f.wt, "develop", "origin", branch, "", true, true)
	require.NoError(t, err)
	require.Equal(t, "conflicted", result.Status)
	f.write(f.wt, "doc", "initial\nbase\nfeature\n")
	f.commit(f.wt)
	head := f.git(f.wt, "rev-parse", "HEAD")
	require.ErrorContains(t, f.r.CheckIssueCommits(f.wt, "develop", "origin", head, RunIdentity{Repo: "o/r", Issue: 145}), "issue-closing reference")

	f.r.Git = f.wrapper(`if [ "$3" = remote ] && [ "$5" = --push ]; then echo https://github.com/o/r.git; exit 0; fi`)
	f.r.resolveRun = func(id string) (RunIdentity, error) {
		require.Equal(t, "assigned", id)
		return RunIdentity{Repo: "o/r", Branch: branch, Issue: 145}, nil
	}
	push := func() (int, string) {
		var out, stderr bytes.Buffer
		code := f.r.command([]string{"push", "--worktree", f.wt, "--base", "develop", "--branch", branch, "--run", "assigned"}, &out, &stderr)
		return code, stderr.String()
	}
	code, stderr := push()
	require.Zero(t, code, stderr)
	published := f.git(f.origin, "rev-parse", "refs/heads/"+branch)
	require.Equal(t, f.git(f.wt, "rev-parse", "HEAD"), published)
	require.Equal(t, f.feature, f.git(f.origin, "rev-parse", "refs/heads/feat/145"))

	f.git(f.wt, "commit", "--allow-empty", "-m", "Follow-up", "-m", "Fixes: o/r#145")
	code, stderr = push()
	require.Equal(t, 1, code)
	require.Contains(t, stderr, "issue-closing reference")
	require.Equal(t, published, f.git(f.origin, "rev-parse", "refs/heads/"+branch))
}

func TestExternalPublicationGuard(t *testing.T) {
	run := RunIdentity{TaskSource: gh.TaskSource{SourceRepository: "upstream/tool"}, Repo: "o/r", Issue: 145, ID: "run-id"}
	for _, text := range []string{
		"Refs Upstream/Tool#145", "Refs #145", "Refs O/R#145",
		"[original](https://github.com/upstream/tool/issues/145#details)",
		"[source](/Upstream/Tool/issues/145)", "[fork](/o/r/issues/145)",
		"[source](https://github.com/upstream/tool/issues/&#49;45)", "[fork](/o/r/issues/14&#x35;)",
		`[source](https://github.com/upstream/tool/issues\/145)`,
		`[fork](/o/r/issues\/14&#x35;)`,
		"Fixes #8", "Closed: other/project#7", "Resolve https://github.com/other/project/issues/7",
	} {
		require.Error(t, run.ValidatePublication(text), text)
	}
	for _, text := range []string{
		"Task run-id. Fix the behavior. See other/project#145 and #1450.",
		`[digit](/upstream/tool/issues/\145)`,
		`[literal backslash](/upstream/tool/issues\\/145)`,
	} {
		require.NoError(t, run.ValidatePublication(text), text)
	}
}

func TestExternalCommitsRequireAttributionBeforeEitherPush(t *testing.T) {
	f := newFixture(t, true)
	run := RunIdentity{TaskSource: gh.TaskSource{SourceRepository: "upstream/tool"}, Repo: "o/r", Branch: "feat/145", Issue: 145, ID: "run-id"}
	// Treat the fixture's original feature tip as the already reviewed base.
	f.git(f.wt, "push", "origin", "HEAD:refs/heads/publication-base")
	f.git(f.wt, "commit", "--allow-empty", "-m", "Initial implementation")
	bad := f.git(f.wt, "rev-parse", "HEAD")
	f.git(f.wt, "commit", "--allow-empty", "-m", "Add coverage", "-m", "Run: run-id")
	head := f.git(f.wt, "rev-parse", "HEAD")
	require.ErrorContains(t, f.r.CheckIssueCommits(f.wt, "publication-base", "origin", head, run), "every external task commit")
	require.ErrorContains(t, f.r.CheckFollowupIssueCommits(f.wt, "publication-base", "origin", run.Branch, head, run), "every external task commit")
	f.git(f.wt, "push", "origin", bad+":refs/heads/"+run.Branch)
	require.NoError(t, f.r.CheckFollowupIssueCommits(f.wt, "publication-base", "origin", run.Branch, head, run))
	f.git(f.wt, "commit", "--allow-empty", "-m", "Run: run-id", "-m", "[task](/o/r/issues/145)")
	head = f.git(f.wt, "rev-parse", "HEAD")
	require.ErrorContains(t, f.r.CheckFollowupIssueCommits(f.wt, "publication-base", "origin", run.Branch, head, run), "references a task issue")
}
