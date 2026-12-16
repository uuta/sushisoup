package store

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestAgyEngineerMigration(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	migration := func(name, direction string) error {
		t.Helper()
		raw, err := os.ReadFile("../../app/db/" + name + "." + direction + ".sql")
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
	// Restore the Engineer-only constraint before exercising migration 035.
	require.NoError(t, migration("037_sakana_review", "down"))
	require.NoError(t, migration("036_agy_review", "down"))
	require.NoError(t, migration("035_agy_engineer", "down"))
	_, err := s.ModelSettings(t.Context(), "catalog-add", []string{"agy", "gemini-4-carbon", "low"})
	checkConstraint(err, "model_catalog_engine_check")
	require.NoError(t, migration("035_agy_engineer", "up"))
	var count int
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM model_catalog WHERE engine='agy'`).Scan(&count))
	require.Zero(t, count, "migration must not seed agy models")
	for _, model := range []struct{ name, effort string }{
		{"gemini-pro-orchestrator", "default"},
		{"gemini-4-carbon", "high"},
	} {
		require.NoError(t, s.SetVerifiedModel(t.Context(), "engineer", "agy", model.name, model.effort))
		require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM model_catalog WHERE engine='agy' AND model=$1 AND effort=$2`, model.name, model.effort).Scan(&count))
		require.Equal(t, 1, count)
	}
	selected, err := modelOverrides(s.conn)
	require.NoError(t, err)
	require.Equal(t, []any{"agy", "gemini-4-carbon", "high"}, selected.Get("engineer"))
	for _, role := range RoleDefaults().Keys() {
		if role == "engineer" {
			continue
		}
		_, err := s.ModelSettings(t.Context(), "set", []string{role, "agy", "gemini-4-carbon", "high"})
		checkConstraint(err, "model_role_settings_agy_engineer_check")
	}
	// The restriction is a DB contract, including direct writes.
	_, err = s.conn.Exec(ctx, `INSERT INTO model_role_settings(role,engine,model,effort) VALUES ('pm','agy','gemini-4-carbon','high')`)
	checkConstraint(err, "model_role_settings_agy_engineer_check")
	checkConstraint(migration("035_agy_engineer", "down"), "model_catalog_engine_check")
	call("reset", "engineer")
	call("catalog-remove", "agy", "gemini-4-carbon")
	call("catalog-remove", "agy", "gemini-pro-orchestrator")
	// Usage accepts the engine independently of role eligibility and catalog rows.
	a := seedEngineerSubmission(t, s, false)
	launcherExec(t, s, `INSERT INTO work_records(producer,repository,issue_number,agent_run_id) SELECT 'sushisoup',repository_full_name,github_issue_number,run_id FROM agent_runs`)
	usage := ModelCallUsage{Source: "pm", ExecutionID: a.Step, CallName: "planning", Attempt: 1, Engine: "agy", Model: "gemini-4-carbon", Effort: "high", Outcome: "completed", ObservedAt: time.Now()}
	require.NoError(t, s.RecordModelCallUsage(usage))
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM model_call_usage WHERE engine='agy'`).Scan(&count))
	require.Equal(t, 1, count)
	checkConstraint(migration("035_agy_engineer", "down"), "model_call_usage_engine_check")
	_, err = s.conn.Exec(ctx, `DELETE FROM model_call_usage WHERE engine='agy'`)
	require.NoError(t, err)
	call("set", "engineer", "claude", "claude-opus-5-5", "low")
	require.NoError(t, migration("035_agy_engineer", "down"))
	checkConstraint(s.RecordModelCallUsage(usage), "model_call_usage_engine_check")
	call("set", "engineer", "codex", "gpt-6.1-sol", "medium")
	call("set", "pm", "claude", "claude-opus-5-5", "high")
	require.NoError(t, migration("035_agy_engineer", "up"))

	// Migration 036 lifts role eligibility while preserving the catalog and defaults.
	require.NoError(t, migration("036_agy_review", "up"))
	call("catalog-add", "agy", "gemini-4-carbon", "high")
	for _, role := range RoleDefaults().Keys() {
		call("set", role, "agy", "gemini-4-carbon", "high")
	}
	checkConstraint(migration("036_agy_review", "down"), "model_role_settings_agy_engineer_check")
	selected, err = modelOverrides(s.conn)
	require.NoError(t, err)
	for _, role := range RoleDefaults().Keys() {
		require.Equal(t, []any{"agy", "gemini-4-carbon", "high"}, selected.Get(role))
		if role != "engineer" {
			call("reset", role)
		}
	}
	require.NoError(t, migration("036_agy_review", "down"))
	for _, role := range RoleDefaults().Keys() {
		if role != "engineer" {
			_, err := s.ModelSettings(t.Context(), "set", []string{role, "agy", "gemini-4-carbon", "high"})
			checkConstraint(err, "model_role_settings_agy_engineer_check")
		}
	}
	call("set", "engineer", "agy", "gemini-4-carbon", "high")
	require.NoError(t, migration("036_agy_review", "up"))
	call("set", "pm", "agy", "gemini-4-carbon", "high")
}
