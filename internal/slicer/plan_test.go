package slicer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func fixtureSlice(title, path string, dependencies ...any) *pyjson.Object {
	if dependencies == nil {
		dependencies = []any{}
	}
	return pyjson.O(
		"title", title, "goal", "Deliver a reviewable implementation",
		"touched_paths", []any{path}, "in_scope", []any{"Implement the behavior"},
		"out_of_scope", []any{"Other features"}, "done_when", []any{"New behavior works"},
		"not_done_if", []any{"The existing behavior regresses"},
		"required_verification", []any{"go test ./app"}, "depends_on", dependencies,
	)
}

func TestValidatePlan(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		value       any
		message     string
	}{
		{"title", "title", "[app]", "title"},
		{"unknown field", "ready", true, "invalid slice plan schema"},
		{"empty goal", "goal", "   ", "goal"},
		{"policy investigation", "title", "[pm] Clarify requirements", "implementation change"},
		{"specification research", "in_scope", []any{"Investigate the specification"}, "implementation change"},
		{"empty target list", "touched_paths", []any{}, "touched_paths"},
		{"parent traversal", "touched_paths", []any{"app/../main.go"}, "invalid touched path"},
		{"absolute path", "touched_paths", []any{"/main.go"}, "invalid touched path"},
		{"Windows path", "touched_paths", []any{"C:/main.go"}, "invalid touched path"},
		{"Git metadata", "touched_paths", []any{".git/config"}, "invalid touched path"},
		{"invalid scope", "in_scope", []any{nil}, "in_scope"},
		{"missing verification", "required_verification", []any{}, "required_verification"},
		{"blank verification", "required_verification", []any{" "}, "required_verification"},
		{"artifact pointer", "required_verification", []any{"Run cat `tmp/verification.log`"}, "concrete worktree"},
		{"GitHub REST Actions results", "required_verification", []any{"Run gh api repos/owner/repo/actions/workflows/build.yml/runs"}, "concrete worktree"},
		{"GitHub GraphQL results", "required_verification", []any{"Run gh api graphql -f query=checks"}, "concrete worktree"},
		{"vague manual procedure", "required_verification", []any{"Verify that everything works"}, "concrete worktree"},
		{"vague manual outcome", "required_verification", []any{"Check the CLI output after running slice => Expect it works"}, "concrete worktree"},
		{"CI claim", "required_verification", []any{"Verify that CI passes"}, "concrete worktree"},
		{"generic verification", "required_verification", []any{"Run tests"}, "concrete worktree"},
		{"vague prose", "required_verification", []any{"Looks good"}, "concrete worktree"},
		{"incomplete merge check", "before_merge_checks", []any{pyjson.O("check", "Verify staging deployment", "owner", "Engineer")}, "owner and timing"},
		{"null merge checks", "before_merge_checks", nil, "must be an array"},
		{"null dependencies", "depends_on", nil, "must be an array"},
		{"invalid dependency index", "depends_on", []any{1}, "invalid dependency"},
		{"self dependency", "depends_on", []any{0}, "invalid dependency"},
		{"unknown dependency key", "depends_on", []any{"missing"}, "invalid dependency"},
		{"null dependency element", "depends_on", []any{nil}, "invalid dependency"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixtureSlice("[app] Add behavior", "app/main.go")
			s.Set(tc.field, tc.value)
			_, err := validatePlan(pyjson.O("slices", []any{s}), 3, false)
			require.ErrorContains(t, err, tc.message)
		})
	}
}

func TestPlanGraph(t *testing.T) {
	root := fixtureSlice("[app] Add behavior", "app/main.go")
	root.Set("key", "base")
	middle := fixtureSlice("[app] Expose behavior", "app", "base")
	last := fixtureSlice("[app] Finish behavior", "app/main.go", 2)
	unrelated := fixtureSlice("[docs] Describe behavior", "docs/guide.md")

	input := pyjson.O("slices", []any{last, root, middle, unrelated})
	ordered, err := validatePlan(input, 4, false)
	require.NoError(t, err)
	require.Len(t, ordered.Slices, 4)
	require.Equal(t, root.Get("title"), ordered.Slices[0].Title)
	require.Equal(t, middle.Get("title"), ordered.Slices[1].Title)
	require.Equal(t, last.Get("title"), ordered.Slices[2].Title)
	require.Equal(t, []int{0}, ordered.Slices[1].dependencies)
	require.Equal(t, []int{1}, ordered.Slices[2].dependencies)
	require.Equal(t, unrelated.Get("title"), ordered.Slices[3].Title)

	_, err = validatePlan(input, 3, false)
	require.ErrorContains(t, err, "expected 1–3")
	_, err = validatePlan(pyjson.O("slices", []any{}), 5, false)
	require.ErrorContains(t, err, "expected 1–5")

	root.Set("depends_on", []any{0})
	_, err = validatePlan(input, 4, false)
	require.ErrorContains(t, err, "dependency cycle")
	root.Set("depends_on", []any{})
	middle.Set("depends_on", []any{})
	_, err = validatePlan(input, 4, false)
	require.ErrorContains(t, err, "overlapping touched_paths")
}

func TestIssueCreationArguments(t *testing.T) {
	require.NoError(t, checkCreateArgs([]string{"--repo=owner/repo", "--title=[cli] --label=status:ready", "--body-file=-"}))
	for _, args := range [][]string{
		{"--label", "status:ready"},
		{"--label=status:blocked"},
		{"--label=bug,attention:conflict"},
		{"-l=Attention:review"},
	} {
		require.Error(t, checkCreateArgs(args))
	}
}

func TestAssessmentDoesNotBecomeImplementationByNamingFiles(t *testing.T) {
	s := fixtureSlice("[pm] Assess the retry policy", "app/retry.go")
	s.Set("goal", "Assess the retry policy and recommend an option")
	s.Set("in_scope", []any{"Inspect app/retry.go", "Record the recommendation in the issue comment"})
	s.Set("done_when", []any{"A decision is recorded in the issue comment"})
	_, err := validatePlan(pyjson.O("slices", []any{s}), 3, false)
	require.ErrorContains(t, err, "implementation change")
}

func TestWorktreeManualVerification(t *testing.T) {
	s := fixtureSlice("[app] Add behavior", "app/main.go")
	s.Set("required_verification", []any{"Check CLI stdout after submitting a fixture goal => Expect one issue contract"})
	_, err := validatePlan(pyjson.O("slices", []any{s}), 3, false)
	require.NoError(t, err)
}

func TestCaseInsensitiveOverlap(t *testing.T) {
	first := fixtureSlice("[app] Add behavior", "app/Main.go")
	second := fixtureSlice("[app] Extend behavior", "APP/main.go")
	input := pyjson.O("slices", []any{first, second})
	_, err := validatePlan(input, 3, false)
	require.NoError(t, err)
	_, err = validatePlan(input, 3, true)
	require.ErrorContains(t, err, "overlapping touched_paths")

	second.Set("touched_paths", []any{"APP"})
	_, err = validatePlan(input, 3, true)
	require.ErrorContains(t, err, "overlapping touched_paths")
	second.Set("depends_on", []any{0})
	_, err = validatePlan(input, 3, true)
	require.NoError(t, err)
}
