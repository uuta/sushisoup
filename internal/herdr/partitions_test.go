package herdr

import (
	"errors"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const explainReply = `{"state":"idle","manifest_version":"fixture-v1","matched_rule":{"id":"matched-idle","state":"idle","matched":true}}`

func testIdentity() *pyjson.Object {
	return pyjson.O("session", "unit-session", "workspace_id", "ws", "pane_id", "pane", "terminal_id", "term", "agent_name", "eng-unit")
}
func agentReply(state string) string {
	return `{"agent":{"name":"eng-unit","workspace_id":"ws","pane_id":"pane","terminal_id":"term","agent":"codex","agent_status":"` + state + `"}}`
}
func errorClass(err error) string {
	if err == nil {
		return ""
	}
	var h *Error
	if errors.As(err, &h) {
		return h.Class
	}
	var r *reviewprotocol.Error
	if errors.As(err, &r) {
		return r.Class
	}
	return err.Error()
}

// Literals replace app.herdr_gateway.HerdrGateway precheck truth semantics.
func TestTruthPartitions(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
		allowed        bool
	}{
		{"matched-absent", `,"matched":true`, ``, true}, {"matched-null", `"matched":true`, `"matched":null`, false}, {"matched-zero", `"matched":true`, `"matched":0`, false}, {"matched-string", `"matched":true`, `"matched":"no"`, true},
		{"id-empty", `"id":"matched-idle"`, `"id":""`, false}, {"id-number", `"id":"matched-idle"`, `"id":3`, true},
		{"manifest-empty", `"manifest_version":"fixture-v1"`, `"manifest_version":""`, false}, {"manifest-object", `"manifest_version":"fixture-v1"`, `"manifest_version":{"v":1}`, true},
		{"skip-string", `"manifest_version":"fixture-v1"`, `"skip_state_update":"yes","manifest_version":"fixture-v1"`, false}, {"skip-zero", `"manifest_version":"fixture-v1"`, `"skip_state_update":0,"manifest_version":"fixture-v1"`, true},
		{"screen-string", `"manifest_version":"fixture-v1"`, `"screen_detection_skipped":"yes","manifest_version":"fixture-v1"`, false}, {"screen-zero", `"manifest_version":"fixture-v1"`, `"screen_detection_skipped":0,"manifest_version":"fixture-v1"`, true},
		{"fallback", `"manifest_version":"fixture-v1"`, `"fallback_reason":"default_known_agent_idle_fallback","manifest_version":"fixture-v1"`, false},
	} {
		t.Run("pm-herdr-truth-"+tc.name, func(t *testing.T) {
			g := isolated(t)
			calls := 0
			g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
				calls++
				if args[3] == "get" {
					return agentReply("idle"), "", 0, nil
				}
				return strings.Replace(explainReply, tc.from, tc.to, 1), "", 0, nil
			}
			got, err := g.Precheck(testIdentity())
			require.Equal(t, 2, calls)
			if tc.allowed {
				require.NoError(t, err)
				require.NotNil(t, got)
			} else {
				require.Equal(t, "DeliveryNotAttempted", errorClass(err))
			}
		})
	}
}
func TestPrecheckPartitions(t *testing.T) {
	for _, tc := range []struct{ state, class string }{{"idle", ""}, {"done", ""}, {"blocked", "AgentBlocked"}, {"unknown", "AgentUnknown"}, {"working", "DeliveryNotAttempted"}} {
		t.Run("pm-herdr-precheck-"+tc.state, func(t *testing.T) {
			g := isolated(t)
			g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
				if args[3] == "get" {
					return agentReply(tc.state), "", 0, nil
				}
				return explainReply, "", 0, nil
			}
			_, err := g.Precheck(testIdentity())
			require.Equal(t, tc.class, errorClass(err))
		})
	}
}
func TestAgyIdleFooterPrecheck(t *testing.T) {
	const footerRule = `{"id":"esc_cancel_footer_working","region":"bottom_non_empty_lines(2)","state":"working","matched":false,"evidence":{"region_preview":"──────\n? for shortcuts"}}`
	const fallback = `{"state":"idle","manifest_version":"2026.10.05.1","matched_rule":null,"fallback_reason":"default_known_agent_idle_fallback","skip_state_update":false,"screen_detection_skipped":false,"evaluated_rules":[` + footerRule + `,{"id":"trust_prompt","state":"blocked","matched":false}]}`
	for _, tc := range []struct {
		name, engine, state, explain string
		wantClass                    string
	}{
		{"idle", "agy", "idle", fallback, ""},
		{"done", "agy", "done", fallback, ""},
		{"explain-done", "agy", "idle", strings.Replace(fallback, `"state":"idle"`, `"state":"done"`, 1), ""},
		{"future-idle-rule", "agy", "idle", explainReply, ""},
		{"other-codex", "codex", "idle", fallback, "DeliveryNotAttempted"},
		{"other-claude", "claude", "idle", fallback, "DeliveryNotAttempted"},
		{"other-opencode", "opencode", "idle", fallback, "DeliveryNotAttempted"},
		{"still-working", "agy", "working", fallback, "DeliveryNotAttempted"},
		{"explain-working", "agy", "idle", strings.Replace(fallback, `"state":"idle"`, `"state":"working"`, 1), "DeliveryNotAttempted"},
		{"blocked", "agy", "blocked", fallback, "AgentBlocked"},
		{"empty-pane", "agy", "idle", strings.Replace(fallback, `──────\n? for shortcuts`, "", 1), "DeliveryNotAttempted"},
		{"shell", "agy", "idle", strings.Replace(fallback, `──────\n? for shortcuts`, "$ echo ? for shortcuts", 1), "DeliveryNotAttempted"},
		{"wrong-region", "agy", "idle", strings.Replace(fallback, "bottom_non_empty_lines(2)", "bottom_non_empty_lines(3)", 1), "DeliveryNotAttempted"},
		{"other-rule-matched", "agy", "idle", strings.Replace(fallback, `"state":"blocked","matched":false`, `"state":"blocked","matched":true`, 1), "DeliveryNotAttempted"},
		{"rule-match-missing", "agy", "idle", strings.Replace(fallback, `"state":"blocked","matched":false`, `"state":"blocked"`, 1), "DeliveryNotAttempted"},
		{"no-rules", "agy", "idle", strings.Replace(fallback, footerRule+`,{"id":"trust_prompt","state":"blocked","matched":false}`, "", 1), "DeliveryNotAttempted"},
		{"no-version", "agy", "idle", strings.Replace(fallback, "2026.10.05.1", "", 1), "DeliveryNotAttempted"},
		{"skipped-update", "agy", "idle", strings.Replace(fallback, `"skip_state_update":false`, `"skip_state_update":true`, 1), "DeliveryNotAttempted"},
		{"skipped-detection", "agy", "idle", strings.Replace(fallback, `"screen_detection_skipped":false`, `"screen_detection_skipped":true`, 1), "DeliveryNotAttempted"},
		{"missing-rule", "agy", "idle", strings.Replace(fallback, `"matched_rule":null,`, "", 1), "DeliveryNotAttempted"},
		{"wrong-fallback", "agy", "idle", strings.Replace(fallback, "default_known_agent_idle_fallback", "other", 1), "DeliveryNotAttempted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := isolated(t)
			g.Engine = tc.engine
			g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
				if args[3] == "get" {
					return strings.Replace(agentReply(tc.state), `"codex"`, `"`+tc.engine+`"`, 1), "", 0, nil
				}
				require.Equal(t, "explain", args[3])
				return tc.explain, "", 0, nil
			}
			_, err := g.Precheck(testIdentity())
			require.Equal(t, tc.wantClass, errorClass(err))
		})
	}
}

