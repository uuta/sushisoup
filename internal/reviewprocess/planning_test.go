package reviewprocess

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func TestPlanningToolNetworkPolicies(t *testing.T) {
	schema := filepath.Join(t.TempDir(), "schema.json")
	require.NoError(t, os.WriteFile(schema, []byte(`{"type":"object"}`), 0600))
	for _, engine := range []string{"codex", "claude", "opencode", "agy", "sakana"} {
		t.Run(engine, func(t *testing.T) {
			argv, err := CLIArgv(engine, "fixture", "low", schema)
			require.NoError(t, err)
			argv, err = planningArgv(argv, engine)
			require.NoError(t, err)
			switch engine {
			case "codex":
				mode := slices.Index(argv, "-s")
				require.NotEqual(t, -1, mode)
				require.Equal(t, "read-only", argv[mode+1])
				require.Contains(t, argv, `approval_policy="never"`)
				require.Contains(t, argv, `web_search="disabled"`)
				require.Contains(t, argv, "features.apps=false")
				require.Contains(t, argv, "features.plugins=false")
			case "claude":
				tools := slices.Index(argv, "--tools")
				require.NotEqual(t, -1, tools)
				require.Equal(t, "Read,Grep,Glob", argv[tools+1])
				require.NotContains(t, argv, "Bash(git show:*)")
				require.Contains(t, argv, "--strict-mcp-config")
				require.Contains(t, argv, "--setting-sources")
			case "opencode":
				require.Contains(t, argv, "--standalone")
				require.Contains(t, opencodeConfig(true), `"action":"*","resource":"*","effect":"deny"`)
				require.NotContains(t, opencodeConfig(true), `"action":"shell"`)
			case "agy":
				settings := argv[len(argv)-1]
				require.Contains(t, settings, `"command(*)"`)
				require.Contains(t, settings, `"mcp(*)"`)
				require.Contains(t, settings, `"read_url(*)"`)
				require.NotContains(t, settings, "command(git")
			case "sakana":
				require.Contains(t, argv, "--deny-network")
				require.Contains(t, argv, "--no-web-search")
			}
		})
	}
}

func TestPlanningMacProfileDeniesCredentials(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	checkout := filepath.Join(root, "checkout")
	ghConfig := filepath.Join(root, "github")
	for _, dir := range []string{home, checkout, ghConfig} {
		require.NoError(t, os.Mkdir(dir, 0700))
	}
	require.NoError(t, os.Mkdir(filepath.Join(checkout, ".git"), 0700))
	config := filepath.Join(ghConfig, "hosts.yml")
	secret := filepath.Join(root, "env")
	for _, path := range []string{config, secret} {
		require.NoError(t, os.WriteFile(path, []byte("fixture"), 0600))
	}
	env := map[string]string{"HOME": home, runtimeenv.FileKey: secret, "GH_CONFIG_DIR": ghConfig}
	o := Options{Worktree: checkout, ExternalScratch: root, LookupEnv: func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	}}
	profile, err := protectPlanningProfile(o, "(version 1)(allow default)")
	require.NoError(t, err)
	require.Contains(t, profile, "(deny file-read* (literal \""+secret+"\"))")
	require.Contains(t, profile, "(deny file-read* (literal \""+config+"\"))")
	resolvedCheckout, err := filepath.EvalSymlinks(checkout)
	require.NoError(t, err)
	require.Contains(t, profile, "(deny file-write* (subpath \""+resolvedCheckout+"\"))")
}
