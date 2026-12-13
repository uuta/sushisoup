package herdr

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func TestSessionObservationAndDelivery(t *testing.T) {
	valid := pyjson.O("source", "herdr:codex", "agent", "codex", "kind", "id", "value", "session-A")
	reports := []any{valid, nil, pyjson.O("source", "herdr:codex", "agent", "codex", "kind", "path", "value", "/ignored")}
	for _, key := range []string{"source", "agent", "value", "kind"} {
		for _, value := range []any{nil, "", 42, false} {
			report := valid.Copy()
			if value == nil {
				report.Delete(key)
			} else {
				report.Set(key, value)
			}
			reports = append(reports, report)
		}
	}
	for i, report := range reports {
		t.Run(pyjson.Str(i), func(t *testing.T) {
			id := pyjson.O("session", "unit-session", "workspace_id", "ws", "pane_id", "pane", "agent_name", "eng-unit", "terminal_id", "term")
			agent := pyjson.O("name", "eng-unit", "workspace_id", "ws", "pane_id", "pane", "terminal_id", "term", "agent", "codex", "agent_status", "working", "agent_session", report)
			calls := 0
			g := isolated(t)
			g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
				calls++
				var result *pyjson.Object
				switch args[3] {
				case "get":
					result = pyjson.O("agent", agent)
				case "explain":
					result = pyjson.O("state", "idle", "manifest_version", 1, "matched_rule", pyjson.O("id", "idle", "state", "idle"))
				case "prompt":
					submitted := agent.Copy()
					submitted.Set("agent_status", "working")
					result = pyjson.O("agent", submitted)
				default:
					t.Fatalf("unexpected call %v", args)
				}
				raw, err := pyjson.Encode(result, pyjson.CompactASCII)
				require.NoError(t, err)
				return string(raw), "", 0, nil
			}
			want := ""
			if i == 0 {
				want = "session-A"
			}
			got, err := g.ObserveSession(id)
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.Equal(t, 1, calls)
			agent.Set("agent_status", "idle")
			receipt, err := g.deliver(id, "step")
			require.NoError(t, err)
			got, _ = receipt.Get("session_id").(string)
			require.Equal(t, want, got)
		})
	}
}
