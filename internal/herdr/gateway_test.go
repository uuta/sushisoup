package herdr

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pyshlex"
)

func isolated(t *testing.T) *Gateway {
	t.Helper()
	root := t.TempDir()
	for _, key := range []string{"SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID", "SUSHISOUP_SLACK_WEBHOOK_URL"} {
		t.Setenv(key, "")
	}
	for _, key := range []string{"HOME", "PATH", "TMPDIR"} {
		t.Setenv(key, root)
	}
	return &Gateway{Session: "unit-session", Engine: "codex", Cwd: root, Lookup: func(key string) (string, bool) {
		switch key {
		case "HOME", "PATH", "TMPDIR":
			return root, true
		default:
			return "", false
		}
	}, UUID: func() (string, error) { return "11111111-1111-4111-8111-111111111111", nil }}
}
func TestCallTruthiness(t *testing.T) {
	for _, tc := range []struct{ raw, class, code string }{{`{"error":"boom"}`, "HerdrRejected", "unknown"}, {`{"error":{},"result":{}}`, "", ""}, {`{"error":0}`, "", ""}, {`{"error":""}`, "", ""}, {`{"result":null}`, "MalformedJSON", "malformed_json"}, {`{"error":{"code":true}}`, "HerdrRejected", "True"}, {`{"error":{"code":"agent_blocked"}}`, "AgentBlocked", "blocked"}, {`{"error":{"code":"server_not_running"}}`, "ServerAbsent", "server_absent"}} {
		t.Run(tc.raw, func(t *testing.T) {
			g := isolated(t)
			g.Transport = func(args []string, d time.Duration) (string, string, int, error) {
				if args[0] != "--session" || args[1] != "unit-session" {
					t.Fatal(args)
				}
				return tc.raw, "", 0, nil
			}
			_, err := g.Call([]string{"agent", "get", "eng-unit"}, 0)
			if tc.class == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var e *Error
			if !errors.As(err, &e) || e.Class != tc.class || e.Code != tc.code {
				t.Fatalf("%v", err)
			}
		})
	}
}
func TestSubmitClassification(t *testing.T) {
	for _, code := range []string{"server_not_running", "agent_not_found", "agent_not_running", "timeout", "unknown"} {
		t.Run(code, func(t *testing.T) {
			g := isolated(t)
			id, _ := protocolIdentity(pyjson.O("session", "unit-session", "workspace_id", "ws", "pane_id", "pane", "agent_name", "eng-unit", "terminal_id", "term"))
			g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
				switch args[3] {
				case "get":
					return `{"agent":{"name":"eng-unit","workspace_id":"ws","pane_id":"pane","terminal_id":"term","agent":"codex","agent_status":"idle"}}`, "", 0, nil
				case "explain":
					return `{"state":"idle","manifest_version":1,"matched_rule":{"id":"idle","state":"idle"}}`, "", 0, nil
				case "prompt":
					return `{"error":{"code":"` + code + `"}}`, "", 0, nil
				}
				t.Fatal(args)
				return "", "", 0, nil
			}
			_, err := g.deliver(id, "prompt")
			var e *Error
			if !errors.As(err, &e) {
				t.Fatal(err)
			}
			uncertain := code != "server_not_running" && code != "agent_not_found"
			if (e.Class == "DeliveryUncertain") != uncertain {
				t.Fatalf("%s: %+v", code, e)
			}
		})
	}
}
func TestEnvironmentScript(t *testing.T) {
	for _, tc := range []struct {
		name, engine, selection string
		set, match              bool
	}{
		{"explicit-path", "codex", "/tmp/user's env", true, true},
		{"default-path", "claude", "", false, true},
		{"disabled-file", "opencode", "", true, true},
		{"mismatch", "opencode", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := isolated(t)
			g.Engine = tc.engine
			root := t.TempDir()
			binary := filepath.Join(root, "runner's bin")
			configPath := filepath.Join(root, "user's opencode.json")
			runner, machine := "runner's identity", "machine with spaces"
			status := "0"
			if !tc.match {
				status = "1"
			}
			expectSelection := `[ "${SUSHISOUP_ENV_FILE+x}" = x ] && [ "$SUSHISOUP_ENV_FILE" = ` + pyshlex.Quote(tc.selection) + ` ] || exit 80`
			if !tc.set {
				expectSelection = `[ -z "${SUSHISOUP_ENV_FILE+x}" ] || exit 80`
			}
			config := ""
			if tc.engine == "opencode" {
				config = configPath
			}
			fake := "#!/bin/sh\n" + expectSelection + "\n" +
				`[ "${OPENCODE_CONFIG-}" = ` + pyshlex.Quote(config) + ` ] || exit 81` + "\n" +
				`[ "$#" = 5 ] && [ "$1" = check-identity ] && [ "$2" = --runner ] && [ "$3" = ` + pyshlex.Quote(runner) +
				` ] && [ "$4" = --machine ] && [ "$5" = ` + pyshlex.Quote(machine) + ` ] || exit 82` + "\n" +
				`[ -z "${SUSHISOUP_DATABASE_URL+x}${SUSHISOUP_SLACK_WEBHOOK_URL+x}" ] || exit 83` + "\nexit " + status + "\n"
			require.NoError(t, os.WriteFile(binary, []byte(fake), 0700))
			g.Binary = func() (string, error) { return binary, nil }
			g.Lookup = func(key string) (string, bool) {
				switch key {
				case "SUSHISOUP_ENV_FILE":
					return tc.selection, tc.set
				case "TMPDIR":
					return g.Cwd, true
				case "SUSHISOUP_DATABASE_URL", "SUSHISOUP_SLACK_WEBHOOK_URL":
					return "secret-sentinel", true
				}
				return "", false
			}
			g.EnvAckTimeout, g.EnvAckPollInterval = 5*time.Millisecond, time.Millisecond
			id := testIdentity()
			g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
				if args[2] == "api" {
					return `{"snapshot":{"workspaces":[],"agents":[],"panes":[{"workspace_id":"ws","pane_id":"pane","terminal_id":"term","agent":0}]}}`, "", 0, nil
				}
				require.Equal(t, []string{"pane", "run", "pane"}, args[2:5])
				path := strings.TrimPrefix(args[5], ". ")
				raw, err := os.ReadFile(path)
				require.NoError(t, err)
				require.NotContains(t, string(raw), "secret-sentinel")
				info, err := os.Stat(path)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0600), info.Mode().Perm())
				cmd := exec.Command("/bin/sh", "-c", args[5])
				cmd.Env = []string{"HOME=" + root, "SUSHISOUP_ENV_FILE=old-selection"}
				require.Equal(t, status, shellStatus(cmd.Run()))
				_, err = os.Stat(filepath.Join(filepath.Dir(path), "ready"))
				if tc.match {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, os.ErrNotExist)
				}
				return "", "", 0, nil
			}
			err := g.PrepareEnvironment(id, runner, machine, configPath)
			if tc.match {
				require.NoError(t, err)
			} else {
				require.Equal(t, "DeliveryNotAttempted", errorClass(err))
			}
			entries, err := os.ReadDir(g.Cwd)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func shellStatus(err error) string {
	if err == nil {
		return "0"
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return strconv.Itoa(exit.ExitCode())
	}
	return err.Error()
}

