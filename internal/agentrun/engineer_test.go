package agentrun

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

const engineerStep = "4bc248c1-2bf1-420e-b4c5-6b3b7c93d827"
const engineerGeneration = "07a3ec07-d158-4c59-b349-37c6a20b94da"

func engineerArguments() []string {
	return []string{"--repo", "o/r", "--issue", "1", "--step", engineerStep, "--generation", engineerGeneration, "--base-sha", strings.Repeat("a", 40), "--head-sha", strings.Repeat("b", 40), "--result-kind", "candidate", "--verification-evidence", `{"commands":["fixture check"],"outcomes":["passed"]}`}
}

func TestEngineerResolvesCurrentHeadWithFilePATH(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "bin")
	require.NoError(t, os.Mkdir(bin, 0700))
	envFile := filepath.Join(home, "env")
	require.NoError(t, os.WriteFile(envFile, []byte("PATH=\"$HOME/bin\"\nSUSHISOUP_DATABASE_URL=secret-sentinel\n"), 0600))
	head := strings.Repeat("c", 40)
	fakeGit := `#!/bin/sh
[ "$1" = -C ] &&
[ "$3 $4 $5 $# " = "rev-parse --verify HEAD 5 " ] &&
[ "${SUSHISOUP_DATABASE_URL+x}" = "" ] || exit 99
printf '%s\n' '` + head + "'\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(fakeGit), 0700))
	env, err := runtimeenv.Resolve(os.Getwd, []string{"HOME=" + home, runtimeenv.FileKey + "=" + envFile}, nil)
	require.NoError(t, err)
	for _, kind := range []string{"candidate", "blocked"} {
		t.Run(kind, func(t *testing.T) {
			db, d := ownerDB(t, false)
			d.Git, d.Environment = "git", env.Child()
			args := engineerArguments()
			args[11], args[13] = store.CurrentEngineerHead, kind
			if kind == "blocked" {
				args = append(args, "--summary", "fixture blocker")
			}
			db.EXPECT().SubmitEngineer(mock.MatchedBy(func(a store.EngineerReport) bool {
				return a.Head == head && a.Kind == kind
			}), true).Return(fixtureRow[store.EngineerAcknowledgment](t, pyjson.O("result_kind", kind, "submission_id", "accepted")), false, nil).Once()
			code, out, errout := runOwner(t, "engineer-result", args, d)
			require.Zero(t, code, errout)
			require.Empty(t, errout)
			require.Contains(t, out, `"acknowledged": true`)
		})
	}
}

type engineerFixture struct {
	tree, base, head string
	db               *MockStore
	d                Dependencies
	o                options
	run, step        *pyjson.Object
}

