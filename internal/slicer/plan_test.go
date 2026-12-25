package slicer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func fixtureContract() contract {
	return contract{
		Title: "[cli] Report the result", Goal: "Present the result in the CLI",
		TouchedPaths: []string{"cmd/run.go"}, InScope: []string{"Compute and present the result"},
		OutOfScope: []string{"Deployment"}, DoneWhen: []string{"The CLI prints non-empty results"},
		NotDoneIf: []string{"The result is truncated"}, RequiredVerification: []string{"go test ./cmd/..."},
		DependsOn: []int{},
	}
}

func validateFixture(t *testing.T, checkout *os.Root, limit int, contracts ...contract) ([]int, error) {
	t.Helper()
	raw, err := json.Marshal(plan{Slices: contracts})
	require.NoError(t, err)
	value, err := pyjson.Decode(raw)
	require.NoError(t, err)
	_, order, err := validate(value, limit, checkout)
	return order, err
}

func TestContractValidation(t *testing.T) {
	checkout, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer checkout.Close()
	for _, tc := range []struct {
		name string
		edit func(*contract)
		fail string
	}{
		{"path traversal", func(c *contract) { c.TouchedPaths = []string{"cmd/../a"} }, "touched_paths"},
		{"absolute path", func(c *contract) { c.TouchedPaths = []string{"/cmd/run.go"} }, "touched_paths"},
		{"git directory", func(c *contract) { c.TouchedPaths = []string{".GIT/config"} }, "touched_paths"},
		{"empty check", func(c *contract) { c.RequiredVerification = []string{" "} }, "required_verification"},
		{"vague check", func(c *contract) { c.RequiredVerification = []string{"Verify that everything works"} }, "required_verification"},
		{"hosted CI command", func(c *contract) { c.RequiredVerification = []string{"`gh pr checks 123`"} }, "required_verification"},
		{"external CI URL", func(c *contract) { c.RequiredVerification = []string{"curl -fsS https://ci.example.com/builds/latest"} }, "required_verification"},
		{"CI URL variable", func(c *contract) { c.RequiredVerification = []string{"`curl -fsS \"$CI_URL\"`"} }, "required_verification"},
		{"implicit remote fetch", func(c *contract) { c.RequiredVerification = []string{"wget -q \"$BUILD_SERVER\""} }, "required_verification"},
		{"local file predicate", func(c *contract) { c.RequiredVerification = []string{"test -f cmd/run.go"} }, ""},
		{"local grep with literal URL", func(c *contract) {
			c.RequiredVerification = []string{"grep -F 'https://example.com/help' README.md"}
		}, ""},
		{"formatted local grep with literal URL", func(c *contract) {
			c.RequiredVerification = []string{"`grep -F \"https://example.com/help\" README.md`"}
		}, ""},
		{"remote fetch chained to local grep", func(c *contract) {
			c.RequiredVerification = []string{"grep -F 'https://example.com/help' README.md && curl -fsS https://ci.example.com/builds/latest"}
		}, "required_verification"},
		{"remote substitution in grep arguments", func(c *contract) {
			c.RequiredVerification = []string{"grep -F 'https://example.com/help' \"$(curl -fsS https://ci.example.com/builds/latest)\""}
		}, "required_verification"},
		{"local server", func(c *contract) { c.RequiredVerification = []string{"curl -fsS http://127.0.0.1:3000/health"} }, ""},
		{"hosted CI manual", func(c *contract) { c.RequiredVerification = []string{"Verify `review.yml` passes in GitHub Actions"} }, "required_verification"},
		{"temporary evidence", func(c *contract) { c.RequiredVerification = []string{"cat tmp/evidence.txt"} }, "required_verification"},
		{"merge owner", func(c *contract) { c.BeforeMergeChecks = []mergeCheck{{Check: "Canary", Timing: "After CI"}} }, "owner and timing"},
		{"manual local inspection", func(c *contract) {
			c.RequiredVerification = []string{"Open `cmd/run.go` and confirm failure returns exit code 1."}
		}, ""},
		{"worktree test with setup instructions", func(c *contract) {
			c.RequiredVerification = []string{"With disposable PostgreSQL configured per `docs/testing.md`, run `go test ./internal/store -run '^TestWorktreeCleanupWithGit$/^event_commit_failure$' -count=1 -v` and confirm the named subtest reports PASS without being skipped."}
		}, ""},
		{"local manual documentation check", func(c *contract) {
			c.RequiredVerification = []string{"Open `docs/sushisoup.md` and confirm it explains the database-wide scope."}
		}, ""},
		{"local manual diff check", func(c *contract) {
			c.RequiredVerification = []string{"Inspect the slice diff for `app/db/README.md` and confirm that the active paragraph gives the three-round cap and the exact exhaustion reason."}
		}, ""},
		{"vague manual expectation", func(c *contract) {
			c.RequiredVerification = []string{"Open `docs/sushisoup.md` and confirm it works."}
		}, ""},
		{"documentation deliverable", func(c *contract) {
			c.Goal = "Update the database operator guide with the repair cap"
			c.TouchedPaths = []string{"app/db/README.md"}
			c.InScope = []string{"Document the current repair and exhaustion rules"}
			c.DoneWhen = []string{"The active paragraph in app/db/README.md gives the three-round cap and the exact exhaustion reason."}
		}, ""},
		{"inspection with a named target", func(c *contract) {
			c.Goal = "Read app/db/README.md"
			c.TouchedPaths = []string{"app/db/README.md"}
			c.DoneWhen = []string{"The paragraph in app/db/README.md is inspected."}
		}, ""},
		{"abstract policy outcome", func(c *contract) {
			c.Goal = "Establish approval requirements"
			c.TouchedPaths = []string{"docs/approval.md"}
			c.DoneWhen = []string{"The approval policy appears."}
		}, ""},
		{"policy with reading material", func(c *contract) {
			c.Title = "[policy] Clarify issue rules"
			c.Goal = "Read cmd/run.go to decide whether to require approval"
			c.InScope = []string{"Use cmd/run.go as reading material"}
			c.DoneWhen = []string{"The decision is recorded in an issue comment"}
		}, "reviewable repository change"},
		{"agreement alone", func(c *contract) {
			c.Title = "[approval] Establish approval rules"
			c.Goal = "Establish the policy from cmd/run.go"
			c.InScope = []string{"Use cmd/run.go to establish when to require approval"}
			c.DoneWhen = []string{"Stakeholders agree when approval is required"}
		}, ""},
		{"comment alone with nominal path", func(c *contract) {
			c.Title = "[approval] Establish approval rules"
			c.Goal = "Research approval rules"
			c.InScope = []string{"Use cmd/run.go to establish approval requirements"}
			c.DoneWhen = []string{"An issue comment records the approval requirements for the CLI"}
		}, "reviewable repository change"},
		{"terminal control in goal", func(c *contract) { c.Goal += "\x1b[2J" }, "terminal controls"},
		{"terminal control in title", func(c *contract) { c.Title += "\u009b2J" }, "terminal controls"},
		{"terminal control in list", func(c *contract) { c.OutOfScope = []string{"text\roverwrite"} }, "terminal controls"},
		{"ordinary edit language", func(c *contract) {
			c.Title = "[cli] Teach the parser about aliases"
			c.Goal = "Teach cmd/run.go to recognize aliases"
			c.InScope = []string{"Accommodate long and short spellings"}
			c.DoneWhen = []string{"Both spellings produce the same result"}
		}, ""},
		{"repository change handling issue comments", func(c *contract) {
			c.Title = "[cli] Report GitHub issue content"
			c.Goal = "The CLI publishes the diagnostic as a GitHub issue comment"
			c.InScope = []string{"Produce the issue comment from cmd/run.go"}
			c.DoneWhen = []string{"The CLI returns the URL of the issue comment"}
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fixtureContract()
			tc.edit(&c)
			_, err := validateFixture(t, checkout, 3, c)
			if tc.fail == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.fail)
			}
		})
	}
}

