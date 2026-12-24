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
		{"hosted CI manual", func(c *contract) { c.RequiredVerification = []string{"Verify `review.yml` passes in GitHub Actions"} }, "required_verification"},
		{"temporary evidence", func(c *contract) { c.RequiredVerification = []string{"cat tmp/evidence.txt"} }, "required_verification"},
		{"merge owner", func(c *contract) { c.BeforeMergeChecks = []mergeCheck{{Check: "Canary", Timing: "After CI"}} }, "owner and timing"},
		{"manual local inspection", func(c *contract) {
			c.RequiredVerification = []string{"Open `cmd/run.go` and confirm failure returns exit code 1."}
		}, ""},
		{"policy with reading material", func(c *contract) {
			c.Title = "[policy] Clarify issue rules"
			c.Goal = "Read cmd/run.go to decide whether to require approval"
			c.InScope = []string{"Use cmd/run.go as reading material"}
			c.DoneWhen = []string{"The decision is recorded in an issue comment"}
		}, "reviewable repository change"},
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
	require.True(t, pathsOverlap("cmd/Runner.go", "CMD/runner.go", true, checkout))
	require.False(t, pathsOverlap("cmd/Runner.go", "CMD/runner.go", false, checkout))
	require.True(t, pathsOverlap("cmd", "cmd/runner.go", false, checkout))
	// Existing spellings resolving to the same filesystem entry conflict.
	require.NoError(t, os.WriteFile(filepath.Join(checkout.Name(), "runner.go"), nil, 0600))
	require.NoError(t, os.Symlink("runner.go", filepath.Join(checkout.Name(), "alias.go")))
	require.True(t, pathsOverlap("runner.go", "alias.go", false, checkout))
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
