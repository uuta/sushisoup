package reviewprocess

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestCodexCompetitionFailsClosed(t *testing.T) {
	o := modelOptions(t, "clean")
	o.PlanningCompetition = true
	o.OnStarted = func(int, int) error {
		t.Fatal("started without an OS sandbox")
		return nil
	}
	_, err := new(Runner).run(o, runtime.GOOS, func() string { return "" })
	var failure *reviewprotocol.Error
	require.ErrorAs(t, err, &failure)
	require.Equal(t, string(reviewprotocol.CodeCodexReadOnlySandboxUnavailable), failure.Code)
}

func TestPlanningCompetitionIsolatesStateAndWorktree(t *testing.T) {
	requireReviewSandbox(t, runtime.GOOS)
	for _, tc := range []struct {
		engine, homeKey, loginPath, stateDir, stream string
	}{
		{"codex", "CODEX_HOME", "auth.json", "$CODEX_HOME", cleanStream()},
		{"opencode", "XDG_DATA_HOME", "opencode/auth.json", "$XDG_DATA_HOME/opencode", opencodeStream()},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			o := modelOptions(t, "clean")
			o.Engine = tc.engine
			dir := o.Worktree
			home := filepath.Join(dir, "fixture-provider-home")
			login := filepath.Join(home, tc.loginPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(login), 0700))
			require.NoError(t, os.WriteFile(login, []byte("fixture-login\n"), 0600))
			xdg := filepath.Join(dir, "custom-data")
			credentialFixtures := []string{
				filepath.Join(dir, ".local/share/opencode/auth.json"),
				filepath.Join(dir, ".claude/.credentials.json"),
				filepath.Join(dir, ".gemini/oauth_creds.json"),
				filepath.Join(dir, ".sakana/login"),
				filepath.Join(dir, "linked-login.json"),
			}
			for _, path := range credentialFixtures {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
				require.NoError(t, os.WriteFile(path, []byte("fixture-unrelated-login"), 0600))
			}
			customAuth := filepath.Join(xdg, "opencode/auth.json")
			require.NoError(t, os.MkdirAll(filepath.Dir(customAuth), 0700))
			require.NoError(t, os.Symlink(filepath.Join(dir, "linked-login.json"), customAuth))
			fixture := filepath.Join(dir, tc.engine)
			var credentialChecks string
			if tc.engine == "codex" {
				credentialChecks = `
for path in .local/share/opencode/auth.json .claude/.credentials.json .gemini/oauth_creds.json .sakana/login custom-data/opencode/auth.json linked-login.json
do
    if /bin/cat "$path" >/dev/null 2>&1; then exit 82; fi
done
`
			}
			require.NoError(t, os.WriteFile(fixture, []byte(`#!/bin/sh
set -eu
[ -r README ]
`+credentialChecks+`
if ( : > shared-output ) 2>/dev/null; then exit 81; fi
state="`+tc.stateDir+`"
[ "$(/bin/cat "$state/auth.json")" = fixture-login ]
[ ! -e "$state/session" ]
printf 'private session\n' > "$state/session"
IFS= read -r prompt
[ "$prompt" = fixture ]
/bin/cat <<'EOF_MODEL'
`+tc.stream+`EOF_MODEL
`), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "README"), []byte("tracked context"), 0600))
			argv, err := CLIArgv(tc.engine, "fixture-model", "high", filepath.Join(dir, "schema.json"))
			require.NoError(t, err)
			argv[0] = fixture
			o.Argv = argv
			o.Prompt = "fixture\n"
			o.PlanningCompetition = true
			o.LookupEnv = func(key string) (string, bool) {
				if tc.engine == "codex" && key == "XDG_DATA_HOME" {
					return xdg, true
				}
				value, ok := map[string]string{"HOME": dir, "PATH": "/usr/bin:/bin", tc.homeKey: home}[key]
				return value, ok
			}
			for range 2 {
				o.Deadline = time.Now().Add(10 * time.Second)
				_, err := new(Runner).Run(o)
				require.NoError(t, err)
				require.NoFileExists(t, filepath.Join(dir, "shared-output"))
				require.NoFileExists(t, filepath.Join(filepath.Dir(login), "session"))
				require.NoDirExists(t, o.LogDir)
			}
		})
	}
}