func TestCLIRejectsInvalidUTF8OnUnusedStream(t *testing.T) {
	for _, stream := range []string{"stdout", "stderr"} {
		t.Run("pm-herdr-bad-"+stream, func(t *testing.T) {
			g := isolated(t)
			script := filepath.Join(g.Cwd, "herdr")
			redirect := ""
			if stream == "stderr" {
				redirect = " >&2"
			}
			if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s' '{}'\nprintf '\\377'"+redirect+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			_, _, _, err := CLI([]string{"--session", "unit-session", "agent", "get", "eng-unit"}, 20*time.Second)
			if err == nil || !strings.Contains(err.Error(), "UTF-8") {
				t.Fatalf("stream was not decoded: %v", err)
			}
		})
	}
}

func TestEngineerGatewayKinds(t *testing.T) {
	for _, tc := range []struct {
		engine string
		argv   []string
	}{
		{"opencode", []string{"--standalone", "--auto"}},
		{"agy", []string{"--model", "gemini-pro-orchestrator", "--dangerously-skip-permissions", "--settings", `{"altScreenMode":"never"}`}},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			g, err := New("unit-session", tc.engine, nil, nil, nil, t.TempDir())
			require.NoError(t, err)
			g.Launchctl = nil
			g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
				if args[3] == "start" {
					prefix := []string{"--session", "unit-session", "agent", "start", "eng-unit", "--kind", tc.engine, "--pane", "pane", "--timeout", "120000", "--"}
					require.Equal(t, append(prefix, tc.argv...), args)
					return `{}`, "", 0, nil
				}
				return strings.Replace(agentReply("idle"), `"codex"`, `"`+tc.engine+`"`, 1), "", 0, nil
			}
			require.NoError(t, g.Start(testIdentity(), tc.argv))
		})
	}
	_, err := New("unit-session", "unknown", nil, nil, nil, t.TempDir())
	require.EqualError(t, err, "unsupported Engineer engine")
}

