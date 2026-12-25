package reviewprocess

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyshlex"
)

func claudeFixture(t *testing.T) (Options, string) {
	t.Helper()
	root, home, bin := t.TempDir(), t.TempDir(), t.TempDir()
	env := map[string]string{"HOME": home, "PATH": bin + ":" + root + ":/usr/bin:/bin"}
	return Options{
		Argv: []string{"claude", "call"}, Engine: "claude", Worktree: root,
		LogDir: filepath.Join(root, "logs"), Deadline: time.Now().Add(5 * time.Second),
		LookupEnv: func(key string) (string, bool) { v, ok := env[key]; return v, ok },
		Validate:  func(any) error { return nil },
	}, filepath.Join(bin, "claude")
}

func TestLinuxClaudeSignInRenewal(t *testing.T) {
	requireReviewSandbox(t, "linux")
	for _, tc := range []struct {
		name, renewal string
		expiry        time.Duration
		explicit      bool
		localLauncher bool
		calls         int
	}{
		{name: "expired", renewal: "refresh", expiry: -time.Hour},
		{name: "expiring", renewal: "refresh", expiry: time.Minute, explicit: true},
		{name: "valid", expiry: time.Hour},
		{name: "missing file"},
		{name: "missing field"},
		{name: "failure", renewal: "fail", expiry: -time.Hour},
		{name: "hang", renewal: "hang", expiry: -time.Hour},
		{name: "leader exits", renewal: "descendant", expiry: -time.Hour},
		{name: "cancelled", renewal: "hang", expiry: -time.Hour},
		{name: "parallel", renewal: "refresh", expiry: -time.Hour, calls: 2},
		{name: "worktree launcher", localLauncher: true, expiry: -time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, program := claudeFixture(t)
			worktree := o.Worktree
			if tc.renewal == "hang" {
				o.claudeRenewalTimeout = 200 * time.Millisecond
			}
			home, _ := o.LookupEnv("HOME")
			config := filepath.Join(home, ".claude")
			if tc.explicit {
				config = filepath.Join(home, "custom")
				relative, err := filepath.Rel(o.Worktree, config)
				require.NoError(t, err)
				o.Worktree = filepath.Join(t.TempDir(), "worktree-alias")
				require.NoError(t, os.Symlink(worktree, o.Worktree))
				o.LogDir = filepath.Join(o.Worktree, "logs")
				lookup := o.LookupEnv
				o.LookupEnv = func(key string) (string, bool) {
					if key == "CLAUDE_CONFIG_DIR" {
						return relative, true
					}
					return lookup(key)
				}
			}
			require.NoError(t, os.Mkdir(config, 0700))
			credentials := filepath.Join(config, ".credentials.json")
			switch {
			case tc.expiry != 0:
				require.NoError(t, os.WriteFile(credentials, fmt.Appendf(nil, `{"claudeAiOauth":{"expiresAt":%d}}`, time.Now().Add(tc.expiry).UnixMilli()), 0600))
			case tc.name == "missing field":
				require.NoError(t, os.WriteFile(credentials, []byte(`{"claudeAiOauth":{}}`), 0600))
			}
			trace := filepath.Join(t.TempDir(), "trace")
			childPID := trace + ".pid"
			require.NoError(t, os.WriteFile(trace, nil, 0600))
			refreshed := time.Now().Add(8 * time.Hour).UnixMilli()
			model := fmt.Sprintf(`#!/bin/sh
set -eu
credentials="${CLAUDE_CONFIG_DIR:-$HOME/.claude}/.credentials.json"
if [ "$1" = -p ]; then
  printf 'renew\n' >> %s
  [ "$#" = 8 ] && [ "$1" = -p ] && [ "$2" = /cost ] &&
    [ "$3" = --no-session-persistence ] && [ "$4" = --strict-mcp-config ] &&
    [ "$5" = --setting-sources ] && [ -z "$6" ] &&
    [ "$7" = --settings ] && [ "$8" = '{"disableAllHooks":true}' ] || exit 1
  case "$PWD/" in %s/*) exit 1 ;; esac
  [ -z "$(ls -A)" ] && [ "$(stat -c %%a .)" = 700 ]
  [ -z "$(cat)" ]
  case ":$PATH:" in *:%s:*) exit 1 ;; esac
  [ "$(stat -c %%a "$TMPDIR")" = 700 ]
  mktemp "$TMPDIR/probe.XXXXXX" >/dev/null
  printf 'ready\n' >> %s
  case %s in
    fail) exit 1 ;;
    hang) exec sleep 60 ;;
    descendant) sleep 60 </dev/null >/dev/null 2>&1 & printf '%%s\n' "$!" > %s; exit 0 ;;
  esac
  if [ %d -gt 1 ]; then sleep 0.2; fi
  printf '%%s\n' '{"claudeAiOauth":{"expiresAt":%d}}' > "$credentials"
else
  if [ %s = refresh ]; then
    case "$(cat "$credentials")" in *%d*) ;; *) exit 1 ;; esac
  fi
  printf '%%s\n' '{"type":"result","is_error":false,"subtype":"success","structured_output":{}}'
fi
`, pyshlex.Quote(trace), pyshlex.Quote(worktree), pyshlex.Quote(worktree), pyshlex.Quote(trace),
				pyshlex.Quote(tc.renewal), pyshlex.Quote(childPID), tc.calls,
				refreshed, pyshlex.Quote(tc.renewal), refreshed)
			if tc.name == "cancelled" {
				o.Cancelled = func() bool {
					got, _ := os.ReadFile(trace)
					return string(got) == "renew\nready\n"
				}
			}
			if tc.localLauncher {
				program = filepath.Join(worktree, "claude")
			}
			require.NoError(t, os.WriteFile(program, []byte(model), 0700))
			o.OnStarted = func(int, int) error {
				f, err := os.OpenFile(trace, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					return err
				}
				defer f.Close()
				_, err = f.WriteString("call\n")
				return err
			}
			calls := max(tc.calls, 1)
			results := make(chan error, calls)
			for i := range calls {
				call := o
				call.LogDir = fmt.Sprintf("%s-%d", o.LogDir, i)
				go func() {
					_, err := new(Runner).Run(call)
					results <- err
				}()
			}
			for range calls {
				err := <-results
				if tc.name == "cancelled" {
					require.Equal(t, "cancelled", codeOf(err))
				} else {
					require.NoError(t, err)
				}
			}
			want := ""
			if tc.renewal != "" {
				want = "renew\nready\n"
			}
			if tc.name != "cancelled" {
				for range calls {
					want += "call\n"
				}
			}
			got, err := os.ReadFile(trace)
			require.NoError(t, err)
			require.Equal(t, want, string(got))
			if tc.renewal == "descendant" {
				pidBytes, err := os.ReadFile(childPID)
				require.NoError(t, err)
				pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
				require.NoError(t, err)
				require.Eventually(t, func() bool {
					raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
					_, state, _ := strings.Cut(string(raw), ") ")
					return os.IsNotExist(err) || strings.HasPrefix(state, "Z ")
				}, time.Second, 10*time.Millisecond, "renewal descendant is still running")
			}
		})
	}
}