func (f *engineerFixture) git(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command(f.d.Git, append([]string{"-C", f.tree}, args...)...)
	cmd.Env = f.d.Environment
	raw, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, raw)
	return strings.TrimSpace(string(raw))
}
func (f *engineerFixture) write(t *testing.T, name, text string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(f.tree, name), []byte(text), 0600))
}
func newEngineerFixture(t *testing.T) *engineerFixture {
	t.Helper()
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	tree, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	f := &engineerFixture{tree: tree, db: newSelectedStore(t), d: Dependencies{Git: git, Environment: []string{"PATH=/usr/bin:/bin", "HOME=" + tree, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.test", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.test"}}}
	f.git(t, "init", "--quiet", "-b", "main")
	f.write(t, ".gitignore", "tmp/\n")
	f.write(t, "content", "Fixture base content\n")
	f.git(t, "add", ".")
	f.git(t, "commit", "--quiet", "-m", "base")
	f.base = f.git(t, "rev-parse", "HEAD")
	f.git(t, "update-ref", "refs/remotes/origin/main", f.base)
	f.git(t, "checkout", "--quiet", "-b", "feat/1")
	f.git(t, "remote", "add", "origin", "https://github.com/o/r.git")
	f.write(t, "notes.md", "Document the fixture behavior.\n")
	f.git(t, "add", ".")
	f.git(t, "commit", "--quiet", "-m", "candidate")
	f.head = f.git(t, "rev-parse", "HEAD")
	f.o = options{values: map[string]string{}}
	args := engineerArguments()
	for i := 0; i < len(args); i += 2 {
		f.o.values[strings.TrimPrefix(args[i], "--")] = args[i+1]
	}
	f.o.values["base-sha"], f.o.values["head-sha"] = f.base, f.head
	assignment := pyjson.O("step_id", engineerStep, "generation", engineerGeneration, "base_sha", f.base, "review_execution_id", nil)
	f.run = pyjson.O("worktree_basename", filepath.Base(tree), "branch_name", "feat/1", "parent_branch", "main", "status", "engineering", "metadata", pyjson.O("orchestration_generation", engineerGeneration, "engineer_assignment", assignment))
	f.step = pyjson.O("input", pyjson.O("worktree", tree, "issue_contract", "Document the fixture behavior."), "step_kind", "planning", "state", "completed", "effect_state", "applied", "run_generation", engineerGeneration, "result", pyjson.O("action", "handoff_engineer"))
	return f
}
func (f *engineerFixture) reads(t *testing.T) {
	t.Helper()
	replay := f.db.EXPECT().SubmitEngineer(mock.MatchedBy(func(a store.EngineerReport) bool {
		return a.Repo == f.o.values["repo"] && a.Issue == 1 && a.Step == f.o.values["step"] && a.Generation == f.o.values["generation"] && a.Base == f.o.values["base-sha"] && a.Head == f.o.values["head-sha"] && a.Kind == f.o.values["result-kind"] && a.Input == nil
	}), true).Return(nil, false, nil).Once()
	run := f.db.EXPECT().ReadPMRun("selected-run").Return(fixtureRow[store.PMRun](t, f.run), nil).Once().NotBefore(replay)
	f.db.EXPECT().EngineerStep(f.o.values["step"]).Return(fixtureRow[store.PMStep](t, f.step), nil).Once().NotBefore(run)
}
func (f *engineerFixture) submission() store.EngineerReport {
	evidence := []byte(f.o.values["verification-evidence"])
	a := store.EngineerReport{RunID: "selected-run", Repo: f.o.values["repo"], Issue: 1, Step: engineerStep, Generation: engineerGeneration, Base: f.base, Head: f.o.values["head-sha"], Kind: "candidate", Evidence: evidence, Details: []byte("{}")}
	var err error
	a.IDs, err = identities(a)
	if err != nil {
		panic(err)
	}
	return a
}
func (f *engineerFixture) prepareReads(t *testing.T, a store.EngineerReport) {
	t.Helper()
	f.db.EXPECT().EngineerPlanning("selected-run", engineerGeneration, true).Return(fixtureRow[store.EngineerPlan](t, f.step), nil).Once()
	f.db.EXPECT().ReadPMRun("selected-run").Return(fixtureRow[store.PMRun](t, f.run), nil).Once()
	f.db.EXPECT().ReviewLatestCompleted("selected-run", a.IDs[3]).Return(nil, nil).Once()
	f.db.EXPECT().ReviewLineageStandard("selected-run").Return(false, nil).Once()
}
func (f *engineerFixture) anchor(t *testing.T, current *pyjson.Object) {
	t.Helper()
	tx := NewMockAnchorTx(t)
	standard, _ := reviewprotocol.Specification(reviewprotocol.Standard)
	light, _ := reviewprotocol.Specification(reviewprotocol.Lightweight)
	tx.EXPECT().ReviewOptions().Return(fixtureJSON(t, pyjson.O(reviewprotocol.Standard, standard, reviewprotocol.Lightweight, light)), nil).Once()
	tx.EXPECT().AnchorPrepared(fixtureRow[store.PMRun](t, current).RunID, mock.Anything, mock.Anything).Return(nil).Once()
	f.db.EXPECT().LockPMRun("selected-run", mock.Anything).RunAndReturn(func(_ string, fn func(AnchorTx, *store.PMRun) error) error {
		return fn(tx, fixtureRow[store.PMRun](t, current))
	}).Once()
}
func assertNoEngineerLocks(t *testing.T, f *engineerFixture) {
	t.Helper()
	for _, name := range []string{"HEAD.lock", "refs/heads/feat/1.lock"} {
		_, err := os.Stat(filepath.Join(f.tree, ".git", name))
		require.True(t, os.IsNotExist(err), "lock survived: %s", name)
	}
}

