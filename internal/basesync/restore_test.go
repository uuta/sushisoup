package basesync

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRestoreBaseTree(t *testing.T) {
	for _, scenario := range []string{"restore", "suffixed", "wrong-checkout", "dirty", "untracked", "ignored collision", "staged", "open merge"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t, false)
			integrated := f.integrate()
			require.Equal(t, "merged", integrated.Status)
			f.write(f.wt, ".gitignore", "tmp/\nsecond\n")
			f.write(f.wt, "attempt_test.go", "package attempt\n")
			require.NoError(t, os.Remove(f.wt+"/second"))
			f.commit(f.wt)
			head := f.git(f.wt, "rev-parse", "HEAD")
			for _, dir := range []string{"review-executions", "pm-step-executions"} {
				f.write(f.wt, "tmp/"+dir+"/artifact", dir)
			}
			switch scenario {
			case "dirty":
				f.write(f.wt, "doc", "local edit")
			case "untracked":
				f.write(f.wt, "second/inside", "untracked directory content")
			case "ignored collision":
				f.write(f.wt, "second", "ignored replacement")
			case "staged":
				f.write(f.wt, "staged", "staged content")
				f.git(f.wt, "add", "staged")
			case "open merge":
				merge := f.git(f.wt, "rev-parse", "--path-format=absolute", "--git-path", "MERGE_HEAD")
				require.NoError(t, os.WriteFile(merge, []byte(f.old+"\n"), 0600))
			}
			branch := "feat/145"
			if scenario == "suffixed" || scenario == "wrong-checkout" {
				branch += "-12345678"
			}
			if scenario == "suffixed" {
				f.git(f.wt, "branch", "-m", branch)
				f.git(f.wt, "branch", "feat/145", head)
			}
			runner, calls := f.loggingRunner()
			var reserved RestoreOutcome
			restore := func() (RestoreOutcome, error) {
				return runner.RestoreBaseTree(f.wt, "develop", "origin", branch, "main", f.old, head, "test-step", reserved, func(out RestoreOutcome) error {
					require.Equal(t, head, f.git(f.wt, "rev-parse", "HEAD"))
					reserved = out
					return nil
				})
			}
			out, err := restore()
			if scenario == "wrong-checkout" {
				require.ErrorContains(t, err, "expected feature branch")
				require.Empty(t, reserved.RestoreSHA)
				require.Equal(t, head, f.git(f.wt, "rev-parse", "HEAD"))
				return
			}
			if scenario != "restore" && scenario != "suffixed" {
				require.Error(t, err)
				require.Equal(t, head, f.git(f.wt, "rev-parse", "HEAD"))
				if scenario != "open merge" {
					require.Contains(t, err.Error(), "snapshot")
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, f.new, out.BaseSHA)
			require.Empty(t, f.git(f.wt, "diff", out.BaseSHA, out.RestoreSHA))
			require.Equal(t, head, f.git(f.wt, "rev-parse", "HEAD^"))
			f.git(f.wt, "merge-base", "--is-ancestor", head, out.RestoreSHA)
			require.NoFileExists(t, f.wt+"/attempt_test.go")
			require.Equal(t, "initial\n", readFile(t, f.wt+"/doc"))
			require.Equal(t, "second\n", readFile(t, f.wt+"/second"))
			for _, dir := range []string{"review-executions", "pm-step-executions"} {
				require.Equal(t, dir, readFile(t, f.wt+"/tmp/"+dir+"/artifact"))
			}
			replay, err := restore()
			require.NoError(t, err)
			require.Equal(t, out, replay)
			writes := 0
			for _, argv := range calls() {
				require.NotContains(t, []string{"reset", "checkout", "rebase", "stash", "push"}, argv[2], strings.Join(argv, " "))
				if slices.Contains(argv, "commit-tree") {
					writes++
				}
			}
			require.Equal(t, 1, writes)
			if scenario == "suffixed" {
				require.Equal(t, head, f.git(f.wt, "rev-parse", "feat/145"))
			}
		})
	}
}

func TestRestoreRejectsUnreservedCommit(t *testing.T) {
	f := newFixture(t, false)
	require.Equal(t, "merged", f.integrate().Status)
	head := f.git(f.wt, "rev-parse", "HEAD")
	forged := f.git(f.wt, "commit-tree", f.old+"^{tree}", "-p", head,
		"-m", "Restore base tree for local review rewrite fixture", "-m", "Base: "+f.old)
	f.git(f.wt, "merge", "--ff-only", forged)
	_, err := f.r.RestoreBaseTree(f.wt, "develop", "origin", "feat/145", "main", f.old, head, "fixture",
		RestoreOutcome{}, func(RestoreOutcome) error {
			t.Fatal("moved HEAD must never reserve a restore")
			return nil
		})
	require.ErrorContains(t, err, "HEAD changed")
	require.Equal(t, forged, f.git(f.wt, "rev-parse", "HEAD"))
}
