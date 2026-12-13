package config

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConfig(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{}`, "Config missing 'repositories' list"},
		{`{"repositories":[true]}`, "repositories[0] must be a mapping"},
		{`{"repositories":[{}]}`, "missing required field: full_name"},
		{`{"repositories":[{"full_name":"o/r","workspace_root":"/w","default_branch":"main","ci_fix_max_attempts":true}]}`, "ci_fix_max_attempts must be an integer >= 0"},
		{`{"repositories":[{"full_name":"o/r","workspace_root":"/w","default_branch":"main","review_backend":"tmux"}]}`, "retired"},
		{`{"repositories":[{"full_name":"o/r","workspace_root":"/w","default_branch":"main"},{"full_name":"o/disabled","workspace_root":"/w","default_branch":"main","enabled":false}]}`, ""},
	} {
		p := filepath.Join(t.TempDir(), "config.json")
		os.WriteFile(p, []byte(tc.body), 0600)
		repos, e := Load(p)
		if tc.want != "" {
			if e == nil || !strings.Contains(e.Error(), tc.want) {
				t.Fatalf("error=%v want=%s", e, tc.want)
			}
		} else if e != nil || len(repos) != 1 || repos[0] != "o/r" {
			t.Fatalf("%v %v", repos, e)
		}
	}
}
func writeConfig(t *testing.T, extension, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config"+extension)
	require.NoError(t, os.WriteFile(path, []byte(body), 0600))
	return path
}

func TestUnsupportedExtension(t *testing.T) {
	path := writeConfig(t, ".txt", "{}")
	_, err := Load(path)
	require.EqualError(t, err, "Unsupported config extension: .txt")
}

func TestYAMLConfigWithEmptyPATH(t *testing.T) {
	t.Setenv("PATH", "")
	for _, extension := range []string{".yaml", ".yml", ".YAML", ".YmL"} {
		t.Run(extension, func(t *testing.T) {
			path := writeConfig(t, extension, `defaults: &defaults
  workspace_root: /inherited
  default_branch: fallback
  ci_fix_max_attempts: 3
repositories:
  - full_name: o/r
    default_branch: override
    <<: [*defaults, {workspace_root: /later, ci_retry_max_attempts: 5}]
  - <<: {full_name: o/r2, workspace_root: /inline, default_branch: main}
`)
			repos, err := LoadRepositories(path, []string{"PATH="})
			require.NoError(t, err)
			require.Len(t, repos, 2)
			require.Equal(t, "o/r", repos[0].FullName)
			require.Equal(t, "/inherited", repos[0].WorkspaceRoot)
			require.Equal(t, "override", repos[0].DefaultBranch)
			require.Equal(t, 3, repos[0].CIFixMaxAttempts)
			require.Equal(t, 5, repos[0].CIRetryMaxAttempts)
			require.Equal(t, "o/r2", repos[1].FullName)
			require.Equal(t, "/inline", repos[1].WorkspaceRoot)
		})
	}
}

func TestEmptyYAMLConfigDefaults(t *testing.T) {
	for _, body := range []string{"", " \n\t\n", "# comment\n", "null\n"} {
		path := writeConfig(t, ".yaml", body)
		monitor, err := LoadWorkflowMonitor(path)
		require.NoError(t, err)
		require.Equal(t, WorkflowMonitor{SlackWebhookEnv: "SUSHISOUP_SLACK_WEBHOOK_URL"}, monitor)
		maxActiveRuns, err := LoadMaxActiveRuns(path)
		require.NoError(t, err)
		require.Equal(t, 1, maxActiveRuns)
		_, err = LoadRepositories(path)
		require.EqualError(t, err, "Config missing 'repositories' list: "+path)
	}
}

func TestYAMLConfigErrors(t *testing.T) {
	for _, tc := range []struct{ name, body, diagnostic string }{
		{"syntax", "repositories: [", "yaml:"},
		{"vertical tab", " \v\n", "control characters are not allowed"},
		{"form feed", " \f\n", "control characters are not allowed"},
		{"undefined alias", "repositories: *missing", "unknown anchor"},
		{"self alias", "self: &self [*self]", "recursive alias"},
		{"merge cycle", "outer: &outer {inner: &inner {<<: *outer}, <<: *inner}", "recursive alias"},
		{"multiple documents", "repositories: []\n---\nnull", "multiple YAML documents"},
		{"integer key", "1: value", "mapping key must be a string"},
		{"sequence key", "? [a, b]\n: value", "mapping key must be a string"},
		{"timestamp key", "2000-01-01: value", "mapping key must be a string"},
		{"invalid merge source", "<<: [[], {}]", "merge source must be a mapping"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, ".yml", tc.body)
			_, err := Load(path)
			require.ErrorContains(t, err, "invalid YAML config: "+path)
			require.ErrorContains(t, err, tc.diagnostic)
		})
	}
}

func TestCanceledYAMLConfig(t *testing.T) {
	path := writeConfig(t, ".yml", "repositories: []")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := LoadContext(ctx, path)
	require.ErrorIs(t, err, context.Canceled)
	_, err = LoadRepositoriesContext(ctx, path)
	require.ErrorIs(t, err, context.Canceled)
	_, err = LoadWorkflowMonitorContext(ctx, path)
	require.ErrorIs(t, err, context.Canceled)
	_, err = LoadMaxActiveRunsContext(ctx, path)
	require.ErrorIs(t, err, context.Canceled)
	_, err = LoadContext(ctx, filepath.Join(t.TempDir(), "missing.yml"))
	require.ErrorIs(t, err, context.Canceled)
}

func TestYAMLWatcherIntegerSettings(t *testing.T) {
	const repository = "repositories: [{full_name: o/r, workspace_root: /, default_branch: main, "
	path := writeConfig(t, ".yml", repository+"review_importance_threshold: 000}]")
	_, err := LoadRepositories(path)
	require.ErrorContains(t, err, "review_importance_threshold must be an integer >= 1")
	for _, value := range []string{`"10"`, "'10'", "1.5", "1.0", "1e3", "!!float 10", "true", "false"} {
		t.Run(value, func(t *testing.T) {
			path := writeConfig(t, ".yml", repository+"ci_fix_max_attempts: "+value+"}]")
			_, err := LoadRepositories(path)
			require.ErrorContains(t, err, "ci_fix_max_attempts must be an integer >= 0")
		})
	}
}

func TestYAMLRepositoryScalarCompatibility(t *testing.T) {
	const repository = "repositories: [{full_name: o/r, workspace_root: /, default_branch: main, "
	path := writeConfig(t, ".yml", repository+"main_checkout_path: !!binary /tmp}]")
	repos, err := LoadRepositories(path)
	require.NoError(t, err)
	require.Len(t, repos, 1)
	require.Equal(t, "/tmp", repos[0].MainCheckoutPath)

	path = writeConfig(t, ".YAML", `root: &root /workspace
repositories:
  - {full_name: true, workspace_root: *root, default_branch: 18446744073709551616}
  - {full_name: null, workspace_root: 1.5, default_branch: '10'}
`)
	repos, err = LoadRepositoriesContext(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, repos, 2)
	require.Equal(t, "True", repos[0].FullName)
	require.Equal(t, "/workspace", repos[0].WorkspaceRoot)
	require.Equal(t, "18446744073709551616", repos[0].DefaultBranch)
	require.Equal(t, "None", repos[1].FullName)
	require.Equal(t, "1.5", repos[1].WorkspaceRoot)
	require.Equal(t, "10", repos[1].DefaultBranch)

	for _, value := range []string{".nan", "+.inf", "-.inf"} {
		t.Run(value, func(t *testing.T) {
			path := writeConfig(t, ".yml", repository+"enabled: "+value+"}]")
			repos, err := LoadRepositories(path)
			require.Nil(t, repos)
			require.ErrorContains(t, err, "invalid YAML config: "+path)
			require.ErrorContains(t, err, "non-finite YAML number")
		})
	}
}

func TestYAMLRepositoryRejectsAliasedCollectionsInScalarFields(t *testing.T) {
	for _, tc := range []struct{ name, collection string }{
		{"sequence", "[%s, %s]"},
		{"mapping", "{left: %s, right: %s}"},
	} {
		graph, alias := yamlAliasGraph(tc.collection)
		for index, field := range []string{"full_name", "workspace_root", "default_branch"} {
			t.Run(tc.name+"/"+field, func(t *testing.T) {
				values := [3]string{"o/r", "/repo", "main"}
				values[index] = alias
				row := fmt.Sprintf("repositories: [{full_name: %s, workspace_root: %s, default_branch: %s}]\n",
					values[0], values[1], values[2])
				path := writeConfig(t, ".yml", graph+row)
				repos, err := LoadRepositoriesContext(t.Context(), path)
				require.Nil(t, repos)
				require.EqualError(t, err, "repositories[0]."+field+" must be a scalar")
			})
		}
	}
}

type configCheckContext struct {
	context.Context
	check func()
}

func (ctx configCheckContext) Err() error {
	ctx.check()
	return ctx.Context.Err()
}

func TestYAMLRepositoryCancellationWithAliases(t *testing.T) {
	graph, alias := yamlAliasGraph("[%s, %s]")
	path := writeConfig(t, ".yml", graph+"repositories: [{full_name: "+alias+", workspace_root: /repo, default_branch: main}]")
	var decodeChecks int
	_, err := loadData(configCheckContext{t.Context(), func() { decodeChecks++ }}, path)
	require.NoError(t, err)

	for _, tc := range []struct {
		name   string
		checks int
	}{
		{"during alias traversal", decodeChecks / 2},
		{"before repository validation", decodeChecks},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			remaining := tc.checks
			repos, err := LoadRepositoriesContext(configCheckContext{ctx, func() {
				if remaining == 0 {
					cancel()
				}
				remaining--
			}}, path)
			require.Nil(t, repos)
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestYAMLRepositoriesShareRequiredReviewerLists(t *testing.T) {
	path := writeConfig(t, ".yml", `defaults: &defaults
  workspace_root: /repo
  default_branch: main
  required_reviewers: &reviewers [' Alice ', Bob]
repositories:
  - {<<: *defaults, full_name: o/first}
  - {<<: *defaults, full_name: o/second, required_reviewers: *reviewers}
  - {<<: *defaults, full_name: o/third, required_reviewers: [' Alice ', Bob]}
  - {<<: *defaults, full_name: o/fourth, required_reviewers: []}
  - {<<: *defaults, full_name: o/fifth, required_reviewers: null}
`)
	repos, err := LoadRepositoriesContext(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, repos, 5)
	for _, repo := range repos[:3] {
		require.Equal(t, []string{"Alice", "Bob"}, repo.RequiredReviewers)
	}
	require.Same(t, &repos[0].RequiredReviewers[0], &repos[1].RequiredReviewers[0])
	require.NotSame(t, &repos[0].RequiredReviewers[0], &repos[2].RequiredReviewers[0])
	require.Equal(t, []string{}, repos[3].RequiredReviewers)
	require.Nil(t, repos[4].RequiredReviewers)
}

func TestYAMLRepositoryCancellationDuringReviewerListProcessing(t *testing.T) {
	path := writeConfig(t, ".yml", `reviewers: &reviewers [Alice, Bob, Carol, Dave, Eve, Frank, Grace, Heidi]
repositories:
  - {full_name: o/r, workspace_root: /repo, default_branch: main, required_reviewers: *reviewers}
`)
	var decodeChecks int
	_, err := loadData(configCheckContext{t.Context(), func() { decodeChecks++ }}, path)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Let decoding, row validation, and the first two reviewer items proceed.
	remaining := decodeChecks + 4
	repos, err := LoadRepositoriesContext(configCheckContext{ctx, func() {
		if remaining == 0 {
			cancel()
		}
		remaining--
	}}, path)
	require.Nil(t, repos)
	require.ErrorIs(t, err, context.Canceled)
}

func TestYAMLMaxActiveRunsRejectsExplicitFloat(t *testing.T) {
	path := writeConfig(t, ".yml", "max_active_runs: !!float 10")
	_, err := LoadMaxActiveRuns(path)
	require.ErrorContains(t, err, "max_active_runs must be an integer >= 1")
}

func TestYAMLMaxActiveRunsSummarizesAliasedCollections(t *testing.T) {
	for _, tc := range []struct{ name, collection, diagnostic string }{
		{"sequence", "[%s, %s]", "a sequence"},
		{"mapping", "{left: %s, right: %s}", "a mapping"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			graph, alias := yamlAliasGraph(tc.collection)
			path := writeConfig(t, ".yml", graph+"max_active_runs: "+alias+"\n")
			_, err := LoadMaxActiveRuns(path)
			require.EqualError(t, err, "max_active_runs must be an integer >= 1, got "+tc.diagnostic+" in "+path)
		})
	}
}

func yamlAliasGraph(collection string) (string, string) {
	var body strings.Builder
	body.WriteString("base: &n0 [0]\n")
	for i := 1; i <= 16; i++ {
		alias := fmt.Sprintf("*n%d", i-1)
		fmt.Fprintf(&body, "level%d: &n%d %s\n", i, i, fmt.Sprintf(collection, alias, alias))
	}
	return body.String(), "*n16"
}
