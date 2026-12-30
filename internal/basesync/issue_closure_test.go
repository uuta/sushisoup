package basesync

import (
	"bytes"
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
	require.ErrorContains(t, f.r.CheckIssueCommits(f.wt, "develop", "origin", head, "o/r", 145), "issue-closing reference")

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
