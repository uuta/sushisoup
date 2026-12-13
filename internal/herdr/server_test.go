package herdr

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func TestServerOwnership(t *testing.T) {
	for _, pid := range []bool{false, true} {
		for _, running := range []bool{false, true} {
			t.Run(fmt.Sprintf("pid=%t/running=%t", pid, running), func(t *testing.T) {
				g := isolated(t)
				g.Launchctl = func() (string, error) {
					if pid {
						return "state = running\n\tpid = 42\nsecret = private", nil
					}
					return "state = waiting\nlast exit code = 1\nsecret = private", nil
				}
				reads := 0
				g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
					reads++
					require.Equal(t, []string{"--session", "unit-session", "status", "server", "--json"}, args)
					return fmt.Sprintf(`{"running":%t}`, running), "", 0, nil
				}
				err := g.checkServerOwnership()
				if !pid && running {
					var failure *Error
					require.ErrorAs(t, err, &failure)
					require.Equal(t, "ReplacedAgent", failure.Class)
					require.Equal(t, "unmanaged_server", failure.Code)
					require.True(t, failure.NotAttempted())
					require.Contains(t, failure.Message, "sushisoup の Herdr サーバーが launchd のジョブで動いていない")
					require.Contains(t, failure.Message, `herdr --session "$SUSHISOUP_HERDR_SESSION" server stop`)
					require.Contains(t, failure.Message, "launchd が正しいサーバーを起動する")
					require.NotContains(t, failure.Message, "private")
					require.Empty(t, failure.Evidence.Fields)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, map[bool]int{false: 1, true: 0}[pid], reads)
			})
		}
	}
}

func TestLaunchdHasPID(t *testing.T) {
	for _, output := range []string{"", "state = running", "pid = 0", "pid = ", "pid = invalid", "pid = -1"} {
		require.False(t, launchdHasPID(output), output)
	}
	require.True(t, launchdHasPID("state = active\n\tpid = 123\nlast exit code = 1"))
}

func TestOwnershipProbeFailures(t *testing.T) {
	for _, tc := range []struct{ reply, class string }{
		{`{"running":true}`, "ReplacedAgent"},
		{`{"running":false}`, ""},
		{`{"running":"true"}`, "MalformedJSON"},
		{`{`, "MalformedJSON"},
		{`{"error":{"code":"timeout"}}`, "HerdrTimeout"},
	} {
		t.Run(tc.reply, func(t *testing.T) {
			g := isolated(t)
			g.Launchctl = func() (string, error) { return "secret", errors.New("secret") }
			g.Transport = func([]string, time.Duration) (string, string, int, error) { return tc.reply, "", 0, nil }
			err := g.checkServerOwnership()
			require.Equal(t, tc.class, errorClass(err))
			if err != nil {
				require.NotContains(t, err.Error(), "secret")
			}
		})
	}
}

func TestGatewayOwnershipGates(t *testing.T) {
	methods := map[string]func(*Gateway, *pyjson.Object) error{
		"Open":               func(g *Gateway, _ *pyjson.Object) error { _, err := g.Open("/wt", "/root"); return err },
		"PrepareEnvironment": func(g *Gateway, id *pyjson.Object) error { return g.PrepareEnvironment(id, "runner", "machine", "") },
		"Start":              func(g *Gateway, id *pyjson.Object) error { return g.Start(id, []string{"-m", "model"}) },
		"Deliver":            func(g *Gateway, id *pyjson.Object) error { _, err := g.deliver(id, "prompt"); return err },
	}
	for name, call := range methods {
		for _, tc := range []struct {
			mode, session, launchd, reply, class string
			probes                               int
		}{
			{"", "unit-session", "pid = 0", `{"running":true}`, "ReplacedAgent", 1},
			{"", "unit-session", "pid = 42", "", "", 0},
			{"", "unit-session", "pid = 0", `{"running":false}`, "", 1},
			{"launchd", "unit-session", "pid = 0", `{"running":true}`, "ReplacedAgent", 1},
			{"launchd", "unit-session", "pid = 42", "", "", 0},
			{"launchd", "unit-session", "pid = 0", `{"running":false}`, "", 1},
			{"launchd", "unit-session", "pid = 0", `{"running":1}`, "MalformedJSON", 1},
			{"launchd", "unit-session", "", "", "", 0},
			{"external", "unit-session", "pid = 42", `{"running":true}`, "", 1},
			{"external", "unit-session", "", `{"running":true}`, "", 1},
			{"external", "unit-session", "", `{"running":false}`, "ServerAbsent", 1},
			{"external", "unit-session", "", `{"running":1}`, "MalformedJSON", 1},
			{"external", "default", "", "", "LegacyIdentity", 0},
			{"typo", "unit-session", "", "", "ValueError", 0},
			{"typo", "unit-session", "pid = 42", "", "ValueError", 0},
		} {
			t.Run(fmt.Sprintf("%s/%+v", name, tc), func(t *testing.T) {
				g := isolated(t)
				g.Session = tc.session
				g.Lookup = func(key string) (string, bool) { return tc.mode, key == "SUSHISOUP_HERDR_SERVER_MODE" && tc.mode != "" }
				if tc.launchd != "" {
					g.Launchctl = func() (string, error) {
						require.NotContains(t, []string{"external", "typo"}, tc.mode)
						return tc.launchd, nil
					}
				}
				probes, actions := 0, 0
				sentinel := errors.New("existing path reached")
				g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
					if args[2] == "status" {
						probes++
						require.Equal(t, []string{"--session", "unit-session", "status", "server", "--json"}, args)
						return tc.reply, "", 0, nil
					}
					actions++
					return "", "", 0, sentinel
				}
				id := testIdentity()
				if tc.class == "ReplacedAgent" {
					id.Set("session", "replacement")
				}
				err := call(g, id)
				if tc.class == "" {
					require.ErrorIs(t, err, sentinel)
					require.Equal(t, 1, actions)
				} else {
					require.Equal(t, tc.class, errorClass(err))
					require.Zero(t, actions)
				}
				require.Equal(t, tc.probes, probes)
			})
		}
	}
}

