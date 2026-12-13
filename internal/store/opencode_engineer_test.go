package store

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestOpencodeEngineerMigration(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	migration := func(direction string) error {
		t.Helper()
		raw, err := os.ReadFile("../../app/db/033_opencode_engineer." + direction + ".sql")
		require.NoError(t, err)
		_, err = s.conn.Exec(ctx, string(raw))
		return err
	}
	checkConstraint := func(err error, name string) {
		t.Helper()
		var pg *pgconn.PgError
		require.ErrorAs(t, err, &pg)
		require.Equal(t, "23514", pg.Code)
		require.Equal(t, name, pg.ConstraintName)
	}
	call := func(command string, args ...string) {
		t.Helper()
		_, err := s.ModelSettings(t.Context(), command, args)
		require.NoError(t, err)
	}
	raw, err := os.ReadFile("../../app/db/034_opencode_review.down.sql")
	require.NoError(t, err)
	_, err = s.conn.Exec(ctx, string(raw))
	require.NoError(t, err)
	// Exercise the paired down/up against the fully migrated throwaway DB.
	require.NoError(t, migration("down"))
	_, err = s.ModelSettings(t.Context(), "catalog-add", []string{"opencode", "anthropic/fixture", "low"})
	checkConstraint(err, "model_catalog_engine_check")
	require.NoError(t, migration("up"))
	var count int
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM model_catalog WHERE engine='opencode'`).Scan(&count))
	require.Zero(t, count, "migration must not seed opencode models")
	call("catalog-add", "opencode", "anthropic/fixture", "low", "medium", "high")
	for _, effort := range []string{"low", "medium", "high"} {
		call("set", "engineer", "opencode", "anthropic/fixture", effort)
	}
	selected, err := modelOverrides(s.conn)
	require.NoError(t, err)
	require.Equal(t, []any{"opencode", "anthropic/fixture", "high"}, selected.Get("engineer"))
	for _, role := range RoleDefaults().Keys() {
		if role == "engineer" {
			continue
		}
		_, err := s.ModelSettings(t.Context(), "set", []string{role, "opencode", "anthropic/fixture", "low"})
		checkConstraint(err, "model_role_settings_opencode_engineer_check")
	}
	// The restriction is a DB contract, including direct writes.
	_, err = s.conn.Exec(ctx, `INSERT INTO model_role_settings(role,engine,model,effort) VALUES ('pm','opencode','anthropic/fixture','low')`)
	checkConstraint(err, "model_role_settings_opencode_engineer_check")
	checkConstraint(migration("down"), "model_catalog_engine_check")
	call("reset", "engineer")
	call("catalog-remove", "opencode", "anthropic/fixture")
	// Usage accepts the engine independently of role eligibility and catalog rows.
	a := seedEngineerSubmission(t, s, false)
	launcherExec(t, s, `INSERT INTO work_records(producer,repository,issue_number,agent_run_id) SELECT 'sushisoup',repository_full_name,github_issue_number,run_id FROM agent_runs`)
	usage := ModelCallUsage{Source: "pm", ExecutionID: a.Step, CallName: "planning", Attempt: 1, Engine: "opencode", Model: "anthropic/fixture", Effort: "high", Outcome: "completed", ObservedAt: time.Now()}
	require.NoError(t, s.RecordModelCallUsage(usage))
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM model_call_usage WHERE engine='opencode'`).Scan(&count))
	require.Equal(t, 1, count)
	checkConstraint(migration("down"), "model_call_usage_engine_check")
	_, err = s.conn.Exec(ctx, `DELETE FROM model_call_usage WHERE engine='opencode'`)
	require.NoError(t, err)
	call("set", "engineer", "claude", "claude-opus-5-5", "low")
	require.NoError(t, migration("down"))
	checkConstraint(s.RecordModelCallUsage(usage), "model_call_usage_engine_check")
	call("set", "engineer", "codex", "gpt-6.1-sol", "medium")
	call("set", "pm", "claude", "claude-opus-5-5", "high")
	require.NoError(t, migration("up"))
}
