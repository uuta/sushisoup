package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func isolatedRun(t *testing.T) func([]string, io.Writer, io.Writer) int {
	t.Helper()
	home := t.TempDir()
	return func(args []string, out, stderr io.Writer) int {
		return runWithEnvironment(args, fixtureLoader(home, runtimeenv.FileKey+"="), out, stderr)
	}
}

func fixtureLoader(home string, overrides ...string) runtimeenv.Loader {
	return func() (runtimeenv.Environment, error) {
		return runtimeenv.Resolve(os.Getwd, append([]string{"HOME=" + home}, overrides...), func() (string, error) { return home, nil })
	}
}

func fixtureEnvFile(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	path := filepath.Join(home, ".config/sushisoup/env")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	return home, path
}

func TestCLIArgumentsPrecedeEnvironment(t *testing.T) {
	home, path := fixtureEnvFile(t)
	t.Chdir(t.TempDir()) // Help and syntax errors also precede checkout validation.
	tests := []struct {
		args []string
		exit int
	}{
		{nil, 2}, {[]string{"unknown"}, 2}, {[]string{"version"}, 0}, {[]string{"--help"}, 0}, {[]string{"-h"}, 0},
		{[]string{"doctor", "--unexpected"}, 2},
		{[]string{"check-identity", "--runner", "id"}, 2},
		{[]string{"check-identity", "--runner=", "--machine", "id"}, 2},
		{[]string{"check-identity", "--unknown", "id"}, 2},
		{[]string{"engineer-result", "--result-kind", "invalid"}, 2},
		{[]string{"engineer-result", "--repo", "o/r", "--issue", "1", "--step", "4e69ae39-f987-49e7-8438-3a6c0b729091", "--generation", "870e6498-c83b-4312-b00a-4db113e584c7",
			"--base-sha", strings.Repeat("b", 40), "--head-sha", "HEAD", "--result-kind", "candidate", "--verification-evidence", "[]"}, 2},
		{[]string{"model-settings", "unknown"}, 2},
		{[]string{"run"}, 2},
		{[]string{"run", "--base", "release", "o/r#1"}, 2},
		{[]string{"run", "o/r#1", "--base", "release", "--base=release"}, 2},
		{[]string{"pr-watcher", "--unexpected"}, 2},
		{[]string{"review-service", "status", "--repo", "o/r"}, 2},
	}
	for _, cmd := range []string{"doctor", "slice", "run-evidence", "check-identity", "launcher", "run", "pr-watcher", "issue-label-projector", "workflow-monitor", "escape-observer", "review-service", "pm-step-service", "engineer-result", "mark-pr-open", "record-ci-failure-classification", "record-review-comment-resolution", "base-sync", "mark-blocked", "resume", "model-settings", "provision-labels"} {
		tests = append(tests, struct {
			args []string
			exit int
		}{[]string{cmd, "--help"}, 0})
	}
	for _, mode := range []os.FileMode{0644, 0600} {
		require.NoError(t, os.WriteFile(path, []byte("X=\"secret-sentinel $UNSUPPORTED\"\n"), 0600))
		require.NoError(t, os.Chmod(path, mode))
		for _, tc := range tests {
			var diag bytes.Buffer
			code := runWithEnvironment(tc.args, func() (runtimeenv.Environment, error) {
				t.Errorf("arguments %q attempted to load the env file", tc.args)
				return fixtureLoader(home)()
			}, &diag, &diag)
			require.Equal(t, tc.exit, code, "%v: %s", tc.args, diag.String())
			require.NotContains(t, diag.String(), "secret-sentinel")
			require.NotContains(t, diag.String(), path)
		}
	}
}

func TestCheckIdentityAcceptsIDsBeginningWithDashes(t *testing.T) {
	home, path := fixtureEnvFile(t)
	require.NoError(t, os.WriteFile(path, []byte("SUSHISOUP_DATABASE_URL=postgres://fixture/invalid?sslmode=invalid\nSUSHISOUP_RUNNER_ID=--runner-fixture\nSUSHISOUP_MACHINE_ID=--machine-fixture\n"), 0600))
	for _, flags := range [][]string{
		{"--runner=--runner-fixture", "--machine=--machine-fixture"},
		{"--runner", "--runner-fixture", "--machine", "--machine-fixture"},
	} {
		var diag bytes.Buffer
		require.Zero(t, runWithEnvironment(append([]string{"check-identity"}, flags...), fixtureLoader(home), &diag, &diag))
		require.Empty(t, diag.String())
	}
}