func TestClaudeHostLauncherSymlinks(t *testing.T) {
	worktree, bin := t.TempDir(), t.TempDir()
	trusted := filepath.Join(bin, "trusted")
	require.NoError(t, os.WriteFile(trusted, nil, 0700))
	local := filepath.Join(worktree, "claude")
	require.NoError(t, os.WriteFile(local, nil, 0700))
	alias := filepath.Join(bin, "claude")
	require.NoError(t, os.Symlink(local, alias))
	_, err := resolveOutsideWorktree(alias, worktree, false)
	require.Error(t, err, "launcher symlink into worktree")
	require.NoError(t, os.Remove(local))
	require.NoError(t, os.Symlink(trusted, local))
	_, err = resolveOutsideWorktree(alias, worktree, false)
	require.Error(t, err, "launcher symlink through worktree")
	require.NoError(t, os.Remove(alias))
	require.NoError(t, os.Symlink(trusted, alias))
	resolved, err := resolveOutsideWorktree(alias, worktree, false)
	require.NoError(t, err)
	canonical, err := filepath.EvalSymlinks(trusted)
	require.NoError(t, err)
	require.Equal(t, canonical, resolved)
}

func TestLinuxClaudeResultFailure(t *testing.T) {
	requireReviewSandbox(t, "linux")
	for _, kind := range []string{"review", "planning"} {
		for _, tc := range []struct {
			status, exit int
			want         string
		}{
			{401, 1, "provider_sign_in_failed"},
			{401, 0, "provider_sign_in_failed"},
			{500, 1, "nonzero_exit"},
			{500, 0, "provider_failure"},
		} {
			t.Run(fmt.Sprintf("%s/%d/%d", kind, tc.status, tc.exit), func(t *testing.T) {
				o, program := claudeFixture(t)
				if kind == "planning" {
					o.planning = &planningInvocation{directory: t.TempDir()}
					o.LogDir = filepath.Join(o.planning.directory, "logs")
				}
				model := fmt.Appendf(nil, `#!/bin/sh
printf '%%s\n' '{"type":"result","is_error":true,"subtype":"success","api_error_status":%d}'
exit %d
`, tc.status, tc.exit)
				require.NoError(t, os.WriteFile(program, model, 0700))
				_, err := new(Runner).Run(o)
				require.Equal(t, tc.want, codeOf(err))
			})
		}
	}
}