// app.engineer_result._submit_once/_locked_candidate_refs: fixed refusal messages replace the oracle.
func TestEngineerRefusals(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"wrong-worktree", "current directory is not the launcher's recorded Engineer worktree"},
		{"wrong-branch", "current branch does not match the Engineer assignment"},
		{"wrong-origin", "worktree origin does not match the assigned repository"},
		{"detached", "CalledProcessError"}, {"no-origin", "CalledProcessError"},
		{"base-not-ancestor", "submitted HEAD does not descend from the assignment base SHA"},
		{"dirty", "could not verify the assigned branch and committed worktree HEAD"},
		{"moved-head-before-lock", "submitted HEAD does not match the actual committed worktree HEAD"},
		{"no-contract", "the Engineer assignment has no durable issue contract; candidate NOT recorded"},
		{"unicode-branch", "assigned branch is not a valid Git ref"},
		{"reject-uppercase-step", "candidate coordinates do not match the current acknowledged assignment"},
		{"raw-uuid-braced-step", "candidate coordinates do not match the current acknowledged assignment"},
		{"raw-uuid-uppercase-generation", "candidate coordinates do not match the current acknowledged assignment"},
		{"raw-uuid-braced-generation", "candidate coordinates do not match the current acknowledged assignment"},
	} {
		name := "commands-engineer-" + tc.name
		if tc.name == "unicode-branch" {
			name = "commands-supervisor-unicode-branch"
		}
		t.Run(name, func(t *testing.T) {
			f := newEngineerFixture(t)
			switch tc.name {
			case "wrong-worktree":
				obj(f.step.Get("input")).Set("worktree", t.TempDir())
			case "wrong-branch":
				f.git(t, "branch", "-m", "other")
			case "wrong-origin":
				f.git(t, "remote", "set-url", "origin", "https://github.com/other/repo.git")
			case "detached":
				f.git(t, "checkout", "--quiet", "--detach")
			case "no-origin":
				f.git(t, "remote", "remove", "origin")
			case "base-not-ancestor", "moved-head-before-lock":
				f.git(t, "commit", "--quiet", "--allow-empty", "-m", "future")
				future := f.git(t, "rev-parse", "HEAD")
				f.git(t, "update-ref", "refs/heads/feat/1", f.head)
				if tc.name == "base-not-ancestor" {
					f.o.values["base-sha"] = future
				} else {
					// Move the real branch only after ancestry passed, before lockRefs rereads HEAD.
					wrapper := filepath.Join(t.TempDir(), "git")
					require.NoError(t, os.WriteFile(wrapper, []byte(`#!/bin/sh
"$OWNED_GIT" "$@" || exit $?
if [ "$3" = merge-base ] && [ "$4" = --is-ancestor ]; then
 "$OWNED_GIT" -C "$2" update-ref refs/heads/feat/1 "$OWNED_FUTURE"
fi
`), 0700))
					f.d.Environment = append(f.d.Environment, "OWNED_GIT="+f.d.Git, "OWNED_FUTURE="+future)
					f.d.Git = wrapper
				}
			case "dirty":
				f.write(t, "notes.md", "dirty\n")
			case "no-contract":
				obj(f.step.Get("input")).Delete("issue_contract")
				f.db.EXPECT().EngineerPlanning("selected-run", engineerGeneration, true).Return(fixtureRow[store.EngineerPlan](t, f.step), nil).Once()
			case "unicode-branch":
				f.git(t, "branch", "-m", "feat/uni\u3000code")
				f.run.Set("branch_name", "feat/uni\u3000code")
			case "reject-uppercase-step":
				f.o.values["step"] = strings.ToUpper(engineerStep)
			case "raw-uuid-braced-step":
				f.o.values["step"] = "{" + engineerStep + "}"
			case "raw-uuid-uppercase-generation":
				f.o.values["generation"] = strings.ToUpper(engineerGeneration)
			case "raw-uuid-braced-generation":
				f.o.values["generation"] = "{" + engineerGeneration + "}"
			}
			f.reads(t)
			rejected := tc.name != "detached" && tc.name != "no-origin"
			prefix := ""
			if rejected {
				var blocked *pyjson.Object
				if tc.name == "reject-uppercase-step" || strings.HasPrefix(tc.name, "raw-uuid-") {
					// The DB normalizes UUIDs, but notification comparisons use the raw argv.
					blocked = f.run.Copy()
					blocked.Set("status", "blocked")
					blocked.Set("block_reason", "Engineer report rejected: "+tc.reason)
					f.db.EXPECT().ReadPMRun("selected-run").Return(fixtureRow[store.PMRun](t, blocked), nil).Once()
					prefix = "Engineer report rejection durably recorded: status=blocked\n"
				}
				f.db.EXPECT().BlockEngineerRejection("selected-run", f.o.values["step"], f.o.values["generation"], tc.reason).Return(fixtureRow[store.PMRun](t, blocked), nil).Once()
			}
			f.db.EXPECT().Close().Once()
			f.d.Open = func(owner bool) (Store, error) { require.False(t, owner); return f.db, nil }
			f.d.GH = NewMockGitHub(t)
			f.d.Slack = NewMockSlack(t)
			f.d.Get = func(string) string { return "" }
			args := []string{}
			for k, v := range f.o.values {
				args = append(args, "--"+k, v)
			}
			var out, errout bytes.Buffer
			code := Run("engineer-result", args, f.tree, f.d, &out, &errout)
			require.Equal(t, 2, code)
			require.Empty(t, out.String())
			require.Equal(t, prefix+"ERROR: Engineer result NOT recorded: "+tc.reason+"\n", errout.String())
			assertNoEngineerLocks(t, f)
		})
	}
}