func TestBlockedAdviceByEngine(t *testing.T) {
	claude := " For directory trust, have the owner trust this worktree in Claude Code (projects[<absolute worktree path>].hasTrustDialogAccepted in ~/.claude.json). For permission blocking, inspect ~/.claude/settings.json and managed policy: bypassPermissions must be allowed and skipDangerousModePermissionPrompt true. Complete login/onboarding manually with the normal ~/.claude and retain its Herdr hook. Inspect the dialog; do not blindly answer it."
	opencode := " `opencode auth login` でログインを済ませ、`herdr integration install opencode` が入っているか確認する。ダイアログを見て判断し、機械的に答えない"
	agy := " `agy` を起動してログインを済ませ、`herdr integration install antigravity-cli` が入っているか確認する。ダイアログを見て判断し、機械的に答えない"
	for _, tc := range []struct {
		engine string
		rule   any
		want   string
	}{
		{"codex", "trust_directory", " Trust the worktrees root in ~/.codex/config.toml before retrying."},
		{"codex", nil, " Inspect the dialog; do not blindly answer it."},
		{"claude", "trust_directory", claude}, {"claude", nil, claude},
		{"opencode", "trust_directory", opencode}, {"opencode", nil, opencode},
		{"agy", nil, agy},
	} {
		t.Run(tc.engine+"/"+pyjson.Str(tc.rule), func(t *testing.T) {
			g := isolated(t)
			g.Engine = tc.engine
			require.Equal(t, tc.want, g.BlockedAdvice(tc.rule))
			if tc.engine == "opencode" {
				require.NotContains(t, g.BlockedAdvice(tc.rule), "~/.codex")
				require.NotContains(t, g.BlockedAdvice(tc.rule), "~/.claude")
			}
		})
	}
	for _, engine := range []string{"codex", "opencode", "claude", "agy"} {
		t.Run(engine+"/delivery", func(t *testing.T) {
			g := isolated(t)
			g.Engine = engine
			g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
				switch args[3] {
				case "get":
					return strings.Replace(agentReply("idle"), `"codex"`, `"`+engine+`"`, 1), "", 0, nil
				case "explain":
					return explainReply, "", 0, nil
				case "prompt":
					return agentReply("blocked"), "", 0, nil
				}
				t.Fatal(args)
				return "", "", 0, nil
			}
			got, err := g.deliver(testIdentity(), "prompt")
			require.NoError(t, err)
			want := "Engineer blocked after submission; inspect dialog"
			switch engine {
			case "claude":
				want += claude
			case "agy":
				want += agy
			}
			require.Equal(t, want, got.Get("inspection_blocker"))
			g.Transport = func([]string, time.Duration) (string, string, int, error) {
				return `{"error":{"code":"agent_blocked"}}`, "", 0, nil
			}
			_, err = g.Call([]string{"agent", "get", "eng-unit"}, 0)
			want = "Engineer is blocked; inspect the dialog; no input sent"
			switch engine {
			case "claude":
				want = "Engineer is blocked; no input sent." + claude
			case "agy":
				want = "Engineer is blocked; no input sent." + agy
			}
			require.EqualError(t, err, want)
		})
	}
}
