package reviewprocess

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyshlex"
)

func TestPlanningCompetitionCodexCredentialBoundary(t *testing.T) {
	requireReviewSandbox(t, runtime.GOOS)
	root, err := os.MkdirTemp("/var/tmp", "sushisoup-competition-fixture-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })
	home := filepath.Join(root, "home")
	wt := filepath.Join(root, "worktree")
	customClaude := filepath.Join(root, "claude-custom")
	for _, dir := range []string{wt, customClaude, filepath.Join(home, ".sakana"), filepath.Join(home, ".local/share/opencode"), filepath.Join(home, ".codex")} {
		require.NoError(t, os.MkdirAll(dir, 0700))
	}
	externalSakana := filepath.Join(root, "external-sakana-login")
	opencodeAuth := filepath.Join(home, ".local/share/opencode/auth.json")
	claudeAuth := filepath.Join(customClaude, ".credentials.json")
	for path, content := range map[string]string{
		externalSakana: "fixture Sakana login", opencodeAuth: "fixture opencode login", claudeAuth: "fixture Claude login",
		filepath.Join(wt, "tracked"): "issue worktree", filepath.Join(home, ".codex/auth.json"): "fixture Codex login",
	} {
		require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	}
	sakanaAuth := filepath.Join(home, ".sakana/credentials.json")
	require.NoError(t, os.Symlink(externalSakana, sakanaAuth))
	// A fake Codex exercises the same command filesystem as the real CLI.
	model := filepath.Join(wt, "codex-fixture")
	code := `#!/bin/sh
set -eu
[ "$1 $2" = '-a never' ]
shift 2
while [ "$1" = "-c" ]; do shift 2; done
[ "$1 $2" = '-s read-only' ]
shift 2
[ "$(/bin/cat tracked)" = 'issue worktree' ]
[ "$(/bin/cat "$CODEX_HOME/auth.json")" = 'fixture Codex login' ]
if ( : > tracked ) 2>/dev/null; then exit 11; fi
for secret do
  if [ "$(/bin/cat "$secret" 2>/dev/null || :)" != "" ]; then exit 12; fi
done
[ "$(/bin/cat)" = "planning fixture" ]
printf '%s' ` + pyshlex.Quote(cleanStream()) + "\n"
	require.NoError(t, os.WriteFile(model, []byte(code), 0700))
	env := map[string]string{"HOME": home, "PATH": "/usr/bin:/bin", "CLAUDE_CONFIG_DIR": "../claude-custom"}
	started := false
	o := Options{
		Engine: "codex", Argv: []string{model, "-s", "read-only", opencodeAuth, claudeAuth, sakanaAuth, externalSakana},
		Worktree: wt, LogDir: filepath.Join(wt, "logs"), Prompt: "planning fixture",
		PlanningCompetition: true, Deadline: time.Now().Add(5 * time.Second),
		LookupEnv: func(key string) (string, bool) { v, ok := env[key]; return v, ok },
		OnStarted: func(int, int) error { started = true; return nil },
	}
	_, err = new(Runner).Run(o)
	require.NoError(t, err, "process started: %v", started)
	require.True(t, started)
	require.NoDirExists(t, o.LogDir)
}

func TestPlanningCompetitionCodexCommandNetworkBoundary(t *testing.T) {
	requireReviewSandbox(t, "linux")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	port := strings.TrimPrefix(server.URL, "http://127.0.0.1:")
	wt := t.TempDir()
	home := t.TempDir()
	model := filepath.Join(wt, "codex-fixture")
	cmd := filepath.Join(wt, "command-fixture")
	require.NoError(t, os.WriteFile(cmd, []byte(`#!/bin/bash
set -eu
[ -r "$0" ]
if ( : > "$0" ) 2>/dev/null; then exit 10; fi
if ( exec 3<>"/dev/tcp/127.0.0.1/$1" ) 2>/dev/null; then exit 11; fi
`), 0700))
	// Check the policy passed to Codex and the provider's access inside the
	// application's real outer sandbox.
	code := `#!/bin/bash
set -eu
[ "$1 $2" = '-a never' ]
shift 2
while [ "$1" = "-c" ]; do
  [ "$2" != 'web_search="disabled"' ] || web_disabled=1
  shift 2
done
[ "${web_disabled:-}" = 1 ]
[ "$1 $2" = '-s read-only' ]
shift 2
if ( : > "$0" ) 2>/dev/null; then exit 10; fi
exec 3<>"/dev/tcp/127.0.0.1/$1"
printf 'GET / HTTP/1.0\r\n\r\n' >&3
IFS= read -r status <&3
[[ "$status" = 'HTTP/1.0 204 '* ]]
exec 3>&-
[ "$(/bin/cat)" = 'planning fixture' ]
printf '%s' ` + pyshlex.Quote(cleanStream()) + "\n"
	require.NoError(t, os.WriteFile(model, []byte(code), 0700))
	env := map[string]string{"HOME": home, "PATH": "/usr/bin:/bin"}
	o := Options{
		Engine: "codex", Argv: []string{model, "-s", "read-only", port},
		Worktree: wt, Prompt: "planning fixture", PlanningCompetition: true, Deadline: time.Now().Add(5 * time.Second),
		LookupEnv: func(key string) (string, bool) { v, ok := env[key]; return v, ok },
	}
	_, err := new(Runner).Run(o)
	require.NoError(t, err)

	// Exercise the command's network and write restrictions separately. The
	// fake provider has no native command launcher, and a nested system
	// Bubblewrap depends on the host's policy for that executable.
	args := privateMountArgv(systemUnshare(), []string{
		systemBubblewrap(), "--unshare-user", "--unshare-net", "--ro-bind", "/", "/", "--", cmd, port,
	})
	output, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput()
	require.NoError(t, err, "%s", output)
}

func TestPlanningCompetitionClaudeCredentialBoundary(t *testing.T) {
	requireReviewSandbox(t, runtime.GOOS)
	root, err := os.MkdirTemp("/var/tmp", "sushisoup-claude-competition-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })
	wt := filepath.Join(root, "worktree")
	home := filepath.Join(root, "home")
	customCodex := filepath.Join(root, "codex-custom")
	claude := filepath.Join(root, "claude-custom")
	for _, dir := range []string{wt, filepath.Join(home, ".codex"), customCodex, claude} {
		require.NoError(t, os.MkdirAll(dir, 0700))
	}
	defaultAuth := filepath.Join(home, ".codex/auth.json")
	customAuth := filepath.Join(customCodex, "auth.json")
	externalAuth := filepath.Join(root, "external-codex-login")
	for path, value := range map[string]string{
		defaultAuth: "fixture default Codex login", externalAuth: "fixture custom Codex login",
		filepath.Join(claude, ".credentials.json"): "fixture Claude login",
		filepath.Join(wt, "tracked"):               "issue worktree",
	} {
		require.NoError(t, os.WriteFile(path, []byte(value), 0600))
	}
	require.NoError(t, os.Symlink(externalAuth, customAuth))
	model := filepath.Join(wt, "claude-fixture")
	code := `#!/bin/sh
set -eu
[ "$(/bin/cat tracked)" = 'issue worktree' ]
[ "$(/bin/cat "$CLAUDE_CONFIG_DIR/.credentials.json")" = 'fixture Claude login' ]
for secret do
  if [ "$(/bin/cat "$secret" 2>/dev/null || :)" != "" ]; then exit 12; fi
done
[ "$(/bin/cat)" = 'planning fixture' ]
printf '%s\n' ` + pyshlex.Quote(`{"type":"result","subtype":"success","is_error":false,"structured_output":`+clean+`}`) + "\n"
	require.NoError(t, os.WriteFile(model, []byte(code), 0700))
	env := map[string]string{"HOME": home, "PATH": "/usr/bin:/bin", "CODEX_HOME": customCodex, "CLAUDE_CONFIG_DIR": "../claude-custom"}
	o := Options{
		Engine: "claude", Argv: []string{model, defaultAuth, customAuth, externalAuth},
		Worktree: wt, Prompt: "planning fixture", PlanningCompetition: true, Deadline: time.Now().Add(5 * time.Second),
		LookupEnv: func(key string) (string, bool) { v, ok := env[key]; return v, ok },
	}
	_, err = new(Runner).Run(o)
	require.NoError(t, err)
}

func TestPlanningCompetitionOpencodeUsesPrivateState(t *testing.T) {
	requireReviewSandbox(t, runtime.GOOS)
	wt := t.TempDir()
	home := t.TempDir()
	data := filepath.Join(home, ".local/share/opencode")
	require.NoError(t, os.MkdirAll(data, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(data, "auth.json"), []byte("fixture login"), 0600))
	model := filepath.Join(wt, "opencode-fixture")
	code := `#!/bin/sh
set -eu
[ "$(/bin/cat "$XDG_DATA_HOME/opencode/auth.json")" = 'fixture login' ]
printf 'candidate data' > "$XDG_DATA_HOME/opencode/session"
if ( : > "$HOME/.local/share/opencode/session" ) 2>/dev/null; then exit 10; fi
[ "$(/bin/cat)" = "planning fixture" ]
printf '%s' ` + pyshlex.Quote(opencodeStream()) + "\n"
	require.NoError(t, os.WriteFile(model, []byte(code), 0700))
	env := map[string]string{"HOME": home, "PATH": "/usr/bin:/bin"}
	o := Options{
		Engine: "opencode", Argv: []string{model}, Worktree: wt, LogDir: filepath.Join(wt, "logs"),
		Prompt: "planning fixture", PlanningCompetition: true, Deadline: time.Now().Add(5 * time.Second),
		LookupEnv: func(key string) (string, bool) { v, ok := env[key]; return v, ok },
	}
	_, err := new(Runner).Run(o)
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(data, "session"))
	require.NoDirExists(t, o.LogDir)
}