// app.engineer_result._submit_once: malformed JSON is rejected before replay/assignment/git.
func TestEngineerEvidenceSyntax(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"commands-engineer-reject-invalid-json", "{"},
		{"commands-engineer-argv-invalid-outside", string([]byte{255})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Dependencies{Open: func(bool) (Store, error) {
				t.Fatal("invalid evidence attempted to open the store")
				return nil, nil
			}}
			args := engineerArguments()
			args[len(args)-1] = tc.value
			code, out, errout := runOwner(t, "engineer-result", args, d)
			require.Equal(t, 2, code)
			require.Empty(t, out)
			require.Equal(t, "This format error did not change the run state; correct the arguments and resubmit if the assignment is still current.\nERROR: Engineer result NOT recorded: verification evidence must be valid JSON\n", errout)
		})
	}
}

// app.gh.github_remote_repository: acceptance literals for URL/scp normalization.
func TestEngineerOrigins(t *testing.T) {
	for i, tc := range []struct {
		remote, repo string
		ok           bool
	}{
		{"https://GitHub.com/contract/projector.git", "contract/projector", true},
		{"HTTPS://github.com/contract/projector.git", "contract/projector", true},
		{"https://github.com:/contract/projector.git", "contract/projector", true},
		{"https://github.com:443/contract/projector.git", "contract/projector", false},
		{"https://github.com:0/contract/projector.git", "contract/projector", false},
		{"https://github.com:٣/contract/projector.git", "contract/projector", false},
		{"https://user@github.com/contract/projector.git", "contract/projector", false},
		{"https://github.com/contract/projector.git?x=1", "contract/projector", false},
		{"https://github.com/contract/projector.git#f", "contract/projector", false},
		{"https://github.com/contract/projector/", "contract/projector", false},
		{"https://github.com/contract/p%72ojector.git", "contract/projector", false},
		{"https://github.com/contract\\projector.git", "contract/projector", false},
		{"ssh://Git@github.com/contract/projector.git", "contract/projector", false},
		{"git@GitHub.com:contract/projector.git", "contract/projector", false},
		{"http://github.com/contract/projector.git", "contract/projector", false},
		{"git://github.com/contract/projector.git", "contract/projector", false},
		{"https://github.com/contract/projector\u00a0.git", "contract/projector", false},
		{"git@github.com:contract/projector\u3000.git", "contract/projector", false},
		{"git@github.com:contract/projector\u00a0.git", "contract/projector", false},
		{"https://github.com/contract/projector\u3000.git", "contract/projector", false},
		{"git@github.com:contract/projector\v.git", "contract/projector", false},
		{"https://gİthub.com/contract/projector.git", "contract/projector", false},
		{"https://[github.com]/contract/projector.git", "contract/projector", false},
		{" \x01https://github.com/contract/projector.git", "contract/projector", true},
		{"https://github.com/contract/proj\tector.git", "contract/projector", true},
		{"https://github.com/contract/proj\rector.git", "contract/projector", true},
		{"https://github.com/contract/proj\nector.git", "contract/projector", true},
		{"https://github.com/contract/projector.git.git", "contract/projector.git", true},
	} {
		t.Run(fmt.Sprintf("commands-engineer-origin-%02d", i), func(t *testing.T) {
			f := newEngineerFixture(t)
			f.o.values["repo"] = tc.repo
			f.git(t, "remote", "set-url", "origin", tc.remote)
			f.reads(t)
			// A missing contract stops accepted origins at the next independent guard.
			reason := "worktree origin does not match the assigned repository"
			if tc.ok {
				reason = "the Engineer assignment has no durable issue contract; candidate NOT recorded"
				obj(f.step.Get("input")).Delete("issue_contract")
				f.db.EXPECT().EngineerPlanning("selected-run", engineerGeneration, true).Return(fixtureRow[store.EngineerPlan](t, f.step), nil).Once()
			}
			report, err := parseEngineerFixtureReport(f.o, 1)
			require.NoError(t, err)
			row, created, err := submitOnce(f.db, report, f.tree, f.d)
			require.EqualError(t, err, reason)
			require.Equal(t, "EngineerReportRejected", class(err))
			require.Nil(t, row)
			require.False(t, created)
			assertNoEngineerLocks(t, f)
		})
	}
}