func TestCallPartitions(t *testing.T) {
	for _, tc := range []struct {
		name, raw, stderr string
		code              int
		class             string
	}{
		{"error-empty-object", `{"error":{}}`, "", 0, ""}, {"error-zero", `{"error":0}`, "", 0, ""}, {"error-empty-string", `{"error":""}`, "", 0, ""}, {"error-string", `{"error":"boom"}`, "", 0, "HerdrRejected"},
		{"result-null", `{"result":null}`, "", 0, "MalformedJSON"}, {"result-number", `{"result":1}`, "", 0, "MalformedJSON"}, {"malformed", "{", "", 0, "MalformedJSON"}, {"array", "[]", "", 0, "MalformedJSON"}, {"stderr", "bad", `{"error":{"code":"timeout"}}`, 1, "HerdrTimeout"},
	} {
		t.Run("pm-herdr-call-"+tc.name, func(t *testing.T) {
			g := isolated(t)
			g.Transport = func([]string, time.Duration) (string, string, int, error) { return tc.raw, tc.stderr, tc.code, nil }
			_, err := g.Call([]string{"agent", "get", "eng-unit"}, 0)
			require.Equal(t, tc.class, errorClass(err))
		})
	}
	for _, code := range []string{"agent_not_found", "agent_name_not_found", "agent_not_running", "agent_pane_not_found", "pane_not_found", "workspace_not_found"} {
		t.Run("pm-herdr-missing-"+code, func(t *testing.T) {
			g := isolated(t)
			g.Transport = func([]string, time.Duration) (string, string, int, error) {
				return `{"error":{"code":"` + code + `"}}`, "", 0, nil
			}
			_, err := g.Verify(testIdentity())
			require.Equal(t, "MissingAgent", errorClass(err))
		})
	}
}
func TestPanePartitions(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		busy        bool
	}{{"null", "null", false}, {"zero", "0", false}, {"empty-string", `""`, false}, {"empty-object", `{}`, false}, {"string", `"busy"`, true}, {"object", `{"name":"busy"}`, true}} {
		t.Run("pm-herdr-pane-agent-"+tc.name, func(t *testing.T) {
			g := isolated(t)
			calls := 0
			g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
				calls++
				if args[2] == "api" {
					return `{"snapshot":{"workspaces":[],"agents":[],"panes":[{"workspace_id":"ws","pane_id":"pane","terminal_id":"term","agent":` + tc.value + `}]}}`, "", 0, nil
				}
				path := strings.TrimPrefix(args[5], ". ")
				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "ready"), nil, 0600))
				return "", "", 0, nil
			}
			err := g.PrepareEnvironment(testIdentity(), "runner", "machine", "")
			if tc.busy {
				require.Equal(t, "ReplacedAgent", errorClass(err))
				require.Equal(t, 1, calls)
			} else {
				require.NoError(t, err)
				require.Equal(t, 2, calls)
			}
		})
	}
	t.Run("pm-herdr-env-timeout", func(t *testing.T) {
		g := isolated(t)
		g.EnvAckTimeout = time.Millisecond
		g.EnvAckPollInterval = 100 * time.Microsecond
		g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
			if args[2] == "api" {
				return `{"snapshot":{"workspaces":[],"agents":[],"panes":[{"workspace_id":"ws","pane_id":"pane","terminal_id":"term"}]}}`, "", 0, nil
			}
			return "", "", 0, nil
		}
		require.Equal(t, "DeliveryNotAttempted", errorClass(g.PrepareEnvironment(testIdentity(), "runner", "machine", "")))
		entries, err := os.ReadDir(g.Cwd)
		require.NoError(t, err)
		require.Empty(t, entries)
	})
}
func TestSubmitPartitions(t *testing.T) {
	for _, tc := range []struct {
		name, reply, class string
		timeout            bool
	}{
		{"stored", agentReply("working"), "", false}, {"blocked-after-submit", agentReply("blocked"), "", false},
		{"submit-identity", strings.Replace(agentReply("working"), `"terminal_id":"term"`, `"terminal_id":"replacement"`, 1), "DeliveryUncertain", false},
		{"submit-no-status", strings.Replace(agentReply("working"), `,"agent_status":"working"`, "", 1), "DeliveryUncertain", false},
		{"submit-idle", agentReply("idle"), "DeliveryUncertain", false}, {"agent-object-after-submit", `{"agent":12}`, "AttributeError", false},
		{"malformed-after-submit", "{", "DeliveryUncertain", false}, {"not-running-after-submit", `{"error":{"code":"agent_not_running"}}`, "DeliveryUncertain", false},
		{"timeout-after-submit", `{"error":{"code":"timeout"}}`, "DeliveryUncertain", false}, {"unknown-after-submit", `{"error":{"code":"other"}}`, "DeliveryUncertain", false},
		{"server-absent-after-submit", `{"error":{"code":"server_not_running"}}`, "ServerAbsent", false}, {"submit-timeout", "", "DeliveryUncertain", true},
	} {
		t.Run("pm-herdr-"+tc.name, func(t *testing.T) {
			g := isolated(t)
			calls := 0
			g.Transport = func(args []string, d time.Duration) (string, string, int, error) {
				calls++
				switch args[3] {
				case "get":
					return agentReply("idle"), "", 0, nil
				case "explain":
					return explainReply, "", 0, nil
				case "prompt":
					require.Equal(t, 20*time.Second, d)
					require.Equal(t, []string{"--wait", "--until", "working", "--until", "blocked", "--timeout", "15000"}, args[6:])
					if tc.timeout {
						return "", "", 0, Failure(ClassHerdrTimeout, "timeout", nil)
					}
					return tc.reply, "", 0, nil
				}
				t.Fatal(args)
				return "", "", 0, nil
			}
			got, err := g.deliver(testIdentity(), "prompt")
			require.Equal(t, tc.class, errorClass(err))
			require.Equal(t, 4, calls)
			if tc.class == "" {
				require.NotNil(t, got.Get("submit"))
				require.NotNil(t, got.Get("precheck"))
				require.Equal(t, tc.name == "blocked-after-submit", pyjson.Truthy(got.Get("inspection_blocker")))
			}
		})
	}
}
func TestStartPartitions(t *testing.T) {
	for _, tc := range []struct{ name, reply, class string }{{"start-rearm", `{"error":{"code":"agent_pane_busy"}}`, "StartNotAttempted"}, {"start-not-ready", `{"error":{"code":"agent_not_ready"}}`, "DeliveryNotAttempted"}, {"start", `{}`, ""}} {
		t.Run("pm-herdr-"+tc.name, func(t *testing.T) {
			g := isolated(t)
			calls := 0
			g.Transport = func(args []string, d time.Duration) (string, string, int, error) {
				calls++
				switch args[3] {
				case "start":
					require.Equal(t, 125*time.Second, d)
					require.Equal(t, []string{"--session", "unit-session", "agent", "start", "eng-unit", "--kind", "codex", "--pane", "pane", "--timeout", "120000", "--", "-m", "model"}, args)
					return tc.reply, "", 0, nil
				case "get":
					return agentReply("idle"), "", 0, nil
				default:
					return explainReply, "", 0, nil
				}
			}
			require.Equal(t, tc.class, errorClass(g.Start(testIdentity(), []string{"-m", "model"})))
			want := 2
			if tc.name == "start-rearm" {
				want = 1
			}
			if tc.name == "start-not-ready" {
				want = 3
			}
			require.Equal(t, want, calls)
		})
	}
}

