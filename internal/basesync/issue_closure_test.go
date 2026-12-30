package basesync

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNonClosingIssueReferences(t *testing.T) {
	require.Equal(t, "Refs #145; Refs O/R#145; Refs https://github.com/o/r/issues/145; resolves #1450; fixes other/r#145",
		NonClosingIssueReferences("CLOSES: #145; fixed O/R#145; Resolve https://github.com/o/r/issues/145; resolves #1450; fixes other/r#145", "o/r", 145))
}

func TestSuffixedConflictRecoveryGuardsFollowUpPush(t *testing.T) {
	f := newFixture(t, true)
	branch := "feat/145-71bea99c"
	f.git(f.wt, "branch", "-m", branch)
	f.git(f.wt, "config", "remote.origin.fetch", "+refs/heads/develop:refs/remotes/origin/develop")
	f.git(f.wt, "update-ref", "-d", "refs/remotes/origin/main")
	result, err := f.r.Integrate(f.wt, "develop", "origin", branch, "", true, true)
	require.NoError(t, err)
	require.Equal(t, "conflicted", result.Status)
	f.write(f.wt, "doc", "initial\nbase\nfeature\n")
	f.commit(f.wt)
	check := func(head string) error { return f.r.CheckIssueCommits(f.wt, "develop", "origin", head, "o/r", 145) }
	_, err = f.r.Push(f.wt, "develop", branch, "", "origin", check)
	require.NoError(t, err)
	published := f.git(f.origin, "rev-parse", "refs/heads/"+branch)
	require.Equal(t, f.git(f.wt, "rev-parse", "HEAD"), published)
	require.Equal(t, f.feature, f.git(f.origin, "rev-parse", "refs/heads/feat/145"))

	f.git(f.wt, "commit", "--allow-empty", "-m", "Follow-up", "-m", "Fixes: o/r#145")
	_, err = f.r.Push(f.wt, "develop", branch, "", "origin", check)
	require.ErrorContains(t, err, "issue-closing reference")
	require.Equal(t, published, f.git(f.origin, "rev-parse", "refs/heads/"+branch))
}