// app.review_service._profile_snapshot and app.review_profiles.classify:
// frozen profile/reason literals replace the Python full-assessment oracle.
func TestEngineerProfiles(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		standard   bool
	}{
		{"capital-i-dot", "İnstall x\n", true}, {"small-i-dotless", "ınstall x\n", true}, {"long-s", "ſecurity\n", true}, {"kelvin", "toKen\n", true},
		{"word-after", "security日本\n", false}, {"word-before", "日本auth\n", false}, {"unicode-space", "access\u3000control\n", true},
		{"binary", "before\x00after\n", true}, {"crlf", "Plain words\r\n", false}, {"large-blob", strings.Repeat("x", 65537), true},
		{"four-files", "Plain words\n", true}, {"rename", "Plain words\n", true}, {"executable", "Plain words\n", true}, {"dot-path", "Plain words\n", true},
	} {
		t.Run("commands-engineer-profile-"+tc.name, func(t *testing.T) {
			f := newEngineerFixture(t)
			path := "notes.md"
			if tc.name == "dot-path" {
				path = ".notes.md"
			}
			f.write(t, path, tc.text)
			if tc.name == "four-files" {
				for _, name := range []string{"one.txt", "two.txt", "three.txt"} {
					f.write(t, name, "Extra fixture file\n")
				}
			}
			if tc.name == "rename" {
				f.git(t, "mv", "content", "renamed.txt")
			}
			if tc.name == "executable" {
				require.NoError(t, os.Chmod(filepath.Join(f.tree, path), 0755))
			}
			f.git(t, "add", ".")
			f.git(t, "commit", "--quiet", "-m", tc.name)
			f.o.values["head-sha"] = f.git(t, "rev-parse", "HEAD")
			a := f.submission()
			f.prepareReads(t, a)
			f.anchor(t, f.run)
			request, err := prepareCandidate(f.db, a, fixtureRow[store.PMRun](t, f.run), f.tree, f.d)
			require.NoError(t, err)
			assessment := obj(request.Get("profile_assessment"))
			profile, reason := "lightweight/v1", "hard checks passed; PM must establish low risk and sufficient evidence"
			if tc.standard {
				profile = "standard/v1"
				reason = "sensitive or unclassified changed content/context"
				switch tc.name {
				case "large-blob", "binary":
					reason = "complete cumulative and repair diffs unavailable"
				case "four-files":
					reason = "diff exceeds lightweight bounds or is not textual"
				case "rename", "executable", "dot-path":
					reason = "unsupported path, mode, rename/copy or object type"
				}
			}
			require.Equal(t, profile, assessment.Get("profile"))
			require.Equal(t, reason, assessment.Get("reason"))
			measurements := assessment.Get("measurements").([]any)
			if tc.name == "large-blob" || tc.name == "binary" {
				require.Empty(t, measurements)
			} else {
				require.Len(t, measurements, 2)
				for _, v := range measurements {
					m := obj(v)
					require.Equal(t, f.base, m.Get("base_sha"))
					require.Equal(t, a.Head, m.Get("head_sha"))
					// Independent Git output verifies the snapshot's bytes, digest and line/file counts.
					raw := exec.Command(f.d.Git, "-C", f.tree, "diff", "--no-ext-diff", "--no-textconv", "--no-color", f.base, a.Head, "--")
					raw.Env = f.d.Environment
					diff, e := raw.Output()
					require.NoError(t, e)
					// gittext.Text matches Python subprocess universal-newline normalization.
					diff = bytes.ReplaceAll(diff, []byte("\r\n"), []byte("\n"))
					diff = bytes.ReplaceAll(diff, []byte("\r"), []byte("\n"))
					require.Equal(t, len(diff), m.Get("bytes"))
					require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(diff)), m.Get("diff_sha256"))
					files, lines := 1, 1
					if tc.name == "dot-path" || tc.name == "rename" {
						files = 2
						if tc.name == "rename" {
							lines = 3
						} else {
							lines = 2
						}
					}
					if tc.name == "four-files" {
						files = 4
						lines = 4
					}
					if tc.name == "binary" {
						lines = 0
					}
					require.Equal(t, files, m.Get("files"))
					require.Equal(t, lines, m.Get("lines"))
				}
			}
			options := obj(request.Get("profile_options"))
			require.NotNil(t, options.Get("standard/v1"))
			require.Equal(t, !tc.standard, options.Get("lightweight/v1") != nil)
			path = filepath.Join(f.tree, "tmp/review-executions", a.IDs[3], "candidate.json")
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			decoded, err := pyjson.Decode(raw)
			require.NoError(t, err)
			require.True(t, pyjson.Equal(request, decoded))
		})
	}
}