func TestCheckIdentityUsesResolvedEnvironmentWithoutDB(t *testing.T) {
	home, path := fixtureEnvFile(t)
	// A syntactically invalid connection string proves this command does not open it.
	require.NoError(t, os.WriteFile(path, []byte("SUSHISOUP_DATABASE_URL=postgres://secret-sentinel@127.0.0.1/ignored?sslmode=invalid\nSUSHISOUP_RUNNER_ID=runner-fixture\nSUSHISOUP_MACHINE_ID=machine-fixture\n"), 0600))
	args := []string{"check-identity", "--runner", "runner-fixture", "--machine", "machine-fixture"}
	var out, stderr bytes.Buffer
	require.Zero(t, runWithEnvironment(args, fixtureLoader(home), &out, &stderr))
	require.Empty(t, out.String())
	require.Empty(t, stderr.String())
	require.Equal(t, 1, runWithEnvironment(args, fixtureLoader(home, "SUSHISOUP_DATABASE_URL="), &out, &stderr))
	require.Contains(t, stderr.String(), "SUSHISOUP_DATABASE_URL is required")
	stderr.Reset()
	args[4] = "another-machine"
	require.Equal(t, 1, runWithEnvironment(args, fixtureLoader(home), &out, &stderr))
	require.Contains(t, stderr.String(), "differs")
	require.NotContains(t, stderr.String(), "secret-sentinel")
}

func TestProductionCommandsUseFileLookup(t *testing.T) {
	home, path := fixtureEnvFile(t)
	t.Chdir(home)
	require.NoError(t, os.WriteFile("go.mod", []byte("module github.com/uuta/sushisoup\n"), 0600))
	require.NoError(t, os.WriteFile("repos.json", []byte(`{"repositories":[],"workflow_monitor":{"enabled":true,"slack_webhook_env":"CUSTOM_WEBHOOK","thresholds":[{"rule":"total_elapsed","level":"warning","seconds":10}]}}`), 0600))
	require.NoError(t, os.WriteFile("malformed.json", []byte("{"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "repositories.yml"), []byte("broken: ["), 0600))
	// pgx must reject this URL in parsing, before any connection can be attempted.
	const dbURL = "SUSHISOUP_DATABASE_URL=postgres://secret-sentinel@127.0.0.1/ignored?sslmode=invalid\n"
	const identity = "SUSHISOUP_RUNNER_ID=runner-fixture\nSUSHISOUP_MACHINE_ID=machine-fixture\n"
	const webhook = "CUSTOM_WEBHOOK='http://127.0.0.1:0/webhook-secret-sentinel'\n"
	for _, tc := range []struct {
		args []string
		exit int
		want string
	}{
		{[]string{"doctor"}, 1, "doctor: missing required tools: gh, herdr"},
		{[]string{"run-evidence", "--repo", "o/r", "--issue", "1"}, 1, "ParseConfigError"},
		{[]string{"record-review-comment-resolution", "--repo", "o/r", "--issue", "1", "--comment-key", "inline:1", "--resolution-status", "unresolved"}, 1, "ProgrammingError"},
		{[]string{"pr-watcher", "--once"}, 1, "ProgrammingError"},
		{[]string{"pr-watcher", "--once", "--config", "malformed.json"}, 1, "ProgrammingError"},
		{[]string{"issue-label-projector", "--config", "repos.json", "--once"}, 1, "ParseConfigError"},
		{[]string{"escape-observer", "--config", "repos.json", "--once"}, 1, "ParseConfigError"},
		{[]string{"workflow-monitor", "--config", "repos.json", "--once"}, 2, "ParseConfigError"},
		{[]string{"model-settings", "show"}, 1, "ParseConfigError"},
		{[]string{"resume", "o/r#1"}, 1, "ParseConfigError"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			content := dbURL + "PATH=\"$HOME/bin\"\n"
			if tc.args[0] != "model-settings" && tc.args[0] != "resume" {
				content += identity
			}
			if tc.args[0] == "workflow-monitor" {
				content += webhook
			}
			require.NoError(t, os.WriteFile(path, []byte(content), 0600))
			var diag bytes.Buffer
			require.Equal(t, tc.exit, runWithEnvironment(tc.args, fixtureLoader(home), &diag, &diag), diag.String())
			require.Contains(t, diag.String(), tc.want)
			require.NotContains(t, diag.String(), "secret-sentinel")
		})
	}
}