func TestOpenPartitions(t *testing.T) {
	const empty = `{"snapshot":{"workspaces":[],"panes":[],"agents":[]}}`
	const opened = `{"workspace":{"workspace_id":"ws","worktree":{"checkout_path":"/wt"}},"root_pane":{"workspace_id":"ws","pane_id":"pane","terminal_id":"term"},"already_open":false}`
	for _, tc := range []struct{ name, from, to, class string }{
		{"first-binding", "", "", ""}, {"already-open", `"already_open":false`, `"already_open":true`, ""},
		{"worktree-string", `"worktree":{"checkout_path":"/wt"}`, `"worktree":"truthy"`, "AttributeError"},
		{"missing-pane", `"pane_id":"pane",`, "", "CreationAmbiguous"}, {"missing-terminal", `,"terminal_id":"term"`, "", "CreationAmbiguous"},
		{"nonstring-pane", `"pane_id":"pane"`, `"pane_id":1`, "MalformedJSON"}, {"nonstring-terminal", `"terminal_id":"term"`, `"terminal_id":1`, "MalformedJSON"},
		// The invalid workspace identity must be rejected before checking pane coordinates.
		{"leading-dash-workspace", `"workspace_id":"ws"`, `"workspace_id":"-ws"`, "MalformedJSON"},
		{"workspace-before-coordinates", `"workspace_id":"ws","worktree":{"checkout_path":"/wt"}`, `"workspace_id":1,"worktree":{"checkout_path":"/mismatch"}`, "MalformedJSON"},
		{"pane-before-terminal", `"pane_id":"pane","terminal_id":"term"`, `"pane_id":1`, "MalformedJSON"},
		{"ambiguous-open", opened, "{", "CreationAmbiguous"},
		{"reconcile-worktree-string", opened, "{", "AttributeError"},
	} {
		t.Run("pm-herdr-open-"+tc.name, func(t *testing.T) {
			g := isolated(t)
			calls := 0
			g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
				calls++
				if args[2] == "api" {
					if calls == 3 && tc.name == "reconcile-worktree-string" {
						return `{"snapshot":{"workspaces":[{"worktree":"truthy"}],"panes":[],"agents":[]}}`, "", 0, nil
					}
					return empty, "", 0, nil
				}
				reply := opened
				if tc.from != "" {
					reply = strings.Replace(reply, tc.from, tc.to, 1)
				}
				return reply, "", 0, nil
			}
			got, err := g.Open("/wt", "/root")
			require.Equal(t, tc.class, errorClass(err))
			if tc.name == "leading-dash-workspace" {
				require.ErrorContains(t, err, "Herdr returned an invalid identity")
			}
			if tc.class == "" {
				require.Equal(t, tc.name != "already-open", got.Created)
				require.Equal(t, "ws", got.Identity.WorkspaceID)
				require.Equal(t, "eng-1111111111114111811111111111", got.Identity.AgentName)
			}
		})
	}
}
func TestRollbackPartitions(t *testing.T) {
	for _, name := range []string{"created", "existing", "occupied", "replaced"} {
		t.Run("pm-herdr-rollback-"+name, func(t *testing.T) {
			g := isolated(t)
			calls := 0
			g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
				calls++
				if args[2] == "workspace" {
					require.Equal(t, "created", name)
					require.Equal(t, []string{"--session", "unit-session", "workspace", "close", "ws"}, args)
					return `{}`, "", 0, nil
				}
				pane := `{"workspace_id":"ws","pane_id":"pane","terminal_id":"term"}`
				if name == "occupied" {
					pane = strings.Replace(pane, `"term"`, `"term","agent":"busy"`, 1)
				}
				if name == "replaced" {
					pane = strings.Replace(pane, `"term"`, `"other"`, 1)
				}
				return `{"snapshot":{"workspaces":[],"agents":[],"panes":[` + pane + `]}}`, "", 0, nil
			}
			err := g.Rollback(Opened{sessionIdentity(testIdentity()), name != "existing"})
			if name == "occupied" || name == "replaced" {
				require.Equal(t, "CreationAmbiguous", errorClass(err))
				require.Equal(t, 1, calls)
			} else {
				require.NoError(t, err)
				want := 2
				if name == "existing" {
					want = 0
				}
				require.Equal(t, want, calls)
			}
		})
	}
}
func TestSessionPartitions(t *testing.T) {
	for _, tc := range []struct {
		name, session string
		present       bool
		class         string
	}{{"default-session", "", false, ""}, {"empty-session", "", true, "LegacyIdentity"}, {"reserved-session", "default", true, "LegacyIdentity"}} {
		t.Run("pm-herdr-"+tc.name, func(t *testing.T) {
			g, err := New("", "", func(string) (string, bool) { return tc.session, tc.present }, nil, nil, t.TempDir())
			require.Equal(t, tc.class, errorClass(err))
			if err == nil {
				require.Equal(t, "sushisoup", g.Session)
			}
		})
	}
}

func TestVerifyPartitions(t *testing.T) {
	for _, key := range []string{"name", "workspace_id", "pane_id", "terminal_id", "agent"} {
		t.Run(key, func(t *testing.T) {
			g := isolated(t)
			doc, err := pyjson.Decode([]byte(agentReply("idle")))
			require.NoError(t, err)
			object(object(doc).Get("agent")).Set(key, "replacement")
			raw, err := pyjson.Encode(doc, pyjson.CompactASCII)
			require.NoError(t, err)
			g.Transport = func([]string, time.Duration) (string, string, int, error) { return string(raw), "", 0, nil }
			_, err = g.Verify(testIdentity())
			require.Equal(t, "ReplacedAgent", errorClass(err))
		})
	}
}
func TestNonfiniteEvidence(t *testing.T) {
	g := isolated(t)
	g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
		if args[3] == "get" {
			return agentReply("idle"), "", 0, nil
		}
		return strings.Replace(explainReply, `"fixture-v1"`, `NaN`, 1), "", 0, nil
	}
	got, err := g.Precheck(testIdentity())
	require.NoError(t, err)
	require.True(t, math.IsNaN(got.Get("manifest_version").(float64)))
}