// app.engineer_result.main/_submit_once: argparse forms, integer conversion and summary stripping.
func TestEngineerArgumentForms(t *testing.T) {
	for _, name := range []string{"commands-engineer-equals", "commands-engineer-repeated", "commands-engineer-summary-equals", "commands-engineer-summary-operand-0", "commands-engineer-summary-operand-1", "commands-engineer-summary-operand-2", "commands-engineer-summary-operand-3", "commands-supervisor-integer-spelling", "commands-supervisor-blank-summary"} {
		t.Run(name, func(t *testing.T) {
			args := engineerArguments()
			summary := ""
			hasSummary := false
			switch name {
			case "commands-engineer-equals":
				converted := []string{}
				for i := 0; i < len(args); i += 2 {
					converted = append(converted, args[i]+"="+args[i+1])
				}
				args = converted
			case "commands-engineer-repeated":
				args = append([]string{"--repo", "wrong/repo", "--issue", "2"}, args...)
			case "commands-engineer-summary-equals":
				args = append(args, "--summary=-x")
				summary = "-x"
				hasSummary = true
			case "commands-supervisor-integer-spelling":
				args[3] = " +0_1 "
			case "commands-supervisor-blank-summary":
				args = append(args, "--summary", "\u3000 ")
				hasSummary = true
			default:
				index := int(name[len(name)-1] - '0')
				summary = []string{"-1x", "-.5", "-", "contains space"}[index]
				args = append(args, "--summary", summary)
				hasSummary = true
			}
			db, d := ownerDB(t, false)
			d.GH = NewMockGitHub(t)
			d.Slack = NewMockSlack(t)
			db.EXPECT().SubmitEngineer(mock.MatchedBy(func(a store.EngineerReport) bool {
				evidence, _ := pyjson.Decode([]byte(`{"commands":["fixture check"],"outcomes":["passed"]}`))
				details := pyjson.O()
				if hasSummary {
					details.Set("summary", summary)
				}
				return a.Repo == "o/r" && a.Issue == 1 && a.Kind == "candidate" && a.Step == engineerStep && a.Generation == engineerGeneration && a.Base == strings.Repeat("a", 40) && a.Head == strings.Repeat("b", 40) && pyjson.Equal(evidence, fixtureDecode(a.Evidence)) && pyjson.Equal(details, fixtureDecode(a.Details))
			}), true).Return(fixtureRow[store.EngineerAcknowledgment](t, pyjson.O("result_kind", "candidate", "submission_id", "accepted", "payload_sha256", "digest")), false, nil).Once()
			code, out, errout := runOwner(t, "engineer-result", args, d)
			require.Zero(t, code)
			require.Empty(t, errout)
			require.Equal(t, "{\"acknowledged\": true, \"payload_sha256\": \"digest\", \"replayed\": true, \"result_kind\": \"candidate\", \"submission_id\": \"accepted\"}\n", out)
		})
	}
}

