package herdr

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func TestCloseWorkspaceFullMatch(t *testing.T) {
	for _, name := range []string{"agent", "blocked-agent", "exited-agent", "agentless", "restored", "restored-agent", "agentless-pane", "agentless-path", "absent", "path", "pane", "terminal", "agent-name", "agent-pane", "agent-terminal", "engine", "extra-agent", "session", "close-failure"} {
		t.Run(name, func(t *testing.T) {
			g := isolated(t)
			id := pyjson.O("session", "unit-session", "workspace_id", "ws", "pane_id", "pane", "terminal_id", "term", "agent_name", "eng-unit")
			w := pyjson.O("workspace_id", "ws", "worktree", pyjson.O("checkout_path", "/repo/.worktrees/1"))
			p := pyjson.O("workspace_id", "ws", "pane_id", "pane", "terminal_id", "term")
			a := pyjson.O("workspace_id", "ws", "pane_id", "pane", "terminal_id", "term", "name", "eng-unit", "agent", "codex", "agent_status", "working")
			snapshot := pyjson.O("workspaces", []any{w}, "panes", []any{p}, "agents", []any{a})
			want := "mismatch"
			switch name {
			case "agent", "blocked-agent", "exited-agent":
				want = "closed"
				a.Set("agent_status", map[string]string{"agent": "working", "blocked-agent": "blocked", "exited-agent": "exited"}[name])
			case "agentless":
				snapshot.Set("agents", []any{})
				want = "closed"
			case "restored", "restored-agent", "agentless-pane", "agentless-path":
				p.Set("terminal_id", "restored-term")
				if name != "restored-agent" {
					snapshot.Set("agents", []any{})
				}
				switch name {
				case "restored":
					want = "closed"
				case "agentless-pane":
					p.Set("pane_id", "other")
				case "agentless-path":
					w.Set("worktree", pyjson.O("checkout_path", "/other"))
				}
			case "absent":
				snapshot.Set("workspaces", []any{})
				want = "absent"
			case "path":
				w.Set("worktree", pyjson.O("checkout_path", "/other"))
			case "pane":
				p.Set("pane_id", "other")
			case "terminal":
				p.Set("terminal_id", "other")
			case "agent-name":
				a.Set("name", "other")
			case "agent-pane":
				a.Set("pane_id", "other")
			case "agent-terminal":
				a.Set("terminal_id", "other")
			case "engine":
				a.Set("agent", "claude")
			case "extra-agent":
				snapshot.Set("agents", []any{a, a.Copy()})
			case "session":
				id.Set("session", "other")
			case "close-failure":
				want = ""
			}
			calls := 0
			g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
				calls++
				require.Equal(t, []string{"--session", "unit-session", "workspace", "close", "ws"}, args)
				if name == "close-failure" {
					return "", "", 0, Failure(ClassHerdrTimeout, "timeout", nil)
				}
				return `{}`, "", 0, nil
			}
			state, reason, err := g.closeWorkspace(id, "/repo/.worktrees/1", snapshot)
			if name == "session" || name == "close-failure" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, want, state)
				require.NotEmpty(t, reason)
			}
			expectedCalls := 0
			if want == "closed" || name == "close-failure" {
				expectedCalls = 1
			}
			require.Equal(t, expectedCalls, calls)
		})
	}
}

func TestCleanupSnapshotRejectsMalformedJSON(t *testing.T) {
	for _, raw := range []string{`{`, `[]`, `{"snapshot":{}}`, `{"snapshot":{"workspaces":[],"panes":[],"agents":[null]}}`} {
		t.Run(raw, func(t *testing.T) {
			g := isolated(t)
			g.Transport = func(args []string, _ time.Duration) (string, string, int, error) {
				require.Equal(t, []string{"--session", "unit-session", "api", "snapshot"}, args)
				return raw, "", 0, nil
			}
			snapshot, err := g.snapshot()
			require.Nil(t, snapshot)
			var typed *Error
			require.ErrorAs(t, err, &typed)
			require.Equal(t, "MalformedJSON", typed.Class)
		})
	}
}
