package up

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func TestClaudeSignInWorker(t *testing.T) {
	credentials := func(expiry time.Duration) string {
		return fmt.Sprintf(`{"claudeAiOauth":{"expiresAt":%d}}`, time.Now().Add(expiry).UnixMilli())
	}
	for _, tc := range []struct {
		name, credentials, behavior string
		explicit, runs              bool
		code                        int
	}{
		{"expired", credentials(-time.Minute), "success", false, true, 0},
		{"three minutes left", credentials(3 * time.Minute), "success", true, true, 0},
		{"valid", credentials(time.Hour), "success", false, false, 0},
		{"missing file", "", "success", false, false, 0},
		{"missing field", `{"claudeAiOauth":{}}`, "success", false, false, 0},
		{"failing CLI", credentials(-time.Minute), "fail", false, true, 1},
		{"hanging CLI", credentials(-time.Minute), "hang", false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			home := filepath.Join(root, "home")
			config := filepath.Join(home, ".claude")
			t.Chdir(root)
			child := []string{"HOME=" + home, "PATH=" + root, "TMPDIR=" + root,
				runtimeenv.FileKey + "=", "FIXTURE=" + root, "BEHAVIOR=" + tc.behavior}
			if tc.explicit {
				config = filepath.Join(root, "profile")
				child = append(child, "CLAUDE_CONFIG_DIR=profile")
			}
			require.NoError(t, os.MkdirAll(config, 0700))
			if tc.credentials != "" {
				require.NoError(t, os.WriteFile(filepath.Join(config, ".credentials.json"), []byte(tc.credentials), 0600))
			}
			env, err := runtimeenv.Resolve(os.Getwd, child, func() (string, error) { return home, nil })
			require.NoError(t, err)
			env = env.WithCommandContext(runtimeenv.IsolateCLI(t.Context()))
			require.NoError(t, os.WriteFile(filepath.Join(root, "claude"), []byte(`#!/bin/sh
set -eu
[ "$(/bin/ls -A)" = "" ]
[ "$(/bin/cat)" = "" ]
[ -r "${CLAUDE_CONFIG_DIR:-"$HOME/.claude"}/.credentials.json" ]
printf '%s\n' "$PWD" "$@" >> "$FIXTURE/calls"
case "$BEHAVIOR" in
  fail) printf 'fixture stdout\n'; printf 'fixture stderr\n' >&2; exit 9 ;;
  hang) printf '%s' "$$" > "$FIXTURE/pid"; exec /bin/sleep 5 ;;
esac
`), 0700))
			timeout := 5 * time.Second
			if tc.behavior == "hang" {
				timeout = 400 * time.Millisecond
			}
			stop, cancel := context.WithCancel(t.Context())
			defer cancel()
			var code int
			var log bytes.Buffer
			w := worker{"claude-sign-in", time.Minute, func(context.Context) int {
				code = renewClaudeSignIn(env, timeout)
				cancel()
				return code
			}}
			w.loop(stop, &log)
			require.Equal(t, tc.code, code)
			if tc.code == 0 {
				require.Empty(t, log.String())
			} else {
				require.Equal(t, "up: claude-sign-in pass exited with code 1\n", log.String())
			}
			calls := filepath.Join(root, "calls")
			if !tc.runs {
				require.NoFileExists(t, calls)
				return
			}
			raw, err := os.ReadFile(calls)
			require.NoError(t, err)
			dir, args, _ := strings.Cut(string(raw), "\n")
			require.Equal(t, "-p\n/cost\n--no-session-persistence\n--strict-mcp-config\n", args)
			require.Equal(t, root, filepath.Dir(dir))
			require.NoDirExists(t, dir)
			if tc.behavior == "hang" {
				raw, err := os.ReadFile(filepath.Join(root, "pid"))
				require.NoError(t, err)
				pid, err := strconv.Atoi(string(raw))
				require.NoError(t, err)
				require.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH)
			}
		})
	}
}