const yamlRepositoryFixture = `repository_defaults: &repository_defaults
  workspace_root: /fixture
  default_branch: main
repositories:
  - <<: *repository_defaults
    full_name: o/r
`

func TestFileOperationalEnvironmentReachesExternalCommands(t *testing.T) {
	home, path := fixtureEnvFile(t)
	bin := filepath.Join(home, "bin")
	require.NoError(t, os.Mkdir(bin, 0700))
	require.NoError(t, os.WriteFile(path, []byte("PATH=\"$HOME/bin\"\nHERDR_CONFIG_PATH=\"$HOME/config\"\nGH_HOST=github.fixture\nGH_CONFIG_DIR=\"$HOME/gh\"\nSUSHISOUP_DATABASE_URL=secret-sentinel\nSUSHISOUP_SLACK_WEBHOOK_URL=secret-sentinel\nCUSTOM_WEBHOOK=secret-sentinel\n"), 0600))
	checkEnv := "#!/bin/sh\n" + `[ "$PATH" = "$HOME/bin" ] &&
[ "$HERDR_CONFIG_PATH" = "$HOME/config" ] &&
[ "$GH_HOST" = github.fixture ] &&
[ "$GH_CONFIG_DIR" = "$HOME/gh" ] &&
[ -z "${SUSHISOUP_DATABASE_URL+x}${SUSHISOUP_SLACK_WEBHOOK_URL+x}${CUSTOM_WEBHOOK+x}" ] || exit 99
`
	fake := func(name, body string) {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(checkEnv+body), 0700))
	}
	fake("gh", `: > "$HOME/gh.called"`+"\n")
	fake("git", `: > "$HOME/git.called"
exit 1
`)
	config := filepath.Join(home, "repos.yml")
	require.NoError(t, os.WriteFile(config, []byte(yamlRepositoryFixture), 0600))
	var diag bytes.Buffer
	require.Zero(t, runWithEnvironment([]string{"provision-labels", "--config", config}, fixtureLoader(home), &diag, &diag), diag.String())
	require.FileExists(t, filepath.Join(home, "gh.called"))
	diag.Reset()
	require.NoError(t, os.Mkdir(filepath.Join(home, ".git"), 0700))
	require.Equal(t, 1, runWithEnvironment([]string{"base-sync", "diagnose", "--worktree", home, "--base", "main", "--no-fetch"}, fixtureLoader(home), &diag, &diag), diag.String())
	require.FileExists(t, filepath.Join(home, "git.called"))
	require.NotContains(t, diag.String(), "secret-sentinel")
}

func TestYAMLMonitorSharesOperationalEnvironmentWithoutWebhook(t *testing.T) {
	home, path := fixtureEnvFile(t)
	t.Chdir(home)
	bin := filepath.Join(home, "bin")
	require.NoError(t, os.Mkdir(bin, 0700))
	config := filepath.Join(home, "repos.yml")
	require.NoError(t, os.WriteFile(config, []byte(yamlRepositoryFixture+`monitor_defaults: &monitor_defaults
  enabled: false
  slack_webhook_env: CUSTOM_WEBHOOK
workflow_monitor:
  <<: *monitor_defaults
`), 0600))
	check := `[ "$PATH" = "$HOME/bin" ] &&
[ "$HERDR_CONFIG_PATH" = "$HOME/herdr" ] &&
[ "$GH_CONFIG_DIR" = "$HOME/gh" ] &&
[ "${CUSTOM_WEBHOOK+x}${SUSHISOUP_DATABASE_URL+x}${SUSHISOUP_SLACK_WEBHOOK_URL+x}" = "" ] || exit 99
`
	makeProgram := func(name, body string) {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+check+body), 0700))
	}
	makeProgram("gh", ": > \"$HOME/gh.called\"\n")
	require.NoError(t, os.WriteFile(path, []byte("PATH=\"$HOME/bin\"\nHERDR_CONFIG_PATH=\"$HOME/herdr\"\nSUSHISOUP_DATABASE_URL=secret-sentinel\nSUSHISOUP_SLACK_WEBHOOK_URL=secret-sentinel\nGH_CONFIG_DIR=\"$HOME/gh\"\nCUSTOM_WEBHOOK=opaque-webhook-sentinel\n"), 0600))
	var diag bytes.Buffer
	require.Zero(t, runWithEnvironment([]string{"workflow-monitor", "--config", config, "--once"}, fixtureLoader(home), &diag, &diag), diag.String())
	require.NotContains(t, diag.String(), "webhook-sentinel")
	diag.Reset()
	require.Zero(t, runWithEnvironment([]string{"provision-labels", "--config", config}, fixtureLoader(home), &diag, &diag), diag.String())
	require.FileExists(t, filepath.Join(home, "gh.called"))
	require.NotContains(t, diag.String(), "webhook-sentinel")

	// A config-independent command still launches Git with a malformed default config.
	require.NoError(t, os.WriteFile(filepath.Join(home, ".config/sushisoup/repositories.yml"), []byte("broken: ["), 0600))
	makeProgram("git", ": > \"$HOME/git.called\"\nexit 1\n")
	require.NoError(t, os.Mkdir(filepath.Join(home, ".git"), 0700))
	diag.Reset()
	require.Equal(t, 1, runWithEnvironment([]string{"base-sync", "diagnose", "--worktree", home, "--base", "main", "--no-fetch"}, fixtureLoader(home), &diag, &diag))
	require.FileExists(t, filepath.Join(home, "git.called"))
	require.NotContains(t, diag.String(), "webhook-sentinel")
}

