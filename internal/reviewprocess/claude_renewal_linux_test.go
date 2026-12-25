package reviewprocess

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyshlex"
	"github.com/uuta/sushisoup/internal/runtimeenv"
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
		{"config replaced during renewal", expiredClaudeCredentials(), "rename", "", 1},
		{"runtime env linked during renewal", expiredClaudeCredentials(), "link", "", 1},
		{"launcher alias replaced during renewal", expiredClaudeCredentials(), "replace-alias", "", 1},
		{"worktree config", expiredClaudeCredentials(), "fail", "", 0},
		{"aliased config from worktree", expiredClaudeCredentials(), "fail", "", 0},
		{"credential symlink", expiredClaudeCredentials(), "fail", "", 0},
		{"relative config from resolved worktree", expiredClaudeCredentials(), "renew", "renewed", 1},
		{"worktree launcher", expiredClaudeCredentials(), "fail", "", 0},
		{"aliased worktree launcher", expiredClaudeCredentials(), "fail", "", 0},
		{"aliased worktree helper", expiredClaudeCredentials(), "helper", "renewed", 1},
		{"search-only runtime", expiredClaudeCredentials(), "helper", "renewed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.name == "aliased config from worktree" {
				var err error
				root, err = os.MkdirTemp("/var/tmp", "sushisoup-claude-config-alias-")
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })
			}
			tree, home, bin := filepath.Join(root, "checkout", "tree"), filepath.Join(root, "home"), filepath.Join(root, "bin")
			config := filepath.Join(home, ".claude")
			env := map[string]string{"HOME": home, "PATH": bin + ":/usr/bin:/bin", "LANG": "C"}
			switch tc.host {
			case "rename":
				env["CLAUDE_CONFIG_DIR"] = config
			}
			switch tc.name {
			case "worktree config":
				config = filepath.Join(tree, "claude")
				env["CLAUDE_CONFIG_DIR"] = config
			case "aliased config from worktree":
				env["CLAUDE_CONFIG_DIR"] = filepath.Join(tree, "profile")
			}
			if tc.name == "relative config from resolved worktree" {
				config = filepath.Join(root, "checkout", "claude")
				env["CLAUDE_CONFIG_DIR"] = "../claude"
			}
			for _, dir := range []string{tree, home, bin, config, filepath.Join(root, "link-parent")} {
				require.NoError(t, os.MkdirAll(dir, 0700))
			}
			if tc.credentials != "" {
				credential := filepath.Join(config, ".credentials.json")
				target := credential
				if tc.name == "credential symlink" {
					target = filepath.Join(home, "other-credentials")
					require.NoError(t, os.Symlink(target, credential))
				}
				require.NoError(t, os.WriteFile(target, []byte(tc.credentials), 0600))
			}
			if tc.name == "aliased config from worktree" {
				require.NoError(t, os.Symlink(config, env["CLAUDE_CONFIG_DIR"]))
			}
			pwd := tree
			if tc.name == "relative config from resolved worktree" {
				pwd = filepath.Join(root, "link-parent", "tree")
				require.NoError(t, os.Symlink(tree, pwd))
			}
			program := filepath.Join(bin, "claude")
			var launcherAlias string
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
			case "search-only runtime":
				runtimeBin := filepath.Join(root, "runtime")
				require.NoError(t, os.Mkdir(runtimeBin, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(runtimeBin, "helper"), []byte("#!/bin/sh\nexit 0\n"), 0700))
				require.NoError(t, os.Chmod(runtimeBin, 0100))
				t.Cleanup(func() { require.NoError(t, os.Chmod(runtimeBin, 0700)) })
				env["PATH"] = runtimeBin + ":" + env["PATH"]
			case "launcher alias replaced during renewal":
				aliases, err := os.MkdirTemp("/var/tmp", "sushisoup-claude-alias-")
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, os.RemoveAll(aliases)) })
				launcherAlias = filepath.Join(aliases, "claude")
				require.NoError(t, os.Symlink(program, launcherAlias))
				env["PATH"] = aliases + ":" + env["PATH"]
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
    link) /bin/ln "$HOME/runner.env" "$HOME/alias"; renew ;;
    replace-alias) /bin/ln -sfn /bin/true %s; renew ;;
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
				pyshlex.Quote(launcherAlias),
				pyshlex.Quote(tc.sandbox), pyshlex.Quote(renewedCredentials),
				pyshlex.Quote("{\"type\":\"result\",\"is_error\":false,\"subtype\":\"success\",\"structured_output\":{}}\n"))
			require.NoError(t, os.WriteFile(program, []byte(script), 0700))
			o := Options{
				Engine: "claude", Argv: []string{"claude", "-p"}, Prompt: "review", Worktree: pwd,
				LogDir: filepath.Join(pwd, "logs"), Deadline: time.Now().Add(5 * time.Second), Grace: 40 * time.Millisecond,
				LookupEnv: func(key string) (string, bool) { v, ok := env[key]; return v, ok },
				Validate:  func(any) error { return nil },
			}
			if tc.host == "link" {
				envFile := filepath.Join(home, "runner.env")
				require.NoError(t, os.WriteFile(envFile, []byte("FIXTURE=fixture"), 0600))
				info, err := os.Stat(envFile)
				require.NoError(t, err)
				o.RuntimeEnvFile = &runtimeenv.FileIdentity{Path: envFile, Info: info}
			}
			if tc.host == "replace-alias" {
				scratch := t.TempDir()
				o.planning = &planningInvocation{directory: scratch}
				o.LogDir = filepath.Join(scratch, "logs")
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
				switch tc.host {
				case "link", "rename", "replace-alias":
					require.Equal(t, "claude_read_only_sandbox_unavailable", codeOf(err))
				default:
					if tc.name == "cancellation" {
						require.Equal(t, "cancelled", codeOf(err))
					} else {
						require.NoError(t, err)
					}
				}
			}
			renewals := filepath.Join(home, "renewals")
			if tc.refreshes == 0 {
				require.NoFileExists(t, renewals)
			} else {
				raw, err := os.ReadFile(renewals)
				diag, _ := os.ReadFile(filepath.Join(home, "fixture-errors"))
				require.NoError(t, err, "%s", diag)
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
				raw, err := os.ReadFile(filepath.Join(config+"-original", ".credentials.json"))
				require.NoError(t, err)
				require.Equal(t, renewedCredentials, string(raw))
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

func TestClaudeRenewalMountApproval(t *testing.T) {
	checkout := mountFilePath{device: "8:1", path: "/checkout"}
	nested := mountFilePath{device: "8:2", path: "/"}
	protected := map[mountFilePath]struct{}{checkout: {}, nested: {}}
	for _, tc := range []struct {
		name  string
		extra []hostMount
		safe  bool
	}{
		{"canonical path hidden", nil, true},
		{"unrelated runtime", []hostMount{{device: "8:1", root: "/tools", point: "/runtime", parent: "root"}}, true},
		{"checkout alias", []hostMount{{device: "8:1", root: "/checkout", point: "/runtime", parent: "root"}}, false},
		{"checkout subtree alias", []hostMount{{device: "8:1", root: "/checkout/bin", point: "/runtime", parent: "root"}}, false},
		{"checkout ancestor alias", []hostMount{{device: "8:1", root: "/", point: "/runtime", parent: "root"}}, false},
		{"nested filesystem alias", []hostMount{{device: "8:2", root: "/bin", point: "/runtime", parent: "root"}}, false},
		{"covered alias", []hostMount{
			{device: "8:1", root: "/checkout", point: "/runtime", parent: "root"},
			{device: "0:9", root: "/", point: "/runtime", parent: "0"},
		}, true},
		{"propagating view", []hostMount{{device: "8:3", root: "/", point: "/runtime", parent: "root", propagates: true}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mounts := map[string]hostMount{
				"root":   {device: "8:1", root: "/", point: "/"},
				"hidden": {device: "0:8", root: "/", point: "/checkout", parent: "root"},
			}
			for i, mount := range tc.extra {
				mounts[fmt.Sprint(i)] = mount
			}
			require.Equal(t, tc.safe, renewalMountsHideCheckout(mounts, protected))
		})
	}
}

func TestClaudeRenewalRunnerExit(t *testing.T) {
	const helperRoot = "SUSHISOUP_TEST_CLAUDE_RENEWAL_ROOT"
	if root := os.Getenv(helperRoot); root != "" {
		profile := filepath.Join(root, "profile")
		config, err := os.Open(profile)
		require.NoError(t, err)
		defer config.Close()
		program := filepath.Join(root, "claude")
		o := Options{Deadline: time.Now().Add(10 * time.Second), Cancelled: func() bool { return false }}
		renewClaude(o, config, profile, program, program, filepath.Join(root, "worktree"), []string{"HOME=" + root, "PATH=/usr/bin:/bin"})
		return
	}
	requireReviewSandbox(t, "linux")
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "worktree"), 0700))
	require.NoError(t, os.Mkdir(filepath.Join(root, "profile"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "profile", ".credentials.json"), []byte(expiredClaudeCredentials()), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "claude"), []byte(`#!/bin/sh
/bin/sh -c 'IFS= read -r stat < /proc/self/stat; printf "%s" "${stat%% *}" > "$HOME/child"; exec /bin/sleep 8' &
wait
`), 0700))
	self, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(self, "-test.run=^TestClaudeRenewalRunnerExit$")
	cmd.Env = []string{helperRoot + "=" + root}
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	var pid []byte
	require.Eventually(t, func() bool {
		pid, _ = os.ReadFile(filepath.Join(root, "child"))
		return len(pid) != 0
	}, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, cmd.Process.Kill())
	require.Error(t, cmd.Wait())
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join("/proc", string(pid)))
		return os.IsNotExist(err)
	}, 2*time.Second, 10*time.Millisecond)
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