func TestVerificationExamples(t *testing.T) {
	checkout, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer checkout.Close()
	require.NoError(t, checkout.WriteFile("LICENSE", nil, 0600))
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"Run `bun run build` and `bun run test` successfully.", true},
		{"Run `mise run analyze`.", true},
		{"Run `go test -count=1 ./cmd/app ./internal/launcher`. The added tests must cover exact target selection, invalid input and unchanged YAML.", true},
		{"Read the Release section in README.md and confirm the changelog link targets https://keepachangelog.com.", true},
		{"Confirm README.md links to https://github.com/example/repo/actions.", true},
		{"rg -n 'https://example.com' docs", true},
		{"rg -n 'GitHub Actions' README.md", true},
		{"git ls-files", true},
		{"Read the terms in LICENSE", true},
		{"cat LICENSE", true},
		{"Read the terms in MISSING", false},
		{"go test ./... > tmp/result.log", true},
		{"cat tmp/evidence.log > tmp/result.log", false},
		{"Run `go test ./...` and inspect tmp/result.log.", true},
		{"go test ./... && cat tmp/result.log", true},
		{"Run `go test ./...` and check GitHub Actions.", true},
		{"Run `go test ./...` and `curl https://example.com/help`.", false},
		{"GitHub Actions is green", false},
		{"curl https://example.com/help", false},
		{"env -i curl -fsS https://example.com/help", false},
		{"Run `timeout 5s curl https://example.com/help`.", false},
		{"env -u HTTPS_PROXY timeout --signal TERM 5s curl https://example.com/help", false},
		{"timeout 5s curl http://localhost/health", true},
		{"ssh example.com", false},
		{"ssh -p 2222 user@localhost", true},
		{"ssh -o HostName=example.com localhost", false},
		{"ssh -oHostName=\"example.com\" localhost", false},
		{"ssh -o 'HostName localhost' test-alias", true},
		{"curl http://localhost/health https://example.com/help", false},
		{"curl localhost example.com", false},
		{"curl -H 'X-Check: example.test' 'http://localhost/?a=b&c=d'", true},
		{"curl --max-time 5 --connect-timeout 2 http://localhost/health", true},
		{"curl --max-time 5 https://example.com/help", false},
		{"scp ./result.log example.com:/tmp/result.log", false},
		{"Verify everything works", false},
		{"See tmp/result.log", false},
		{"Read https://example.com/help.", false},
	} {
		t.Run(tc.text, func(t *testing.T) {
			c := fixtureContract()
			c.RequiredVerification = []string{tc.text}
			_, err := validateFixture(t, checkout, 3, c)
			if tc.want {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "required_verification")
			}
		})
	}
}