// app.review_service.prepare_review_input: no artifact may authorize an unanchored request.
func TestEngineerPreparationRefusals(t *testing.T) {
	for _, kind := range []string{"execution-file", "missing-anchor", "prepare-generation", "prepare-status"} {
		t.Run("commands-supervisor-"+kind, func(t *testing.T) {
			f := newEngineerFixture(t)
			a := f.submission()
			f.db.EXPECT().EngineerPlanning("selected-run", engineerGeneration, true).Return(fixtureRow[store.EngineerPlan](t, f.step), nil).Once()
			f.db.EXPECT().ReadPMRun("selected-run").Return(fixtureRow[store.PMRun](t, f.run), nil).Once()
			dir := filepath.Join(f.tree, "tmp/review-executions", a.IDs[3])
			require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0700))
			if kind == "execution-file" {
				require.NoError(t, os.WriteFile(dir, []byte("not a directory"), 0600))
			} else {
				f.db.EXPECT().ReviewLatestCompleted("selected-run", a.IDs[3]).Return(nil, nil).Once()
				f.db.EXPECT().ReviewLineageStandard("selected-run").Return(false, nil).Once()
				current := f.run.Copy()
				if kind == "prepare-generation" {
					meta := obj(f.run.Get("metadata")).Copy()
					meta.Set("orchestration_generation", "other")
					current.Set("metadata", meta)
				}
				if kind == "prepare-status" {
					current.Set("status", "cancelled")
				}
				if kind == "missing-anchor" {
					require.NoError(t, os.Mkdir(dir, 0700))
					require.NoError(t, os.WriteFile(filepath.Join(dir, "candidate.json"), []byte("{}\n"), 0600))
				}
				tx := NewMockAnchorTx(t) // No policy read or anchor write is allowed on any refusal.
				f.db.EXPECT().LockPMRun("selected-run", mock.Anything).RunAndReturn(func(_ string, fn func(AnchorTx, *store.PMRun) error) error {
					return fn(tx, fixtureRow[store.PMRun](t, current))
				}).Once()
			}
			request, err := prepareCandidate(f.db, a, fixtureRow[store.PMRun](t, f.run), f.tree, f.d)
			require.Nil(t, request)
			require.Error(t, err)
			if kind != "execution-file" {
				reason := "candidate preparation generation/status changed"
				if kind == "missing-anchor" {
					reason = "prepared candidate has no trusted policy snapshot"
				}
				require.EqualError(t, err, reason)
				require.Equal(t, "RuntimeError", class(err))
			} else {
				require.True(t, os.IsExist(err))
			}
			if kind != "missing-anchor" {
				_, err = os.Stat(filepath.Join(dir, "candidate.json"))
				require.Error(t, err)
			}
		})
	}
}