func TestYAMLMonitorUsesMergedSelector(t *testing.T) {
	home, path := fixtureEnvFile(t)
	bin := filepath.Join(home, "bin")
	require.NoError(t, os.Mkdir(bin, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "gh"), []byte(`#!/bin/sh
[ "$PATH" = "$HOME/bin" ] && [ "$GH_CONFIG_DIR" = "$HOME/gh" ] &&
[ "${CUSTOM_WEBHOOK+x}${SUSHISOUP_DATABASE_URL+x}${SUSHISOUP_SLACK_WEBHOOK_URL+x}" = "" ] || exit 99
: > "$HOME/gh.called"
`), 0700))
	require.NoError(t, os.WriteFile(path, []byte("PATH=\"$HOME/bin\"\nGH_CONFIG_DIR=\"$HOME/gh\"\nCUSTOM_WEBHOOK=opaque-webhook-sentinel\nSUSHISOUP_DATABASE_URL=postgres://127.0.0.1/ignored?sslmode=invalid\nSUSHISOUP_RUNNER_ID=runner-fixture\nSUSHISOUP_MACHINE_ID=machine-fixture\n"), 0600))
	config := filepath.Join(home, "repos.yml")
	require.NoError(t, os.WriteFile(config, []byte(yamlRepositoryFixture+`defaults: &defaults
  slack_webhook_env: CUSTOM_WEBHOOK
workflow_monitor:
  enabled: true
  <<: *defaults
  thresholds: [{rule: total_elapsed, level: warning, seconds: 10}]
`), 0600))
	var diag bytes.Buffer
	require.Equal(t, 2, runWithEnvironment([]string{"workflow-monitor", "--config", config, "--once"}, fixtureLoader(home), &diag, &diag), diag.String())
	require.Contains(t, diag.String(), "ParseConfigError")
	require.NotContains(t, diag.String(), "webhook-sentinel")
	diag.Reset()
	require.Zero(t, runWithEnvironment([]string{"provision-labels", "--config", config}, fixtureLoader(home), &diag, &diag), diag.String())
	require.FileExists(t, filepath.Join(home, "gh.called"))
	require.NotContains(t, diag.String(), "webhook-sentinel")
}

func TestRunRoutesBothIssueForms(t *testing.T) {
	home := t.TempDir()
	t.Chdir(t.TempDir())
	configDir := filepath.Join(home, ".config", "sushisoup")
	require.NoError(t, os.MkdirAll(configDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "repositories.yml"), []byte(`repositories:
  - full_name: o/r
    workspace_root: /unused
    default_branch: main
    enabled: false
`), 0600))
	for _, ref := range []string{"o/r#1", "https://github.com/o/r/issues/1"} {
		t.Run(ref, func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := runWithEnvironment([]string{"run", ref, "--base=release"}, fixtureLoader(home, runtimeenv.FileKey+"="), &out, &stderr)
			require.Equal(t, 2, code)
			require.Empty(t, out.String())
			require.Contains(t, stderr.String(), "enabled repository o/r")
		})
	}
}