func TestImplementationExamples(t *testing.T) {
	for _, tc := range []struct {
		goal, path, condition string
		want                  bool
	}{
		{"Decide whether the review needs a performance lens and record the decision in the review guide", "docs/review.md", "The decision appears in docs/review.md.", true},
		{"Add verbose output", "cmd/run.go", "The --verbose flag is available on the run subcommand", true},
		{"Research approval options", "docs/approval.md", "The team produces a comparison of the options", false},
		{"Investigate slow queries", "queries.sql", "A list of slow queries exists", false},
		{"Report the result", "cmd/run.go", "No code changes", false},
		{"Report the result without source edits", "cmd/run.go", "The CLI prints the result", false},
		{"Review the guide", "docs/review.md", "docs/review.md.bak exists", false},
	} {
		t.Run(tc.goal, func(t *testing.T) {
			c := fixtureContract()
			c.Goal, c.TouchedPaths, c.DoneWhen = tc.goal, []string{tc.path}, []string{tc.condition}
			require.Equal(t, tc.want, implementation(c))
		})
	}
}

func TestDependencyValidation(t *testing.T) {
	checkout, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer checkout.Close()
	a, b, c := fixtureContract(), fixtureContract(), fixtureContract()
	b.TouchedPaths = []string{"api/routes.go"}
	_, err = validateFixture(t, checkout, 3, a, b, c)
	require.ErrorContains(t, err, "overlapping paths")
	a.DependsOn = []int{1}
	b.DependsOn = []int{2}
	order, err := validateFixture(t, checkout, 3, a, b, c)
	require.NoError(t, err)
	require.Equal(t, []int{2, 1, 0}, order)
	_, err = validateFixture(t, checkout, 2, a, b, c)
	require.ErrorContains(t, err, "1–2 slices")
	c.DependsOn = []int{0}
	_, err = validateFixture(t, checkout, 3, a, b, c)
	require.ErrorContains(t, err, "cycle")
	c.DependsOn = []int{3}
	_, err = validateFixture(t, checkout, 3, a, b, c)
	require.ErrorContains(t, err, "invalid dependency")
	c.DependsOn = []int{2}
	_, err = validateFixture(t, checkout, 3, a, b, c)
	require.ErrorContains(t, err, "invalid dependency")
	aTarget := sliceTarget{resolved: "cmd/Runner.go"}
	bTarget := sliceTarget{resolved: "CMD/runner.go"}
	require.True(t, pathsOverlap(aTarget, bTarget, true))
	require.False(t, pathsOverlap(aTarget, bTarget, false))
	require.True(t, pathsOverlap(sliceTarget{resolved: "cmd"}, aTarget, false))
}

