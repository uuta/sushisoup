package store

import (
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestSakanaReviewMigration(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	migrate := func(direction string) error {
		t.Helper()
		raw, err := os.ReadFile("../../app/db/037_sakana_review." + direction + ".sql")
		require.NoError(t, err)
		_, err = s.conn.Exec(ctx, string(raw))
		return err
	}
	check := func(err error, constraint string) {
		t.Helper()
		var pg *pgconn.PgError
		require.ErrorAs(t, err, &pg)
		require.Equal(t, "23514", pg.Code)
		require.Equal(t, constraint, pg.ConstraintName)
	}
	settings := func(command string, args ...string) error {
		t.Helper()
		_, err := s.ModelSettings(ctx, command, args)
		return err
	}

	require.NoError(t, migrate("down"))
	check(settings("catalog-add", "sakana", "fugu-max", "high"), "model_catalog_engine_check")
	require.NoError(t, migrate("up"))
	snapshot, err := s.ModelSettings(ctx, "show", nil)
	require.NoError(t, err)
	for _, row := range snapshot.Catalog {
		require.NotEqual(t, "sakana", row.Engine)
	}
	for _, row := range snapshot.Roles {
		require.Nil(t, row.Override)
	}
	check(settings("catalog-add", "sakana", "fugu-max", "high", "low"), "model_catalog_sakana_effort_check")
	_, err = s.conn.Exec(ctx, `INSERT INTO model_catalog VALUES ('sakana','fugu-max','low')`)
	check(err, "model_catalog_sakana_effort_check")
	require.NoError(t, settings("catalog-add", "sakana", "fugu-max", "high", "xhigh"))
	check(settings("set", "engineer", "sakana", "fugu-max", "high"), "model_role_settings_sakana_engineer_check")
	_, err = s.conn.Exec(ctx, `INSERT INTO model_role_settings(role,engine,model,effort) VALUES ('engineer','sakana','fugu-max','high')`)
	check(err, "model_role_settings_sakana_engineer_check")
	for _, role := range RoleDefaults().Keys() {
		if role != "engineer" {
			require.NoError(t, settings("set", role, "sakana", "fugu-max", "xhigh"))
		}
	}
	check(migrate("down"), "model_catalog_engine_check")
	overrides, err := modelOverrides(s.conn)
	require.NoError(t, err)
	for _, role := range RoleDefaults().Keys() {
		if role != "engineer" {
			require.Equal(t, []any{"sakana", "fugu-max", "xhigh"}, overrides.Get(role))
			require.NoError(t, settings("reset", role))
		}
	}
	require.NoError(t, settings("catalog-remove", "sakana", "fugu-max"))

	a := seedEngineerSubmission(t, s, false)
	launcherExec(t, s, `INSERT INTO work_records(producer,repository,issue_number,agent_run_id) SELECT 'sushisoup',repository_full_name,github_issue_number,run_id FROM agent_runs`)
	usage := ModelCallUsage{Source: "pm", ExecutionID: a.Step, CallName: "planning", Attempt: 1, Engine: "sakana", Model: "fugu-max", Effort: "high", Outcome: "completed", ObservedAt: time.Now()}
	require.NoError(t, s.RecordModelCallUsage(usage))
	check(migrate("down"), "model_call_usage_engine_check")
	var count int
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM model_call_usage WHERE engine='sakana'`).Scan(&count))
	require.Equal(t, 1, count)
	_, err = s.conn.Exec(ctx, `DELETE FROM model_call_usage WHERE engine='sakana'`)
	require.NoError(t, err)
	require.NoError(t, migrate("down"))
	check(s.RecordModelCallUsage(usage), "model_call_usage_engine_check")
}