func TestNewGatewayOwnershipPlatform(t *testing.T) {
	g, err := New("unit-session", "codex", nil, nil, nil, t.TempDir())
	require.NoError(t, err)
	require.Equal(t, runtime.GOOS == "darwin", g.Launchctl != nil)
}

func TestServerCommandProcessEnvironment(t *testing.T) {
	home := t.TempDir()
	conf := filepath.Join(home, "custom config.toml")
	mockHerdr := filepath.Join(home, "herdr")
	require.NoError(t, os.WriteFile(conf, []byte("[session]\nresume_agents_on_restore = false\n"), 0600))
	require.NoError(t, os.WriteFile(mockHerdr, []byte(`#!/bin/sh
[ -z "${SUSHISOUP_DATABASE_URL+x}${SUSHISOUP_SLACK_WEBHOOK_URL+x}${GH_TOKEN+x}${WORKFLOW_SLACK_HOOK+x}${LANG+x}" ] || exit 11
[ -f "$HERDR_CONFIG_PATH" ] || exit 12
printf '%s\n' "$@" "$HERDR_CONFIG_PATH" "$SUSHISOUP_HERDR_SESSION"
`), 0700))
	file := filepath.Join(home, "env")
	require.NoError(t, os.WriteFile(file, []byte(`SUSHISOUP_HERDR_SESSION=owned-session
HERDR_CONFIG_PATH="$HOME/custom config.toml"
SUSHISOUP_DATABASE_URL=file-secret
SUSHISOUP_SLACK_WEBHOOK_URL=file-secret
WORKFLOW_SLACK_HOOK=file-secret
`), 0600))
	for _, process := range [][]string{nil, {"SUSHISOUP_DATABASE_URL=inherited-secret", "SUSHISOUP_SLACK_WEBHOOK_URL=inherited-secret", "GH_TOKEN=inherited-secret", "WORKFLOW_SLACK_HOOK=inherited-custom-secret", "LANG=https://hooks.slack.invalid/private"}} {
		env, err := runtimeenv.Resolve(os.Getwd, append(process, "HOME="+home, "PATH="+home, runtimeenv.FileKey+"="+file), runtimeenv.AccountHome)
		require.NoError(t, err)
		called := false
		require.NoError(t, startServer(env, func(path string, argv, child []string) error {
			called = true
			require.Equal(t, mockHerdr, path)
			cmd := exec.Command(path, argv[1:]...)
			cmd.Env = child
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			require.Equal(t, "--session\nowned-session\nserver\n"+conf+"\nowned-session\n", string(out))
			return nil
		}))
		require.True(t, called)
	}

	for _, session := range []string{"default", "-flags", "space name", ""} {
		env, err := runtimeenv.Resolve(os.Getwd, []string{"HOME=" + home, "SUSHISOUP_HERDR_SESSION=" + session, runtimeenv.FileKey + "="}, runtimeenv.AccountHome)
		require.NoError(t, err)
		require.Equal(t, "LegacyIdentity", errorClass(startServer(env, nil)))
	}
	env, err := runtimeenv.Resolve(os.Getwd, []string{"HOME=" + home, runtimeenv.FileKey + "="}, runtimeenv.AccountHome)
	require.NoError(t, err)
	require.ErrorContains(t, startServer(env, nil), "HERDR_CONFIG_PATH")
}

func TestExplicitEmptyModeOverridesExternal(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "env")
	require.NoError(t, os.WriteFile(file, []byte("SUSHISOUP_HERDR_SERVER_MODE=external\n"), 0600))
	env, err := runtimeenv.Resolve(os.Getwd, []string{"HOME=" + home, runtimeenv.FileKey + "=" + file, "SUSHISOUP_HERDR_SERVER_MODE="}, runtimeenv.AccountHome)
	require.NoError(t, err)
	g := &Gateway{Session: "sushisoup-test", Lookup: env.Lookup}
	require.Equal(t, "ValueError", errorClass(g.checkServerOwnership()))
}

func TestServerRejectsWritableDefaultConfigAncestors(t *testing.T) {
	home := t.TempDir()
	parent := filepath.Join(home, ".config")
	conf := filepath.Join(parent, "sushisoup")
	require.NoError(t, os.MkdirAll(conf, 0700))
	path := filepath.Join(conf, "herdr.toml")
	require.NoError(t, os.WriteFile(path, nil, 0600))
	env, err := runtimeenv.Resolve(os.Getwd, []string{"HOME=" + home, runtimeenv.FileKey + "=", "HERDR_CONFIG_PATH=" + path}, runtimeenv.AccountHome)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(parent, 0770))
	require.ErrorContains(t, startServer(env, nil), "protected against group or other writes")
	require.NoError(t, os.Chmod(parent, 0700))
	require.NoError(t, os.Chmod(path, 0660))
	require.ErrorContains(t, startServer(env, nil), "protected against group or other writes")
}