func TestEngineerWorktreeFallback(t *testing.T) {
	f := newEngineerFixture(t)
	planning := f.step.Copy()
	f.step = f.step.Copy()
	f.step.Set("step_kind", "fix_handoff")
	f.step.Set("input", pyjson.O())
	// Stop after resolving the fallback, to isolate this read from candidate submission.
	f.git(t, "branch", "-m", "other")
	f.reads(t)
	f.db.EXPECT().EngineerPlanning("selected-run", engineerGeneration, false).Return(fixtureRow[store.EngineerPlan](t, planning), nil).Once()
	report, err := parseEngineerFixtureReport(f.o, 1)
	require.NoError(t, err)
	_, created, err := submitOnce(f.db, report, f.tree, f.d)
	require.False(t, created)
	require.EqualError(t, err, "current branch does not match the Engineer assignment")
}

// Exercise the command handler with the same report validation as the store.
func TestEngineerMalformedArguments(t *testing.T) {
	for _, tc := range []struct{ name, key, value, reason string }{
		{"step", "step", "bad", "step and generation must be UUIDs"},
		{"generation", "generation", "bad", "step and generation must be UUIDs"},
		{"base", "base-sha", "bad", "base_sha must be a lowercase 40-64 character SHA"},
		{"head", "head-sha", "bad", "submitted_head_sha must be a lowercase 40-64 character SHA"},
		{"empty-evidence", "verification-evidence", "{}", "verification evidence must be a non-empty JSON object"},
		{"array-evidence", "verification-evidence", "[]", "verification evidence must be a non-empty JSON object"},
		{"summary", "result-kind", "blocked", "blocked submission requires a specific non-empty summary"},
		{"failure-summary", "result-kind", "failure", "failure submission requires a specific non-empty summary"},
		{"uncertainty-summary", "result-kind", "uncertainty", "uncertainty submission requires a specific non-empty summary"},
		{"serializable", "verification-evidence", `{"x":"\ud800"}`, "submission evidence must be JSON serializable"},
		{"invalid-utf8-summary", "summary", "fixture \xff", "submission evidence must be JSON serializable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(engineerArguments(), "--"+tc.key, tc.value)
			var out, errout bytes.Buffer
			code := Run("engineer-result", args, t.TempDir(), Dependencies{Open: func(bool) (Store, error) {
				t.Fatal("malformed report attempted to open the store")
				return nil, nil
			}}, &out, &errout)
			require.Equal(t, 2, code)
			require.Empty(t, out.String())
			require.Equal(t, "This format error did not change the run state; correct the arguments and resubmit if the assignment is still current.\nERROR: Engineer result NOT recorded: "+tc.reason+"\n", errout.String())
		})
	}
}

func TestEngineerInvalidResultKindThroughRun(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options []string
	}{
		{"separate", []string{"--result-kind", "other"}},
		{"equals", []string{"--result-kind=other"}},
		{"invalid-before-valid", []string{"--result-kind", "other", "--result-kind", "candidate"}},
		{"equals-invalid-before-valid", []string{"--result-kind=other", "--result-kind=candidate"}},
		{"valid-before-invalid", []string{"--result-kind=candidate", "--result-kind=unknown"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := engineerArguments()
			args = append(append(args[:12:12], args[14:]...), tc.options...)
			d := Dependencies{
				Open:  func(bool) (Store, error) { t.Fatal("malformed kind reached DB"); return nil, nil },
				GH:    NewMockGitHub(t),
				Slack: NewMockSlack(t),
			}
			var out, errout bytes.Buffer
			code := Run("engineer-result", args, t.TempDir(), d, &out, &errout)
			require.Equal(t, 2, code)
			require.Empty(t, out.String())
			require.Equal(t, "This format error did not change the run state; correct the arguments and resubmit if the assignment is still current.\nERROR: Engineer result NOT recorded: result kind must be candidate, blocked, failure, or uncertainty\n", errout.String())
		})
	}
}
