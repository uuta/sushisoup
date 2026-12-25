package reviewprocess

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyshlex"
)

const renewedCredentials = `{"claudeAiOauth":{"expiresAt":4000000000000}}`

func TestClaudeRenewal(t *testing.T) {
	requireReviewSandbox(t, "linux")
	for _, tc := range []struct {
		name, credentials, host, sandbox string
		refreshes                        int
	}{
		{"expired", expiredClaudeCredentials(), "renew", "renewed", 1},
		{"near expiry", claudeCredentials(time.Now().Add(2 * time.Minute)), "renew", "renewed", 1},
		{"valid", renewedCredentials, "fail", "", 0},
		{"missing file", "", "fail", "", 0},
		{"missing field", `{"claudeAiOauth":{}}`, "fail", "", 0},
		{"failure", expiredClaudeCredentials(), "fail", "", 1},
		{"timeout", expiredClaudeCredentials(), "hang", "", 1},
		{"cancellation", expiredClaudeCredentials(), "hang", "", 1},
		{"parallel", expiredClaudeCredentials(), "orphan", "renewed", 1},
		{"selected config survives rename", expiredClaudeCredentials(), "rename", "renewed", 1},
		{"relative config from resolved worktree", expiredClaudeCredentials(), "renew", "renewed", 1},
		{"worktree launcher", expiredClaudeCredentials(), "fail", "", 0},
		{"aliased worktree launcher", expiredClaudeCredentials(), "fail", "", 0},
		{"aliased worktree helper", expiredClaudeCredentials(), "helper", "renewed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tree, home, bin := filepath.Join(root, "checkout", "tree"), filepath.Join(root, "home"), filepath.Join(root, "bin")
			config := filepath.Join(home, ".claude")
			env := map[string]string{"HOME": home, "PATH": bin + ":/usr/bin:/bin", "LANG": "C"}
			switch tc.host {
			case "rename":
				config = filepath.Join(tree, "claude")
				env["CLAUDE_CONFIG_DIR"] = config
			}
			if tc.name == "relative config from resolved worktree" {
				config = filepath.Join(root, "checkout", "claude")
				env["CLAUDE_CONFIG_DIR"] = "../claude"
			}
			for _, dir := range []string{tree, home, bin, config, filepath.Join(root, "link-parent")} {
				require.NoError(t, os.MkdirAll(dir, 0700))
			}
			if tc.credentials != "" {
				require.NoError(t, os.WriteFile(filepath.Join(config, ".credentials.json"), []byte(tc.credentials), 0600))
			}
			pwd := tree
			if tc.name == "relative config from resolved worktree" {
				pwd = filepath.Join(root, "link-parent", "tree")
				require.NoError(t, os.Symlink(tree, pwd))
			}
			program := filepath.Join(bin, "claude")
			switch tc.name {
			case "worktree launcher":
				env["PATH"] = tree + ":" + env["PATH"]
				program = filepath.Join(tree, "claude")
			case "aliased worktree launcher":
				program = filepath.Join(tree, "claude")
				aliases, err := os.MkdirTemp("/var/tmp", "sushisoup-claude-alias-")
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, os.RemoveAll(aliases)) })
				require.NoError(t, os.Symlink(program, filepath.Join(aliases, "claude")))
				env["PATH"] = aliases + ":" + env["PATH"]
			case "aliased worktree helper":
				unsafe := filepath.Join(root, "unsafe")
				require.NoError(t, os.Mkdir(unsafe, 0700))
				helper := filepath.Join(tree, "helper")
				require.NoError(t, os.WriteFile(helper, []byte("#!/bin/sh\n: > \"$HOME/unsafe\"\nexit 1\n"), 0700))
				require.NoError(t, os.Symlink(helper, filepath.Join(unsafe, "helper")))
				require.NoError(t, os.WriteFile(filepath.Join(bin, "helper"), []byte("#!/bin/sh\nexit 0\n"), 0700))
				env["PATH"] = unsafe + ":" + env["PATH"]
			}
			script := fmt.Sprintf(`#!/bin/sh
set -eu
renew() { printf %%s %s > "${CLAUDE_CONFIG_DIR:?}/.credentials.json"; }
if [ "${2:-}" = /cost ]; then
  [ "$PWD" = "$TMPDIR" ] && [ "$PWD" != %s ]
  [ "$(/bin/ls -A)" = "" ] && [ "$(/usr/bin/stat -c %%a "$TMPDIR")" = 700 ]
  [ "$(/bin/cat)" = "" ] && [ "$LANG" = C ]
  [ "$*" = '-p /cost --no-session-persistence --strict-mcp-config --setting-sources  --settings {"disableAllHooks":true}' ]
  : > "$TMPDIR/allowed"
  printf 'refresh\n' >> "$HOME/renewals"
  case %s in
    renew) renew ;;
    helper) helper; renew ;;
    fail) exit 17 ;;
    orphan) ( /bin/sleep .15; renew ) & ;;
    rename)
      /bin/mv %s %s
      /bin/mkdir %s
      renew ;;
    hang)
      /bin/sh -c 'IFS= read -r stat < /proc/self/stat; printf "%%s" "${stat%%%% *}" > "$HOME/child"; exec /bin/sleep 5' &
      wait ;;
  esac
  exit
fi
case "$TMPDIR" in /tmp/sushisoup-claude-*) ;; *) exit 21 ;; esac
directory=${CLAUDE_CONFIG_DIR:-"$HOME/.claude"}
if [ %s = renewed ]; then
  [ "$(/bin/cat "$directory/.credentials.json")" = %s ]
fi
if ( : > "$directory/forbidden" ) 2>/dev/null; then exit 22; fi
/bin/cat >/dev/null
printf '%%s' %s
`, pyshlex.Quote(renewedCredentials), pyshlex.Quote(tree), pyshlex.Quote(tc.host),
				pyshlex.Quote(config), pyshlex.Quote(config+"-original"), pyshlex.Quote(config),
				pyshlex.Quote(tc.sandbox), pyshlex.Quote(renewedCredentials),
				pyshlex.Quote("{\"type\":\"result\",\"is_error\":false,\"subtype\":\"success\",\"structured_output\":{}}\n"))
			require.NoError(t, os.WriteFile(program, []byte(script), 0700))
			o := Options{
				Engine: "claude", Argv: []string{"claude", "-p"}, Prompt: "review", Worktree: pwd,
				LogDir: filepath.Join(pwd, "logs"), Deadline: time.Now().Add(5 * time.Second), Grace: 40 * time.Millisecond,
				LookupEnv: func(key string) (string, bool) { v, ok := env[key]; return v, ok },
				Validate:  func(any) error { return nil },
			}
			if tc.name == "timeout" {
				o.claudeRenewalTimeout = 300 * time.Millisecond
			}
			if tc.name == "cancellation" {
				o.Cancelled = func() bool {
					info, err := os.Stat(filepath.Join(home, "child"))
					return err == nil && info.Size() > 0
				}
				o.OnStarted = func(int, int) error {
					t.Error("sandboxed Claude started after cancellation")
					return nil
				}
			}
			if tc.host == "orphan" {
				second := o
				second.LogDir += "-second"
				other := make(chan error, 1)
				go func() { _, err := new(Runner).Run(second); other <- err }()
				_, err := new(Runner).Run(o)
				require.NoError(t, <-other)
				require.NoError(t, err)
			} else {
				_, err := new(Runner).Run(o)
				if tc.name == "cancellation" {
					require.Equal(t, "cancelled", codeOf(err))
				} else {
					require.NoError(t, err)
				}
			}
			renewals := filepath.Join(home, "renewals")
			if tc.refreshes == 0 {
				require.NoFileExists(t, renewals)
			} else {
				raw, err := os.ReadFile(renewals)
				require.NoError(t, err)
				require.Equal(t, "refresh\n", string(raw))
			}
			require.NoFileExists(t, filepath.Join(home, "unsafe"))
			if tc.host == "hang" {
				pid, err := os.ReadFile(filepath.Join(home, "child"))
				require.NoError(t, err)
				require.NoDirExists(t, filepath.Join("/proc", string(pid)))
			}
			if tc.host == "rename" {
				require.NoFileExists(t, filepath.Join(config, ".credentials.json"))
			}
		})
	}
}

func claudeCredentials(expiry time.Time) string {
	return fmt.Sprintf(`{"claudeAiOauth":{"expiresAt":%d}}`, expiry.UnixMilli())
}

func expiredClaudeCredentials() string {
	return claudeCredentials(time.UnixMilli(1))
}

func TestClaudeResultErrorCodes(t *testing.T) {
	for _, tc := range []struct {
		status, exit int
		want         string
	}{
		{401, 1, "provider_sign_in_failed"},
		{401, 0, "provider_sign_in_failed"},
		{500, 1, "nonzero_exit"},
		{500, 0, "provider_failure"},
	} {
		t.Run(fmt.Sprintf("%d/exit%d", tc.status, tc.exit), func(t *testing.T) {
			parser := eventResult{engine: "claude"}
			_, err := parser.accept(fmt.Appendf(nil, `{"type":"result","is_error":true,"subtype":"error_during_execution","api_error_status":%d}`, tc.status))
			require.NoError(t, err)
			_, err = parser.finish(tc.exit)
			require.Equal(t, tc.want, codeOf(err))
		})
	}
}