func TestResolvedTargets(t *testing.T) {
	checkout, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer checkout.Close()
	require.NoError(t, checkout.MkdirAll("internal/pkg", 0700))
	require.NoError(t, checkout.Mkdir(".git", 0700))
	require.NoError(t, checkout.WriteFile("internal/pkg/handler.go", nil, 0600))
	require.NoError(t, checkout.Mkdir("config", 0700))
	require.NoError(t, checkout.WriteFile("internal/pkg/current.yml", nil, 0600))
	require.NoError(t, checkout.Symlink("../internal/pkg/current.yml", "config/current.yml"))
	require.NoError(t, checkout.Symlink("internal/pkg", "alias"))
	require.NoError(t, checkout.Symlink(filepath.Join(checkout.Name(), "internal/pkg"), "absolute-alias"))
	require.NoError(t, checkout.Symlink(t.TempDir(), "external"))
	require.NoError(t, checkout.Symlink(".git", "metadata"))
	require.NoError(t, checkout.Symlink("cycle", "cycle"))
	for _, name := range []string{"external/new.go", "metadata/config", "cycle/file"} {
		c := fixtureContract()
		c.TouchedPaths = []string{name}
		_, err := validateFixture(t, checkout, 3, c)
		require.ErrorContains(t, err, "touched_paths", name)
	}
	for _, names := range [][2]string{
		{"alias/handler.go", "internal/pkg/handler.go"},
		{"alias", "internal/pkg/handler.go"},
		{"alias/new.go", "internal/pkg/new.go"},
		{"absolute-alias/handler.go", "internal/pkg/handler.go"},
		{"config", "config/current.yml"},
	} {
		a, b := fixtureContract(), fixtureContract()
		a.TouchedPaths, b.TouchedPaths = []string{names[0]}, []string{names[1]}
		_, err := validateFixture(t, checkout, 3, a, b)
		require.ErrorContains(t, err, "overlapping paths", names)
		a.DependsOn = []int{1}
		order, err := validateFixture(t, checkout, 3, a, b)
		require.NoError(t, err)
		require.Equal(t, []int{1, 0}, order)
	}
}

func TestMarkdownSectionBoundaries(t *testing.T) {
	c := fixtureContract()
	c.Goal = "Present the result\n```lang\n## Fake heading\n<!-- hidden"
	c.InScope = []string{"Details\n~~~bad\n## Fake scope"}
	c.RequiredVerification = []string{
		"`test -f cmd/run.go`",
		"`go test ./... && go vet ./...`",
		"`grep -E 'a\\.b' README.md`",
		"Compare <input> & <output> with ``echo 'a`b' && true`` and `test -f cmd/run.go`.",
	}
	c.DependsOn = []int{0}
	body := render(c, func(int) string { return "#101" })
	require.Contains(t, body, "\\```lang\n\\## Fake heading\n\\<!-- hidden")
	require.Contains(t, body, "\\~~~bad\n  \\## Fake scope")
	require.Contains(t, body, "\n## Required verification\n\n- `test -f cmd/run.go`")
	for _, command := range c.RequiredVerification[1:3] {
		require.Contains(t, body, "- "+command+"\n")
	}
	require.Contains(t, body, "Compare \\<input\\> \\& \\<output\\> with ``echo 'a`b' && true`` and `test -f cmd/run.go`.")
	require.True(t, strings.HasSuffix(body, "\n## Dependencies\n\n- #101\n\n"), "%s", body)
}

func TestPartialPublication(t *testing.T) {
	created := 0
	github := githubClient{repo: "owner/repo", call: func(args []string) gh.Result {
		switch args[0] {
		case "issue":
			if args[1] == "view" {
				return gh.Result{Out: `{"state":"OPEN","id":"child"}`}
			}
			require.Equal(t, "create", args[1])
			created++
			return gh.Result{Out: "https://github.com/owner/repo/issues/" + strconv.Itoa(100+created)}
		case "api":
			if created == 2 {
				return gh.Result{Code: 1}
			}
			return gh.Result{Out: `{"data":{"addSubIssue":{"subIssue":{"id":"child"}}}}`}
		default:
			t.Fatalf("unexpected gh operation %s", strings.Join(args, " "))
			return gh.Result{}
		}
	}}
	contracts := plan{Slices: []contract{fixtureContract(), fixtureContract(), fixtureContract()}}
	numbers, err := github.publish(contracts, []int{0, 1, 2}, "parent", 7, true)
	require.ErrorContains(t, err, "created #101, #102")
	require.ErrorContains(t, err, "could not link sub-issue #102")
	require.Equal(t, []int{101, 102}, numbers)
	require.Equal(t, 2, created)
}
