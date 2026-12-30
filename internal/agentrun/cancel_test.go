package agentrun

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
	"github.com/uuta/sushisoup/internal/worktree"
)

func TestCancelCommand(t *testing.T) {
	git := func(dir string, args ...string) string {
		t.Helper()
		result := worktree.RunGit(nil, dir, args...)
		require.Zero(t, result.Code, result.Err)
		return result.Out
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	main := filepath.Join(root, "main")
	require.NoError(t, os.Mkdir(main, 0700))
	git(main, "init", "-b", "main")
	git(main, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")
	tree := filepath.Join(root, ".worktrees", "42")
	git(main, "worktree", "add", "-b", "feat/42", tree)
	require.NoError(t, os.WriteFile(filepath.Join(tree, "local.txt"), []byte("keep this"), 0600))
	explicit := filepath.Join(root, "custom.yml")
	require.NoError(t, os.WriteFile(explicit, []byte("repositories:\n  - full_name: o/r\n    workspace_root: "+root+"\n    default_branch: main\n"), 0600))

	for _, scenario := range []string{"no PR", "closed PR", "absent checkout", "unbound checkout", "other machine", "wrong config", "open PR", "open PR on another machine", "unreadable", "actor denied", "unknown run", "missing reason"} {
		t.Run(scenario, func(t *testing.T) {
			g := NewMockGitHub(t)
			override := explicit
			if scenario == "wrong config" {
				wrong := t.TempDir()
				override = filepath.Join(wrong, "repositories.yml")
				require.NoError(t, os.WriteFile(override, []byte("repositories:\n  - full_name: o/r\n    workspace_root: "+wrong+"\n    default_branch: main\n"), 0600))
			}
			args := []string{"--run", testRunID, "--config", override}
			if scenario == "missing reason" {
				code, _, errout := runOwner(t, "cancel", args, Dependencies{Open: func(bool) (Store, error) {
					t.Fatal("missing reason reached the store")
					return nil, nil
				}})
				require.Equal(t, 2, code)
				require.Contains(t, errout, "--reason is required")
				return
			}
			args = append(args, "--reason", "stopped")
			actor := gh.Result{Out: "operator"}
			switch scenario {
			case "actor denied":
				actor = gh.Result{Code: 1}
			case "unknown run":
				// Explicit resolution of a missing ID occurs before any GitHub call.
				missing := NewMockStore(t)
				missing.EXPECT().ResolveRun(mock.Anything, testRunID, "", 0).
					Return(store.LauncherRun{}, reviewprotocol.NewError(reviewprotocol.ClassAgentRunNotFound, "agent_runs row was not found"))
				missing.EXPECT().Close().Once()
				code, _, errout := runOwner(t, "cancel", args, Dependencies{Open: func(bool) (Store, error) { return missing, nil }})
				require.Equal(t, 1, code)
				require.Contains(t, errout, "row was not found")
				return
			}
			db, d := ownerDB(t, true)
			d.GH = g
			d.Get = func(string) string { return "local-machine" }
			g.EXPECT().Run([]string{"api", "user", "--hostname", gh.ResidualHost, "--jq", ".login"}).Return(actor).Once()
			if scenario == "actor denied" {
				code, _, errout := runOwner(t, "cancel", args, d)
				require.Equal(t, 1, code)
				require.Contains(t, errout, "could not identify")
				return
			}

			run := fixtureRow[store.PMRun](t, pyjson.O("run_id", testRunID, "status", "blocked", "repository_full_name", "o/r",
				"source_repository", "upstream/tool", "machine_id", "local-machine", "branch_name", "feat/42", "parent_branch", "main", "worktree_basename", "42"))
			const closed = `[[{"number":47,"state":"closed","head":{"ref":"feat/42","repo":{"full_name":"o/r"}},"base":{"ref":"main"}}]]`
			result := gh.Result{Out: "[[]]"}
			recorded := tree
			wantCode, want := 0, tree
			switch scenario {
			case "closed PR":
				number := 47
				run.PRNumber = &number
				g.EXPECT().Run([]string{"api", "repos/o/r/pulls/47", "--hostname", gh.ResidualHost}).
					Return(gh.Result{Out: `{"number":47,"state":"closed"}`}).Once()
				result.Out = closed
				want = "cannot resume with recorded PR #47"
			case "absent checkout":
				run.WorktreeBasename, run.Branch, recorded = "43", "feat/43", filepath.Join(root, ".worktrees", "43")
				want = "worktree absent"
			case "unbound checkout":
				recorded = ""
				want = "worktree location unverified"
			case "other machine":
				run.MachineID = "assigned-machine"
				wantCode, want = 1, "run cancel on the assigned machine"
			case "wrong config":
				wantCode, want = 1, "differs from the recorded checkout"
			case "open PR", "open PR on another machine":
				if scenario == "open PR on another machine" {
					run.MachineID = "assigned-machine"
				}
				result.Out = `[[{"number":48,"state":"open","head":{"ref":"feat/42","repo":{"full_name":"o/r"}},"base":{"ref":"main"}}]]`
				wantCode, want = 2, "work PR #48 is open"
			case "unreadable":
				result = gh.Result{Code: 1}
				wantCode, want = 1, "could not verify the work PR"
			}
			g.EXPECT().Run([]string{"api", "-X", "GET", "repos/o/r/pulls", "--hostname", gh.ResidualHost, "--paginate", "--slurp",
				"-f", "state=all", "-f", "head=o:" + run.Branch, "-f", "per_page=100"}).Return(result).Once()
			db.EXPECT().CommandCancel(testRunID, "operator", "stopped", mock.Anything).
				RunAndReturn(func(_, _, _ string, verify func(*store.PMRun, string) (*int, error)) error {
					pr, err := verify(run, recorded)
					require.Equal(t, run.PRNumber, pr)
					return err
				}).Once()
			code, out, errout := runOwner(t, "cancel", args, d)
			require.Equal(t, wantCode, code, errout)
			if wantCode == 0 {
				require.Contains(t, out, want)
				require.Contains(t, out, "cancelled by operator")
				if scenario == "unbound checkout" {
					require.NotContains(t, out, tree)
					require.NotContains(t, out, "worktree absent")
				}
				require.Equal(t, 1, strings.Count(out, "\n"))
				require.Empty(t, errout)
			} else {
				require.Empty(t, out)
				require.Contains(t, errout, want)
			}
		})
	}
	require.FileExists(t, filepath.Join(tree, "local.txt"))
	git(main, "show-ref", "--verify", "refs/heads/feat/42")
}
