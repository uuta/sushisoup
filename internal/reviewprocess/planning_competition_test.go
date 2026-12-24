package reviewprocess

import (
	"os"
	"path/filepath"
	"runtime"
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
[ "$1 $2 $3 $4" = '-a never -s danger-full-access' ]
shift 10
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
