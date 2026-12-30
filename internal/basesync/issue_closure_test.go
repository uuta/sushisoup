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

func TestExternalCommitPublication(t *testing.T) {
	for _, tc := range []struct{ message, reason string }{
		{"Task run assigned", ""},
		{"See https://GitHub.com/UPSTREAM/project/issues/145#issuecomment-8 for run assigned", "references the source issue"},
		{"See Upstream/Project#145 for run assigned", "references the source issue"},
		{"Resolves: unrelated/r#1 for run assigned", "issue-closing keyword"},
		{"See #145 for run assigned", "same-number work issue"},
		{"See O/R#145 for run assigned", "same-number work issue"},
		{"See https://github.com/O/R/issues/145 for run assigned", "same-number work issue"},
		{"Related: other/project#145 and #1450 for run assigned", ""},
		{"Ordinary implementation summary", "must include the assigned run ID"},
		{"Task run pre-assigned", "must include the assigned run ID"},
	} {
		t.Run(tc.message, func(t *testing.T) {
			f := newFixture(t, true)
			branch := "feat/145"
			f.git(f.wt, "commit", "--amend", "-m", "Earlier work for run assigned")
			publishedHead := f.git(f.wt, "rev-parse", "HEAD")
			f.git(f.wt, "push", "--force", "origin", branch)
			f.git(f.wt, "commit", "--allow-empty", "-m", tc.message)
			// A valid tip must not mask an earlier unattributed commit.
			f.git(f.wt, "commit", "--allow-empty", "-m", "Final work for run assigned")
			head := f.git(f.wt, "rev-parse", "HEAD")
			err := f.r.CheckExternalTaskCommits(f.wt, "develop", "origin", head, "upstream/project", "o/r", 145, "assigned")
			if tc.reason == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.reason)
			}
			f.r.Git = f.wrapper(`if [ "$3" = remote ] && [ "$5" = --push ]; then echo https://github.com/O/R.git; exit 0; fi`)
			f.r.resolveRun = func(id string) (RunIdentity, error) {
				return RunIdentity{ID: id, Repo: "o/r", SourceRepository: "upstream/project", Branch: branch, Base: "develop", Issue: 145}, nil
			}
			var out, stderr bytes.Buffer
			code := f.r.command([]string{"push", "--worktree", f.wt, "--base", "develop", "--branch", branch, "--run", "assigned"}, &out, &stderr)
			published := f.git(f.origin, "rev-parse", "refs/heads/"+branch)
			if tc.reason == "" {
				require.Zero(t, code, stderr.String())
				require.Equal(t, head, published)
			} else {
				require.Equal(t, 1, code)
				require.Contains(t, stderr.String(), tc.reason)
				require.Equal(t, publishedHead, published)
			}
		})
	}
}
