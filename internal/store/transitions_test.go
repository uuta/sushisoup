package store

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/slack"
)

func TestRunTransitionPolicy(t *testing.T) {
	for previous := range runTransitions {
		if previous == "" || previous == "cancelled" {
			continue
		}
		require.True(t, allowedRunTransition(previous, "done"), previous)
		require.Equal(t, previous != "ready" && previous != "pm_started", allowedRunTransition(previous, "cancelled"), previous)
	}
	for _, next := range []string{"claimed", "engineering", "fixing", "pr_watching"} {
		require.False(t, allowedRunTransition("blocked", next), next)
	}
	require.True(t, allowedRunTransition("cancelled", "ready"))
	require.False(t, allowedRunTransition("done", "done"))
	require.False(t, allowedRunTransition("unknown", "done"))
	require.True(t, allowedRunTransition("blocked", "ready"))
	require.True(t, allowedRunTransition("blocked", "reviewing"))
}

// Catch status assignments outside the common builder, including assignments
// after other columns. Test fixtures intentionally use SQL to simulate manual writes.
func TestRunStatusAssignmentsUseCommonFunction(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	direct := regexp.MustCompile(`(?i)(?:\bSET\s+|,\s*)status\s*=`)
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") || file == "transitions.go" {
			continue
		}
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		tree, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
		require.NoError(t, err)
		ast.Inspect(tree, func(node ast.Node) bool {
			if literal, ok := node.(*ast.BasicLit); ok && literal.Kind == token.STRING {
				value, err := strconv.Unquote(literal.Value)
				require.NoError(t, err)
				require.False(t, direct.MatchString(value), "direct status assignment in %s", file)
			}
			return true
		})
	}
}

func TestRunTransitionMainline(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	_, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
	require.NoError(t, err)
	launcherExec(t, s, "UPDATE agent_runs SET pr_number=7")
	for _, next := range []string{"engineering", "reviewing", "pr_open", "pr_watching", "ready_to_merge", "done"} {
		launcherExec(t, s, "UPDATE agent_runs SET "+transitionAssignment("status", "$1"), next)
		require.NoError(t, s.RegisterRunTransitionAlerts(ctx, []string{"o/r"}))
	}
	pending, err := s.PendingMonitor(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Empty(t, pending)
	r, err := s.GetLauncherRun(ctx, "o/r", 1)
	require.NoError(t, err)
	require.Equal(t, "done", r.Status)
}

func TestUnlistedRunTransitionsObserveOnly(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(map[bool]string{false: "store", true: "manual SQL"}[manual], func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			_, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
			require.NoError(t, err)
			launcherExec(t, s, "UPDATE agent_runs SET pr_number=7")
			// Both claimed -> blocked and blocked -> done are listed. The middle
			// transition must commit and remain detectable after the run completes.
			launcherExec(t, s, "UPDATE agent_runs SET "+transitionAssignment("status", "'blocked'")+",block_reason='owner'")
			assignment := transitionAssignment("status", "'pr_watching'")
			if manual {
				assignment = "status='pr_watching'"
			}
			launcherExec(t, s, "UPDATE agent_runs SET "+assignment+",block_reason=NULL")
			r, err := s.GetLauncherRun(ctx, "o/r", 1)
			require.NoError(t, err)
			require.Equal(t, "pr_watching", r.Status)
			launcherExec(t, s, "UPDATE agent_runs SET "+transitionAssignment("status", "'done'"))
			calls := 0
			post := func(_ string, message string) *slack.DeliveryError {
				calls++
				require.Contains(t, message, "blocked -> pr_watching")
				return nil
			}
			for range 2 {
				require.NoError(t, s.RegisterRunTransitionAlerts(ctx, []string{"o/r"}))
				keys, err := s.PendingMonitor(ctx, []string{"o/r"})
				require.NoError(t, err)
				for _, key := range keys {
					result, err := s.DeliverMonitor(ctx, key, "url", post)
					require.NoError(t, err)
					require.Equal(t, "delivered", result)
				}
			}
			require.Equal(t, 1, calls)
			var count int
			require.NoError(t, s.conn.QueryRow(ctx, "SELECT count(*) FROM monitor_notifications WHERE rule='unlisted_run_transition'").Scan(&count))
			require.Equal(t, 1, count)
		})
	}
}

func TestRunTransitionAuditScope(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	_, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
	require.NoError(t, err)
	launcherExec(t, s, "UPDATE agent_runs SET status='pr_open',pr_number=7") // unlisted claimed -> pr_open
	// Simulate deployment after historical events. No historical alert flood.
	launcherExec(t, s, "UPDATE run_transition_monitor SET activated_at=clock_timestamp()")
	require.NoError(t, s.RegisterRunTransitionAlerts(ctx, []string{"o/r"}))
	pending, err := s.PendingMonitor(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Empty(t, pending)
	launcherExec(t, s, "UPDATE agent_runs SET status='engineering'")
	require.NoError(t, s.RegisterRunTransitionAlerts(ctx, []string{"other/r"}))
	pending, err = s.PendingMonitor(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Empty(t, pending)
	launcherExec(t, s, "UPDATE agent_runs SET runner_id='other'")
	require.NoError(t, s.RegisterRunTransitionAlerts(ctx, []string{"o/r"}))
	pending, err = s.PendingMonitor(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestSQLRunTransitionObservation(t *testing.T) {
	_, url := testStore(t)
	ctx := context.Background()
	cfg, err := pgx.ParseConfig(url)
	require.NoError(t, err)
	cfg.RuntimeParams["client_min_messages"] = "log"
	var messages []string
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { messages = append(messages, n.Message) }
	conn, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	defer conn.Close(ctx)
	for _, previous := range append([]string{""}, watcherStatuses...) {
		for _, next := range watcherStatuses {
			messages = nil
			var source any = previous
			if previous == "" {
				source = nil
			}
			var result string
			require.NoError(t, conn.QueryRow(ctx, "SELECT "+transitionValue("$1", "$2"), source, next).Scan(&result))
			require.Equal(t, next, result, "all targets must pass unchanged")
			expected := 0
			if previous != next && !allowedRunTransition(previous, next) {
				expected = 1
			}
			require.Len(t, messages, expected, "%s -> %s", previous, next)
			if expected == 1 {
				require.Contains(t, messages[0], "observation only")
			}
		}
	}
}
