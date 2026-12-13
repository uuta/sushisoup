package store

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestOpencodeReviewMigration(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	migration := func(direction string) error {
		t.Helper()
		raw, err := os.ReadFile("../../app/db/034_opencode_review." + direction + ".sql")
		require.NoError(t, err)
		_, err = s.conn.Exec(ctx, string(raw))
		return err
	}
	require.NoError(t, migration("down"))
	_, err := s.ModelSettings(t.Context(), "catalog-add", []string{"opencode", "anthropic/fixture", "high"})
	require.NoError(t, err)
	_, err = s.ModelSettings(t.Context(), "set", []string{"pm", "opencode", "anthropic/fixture", "high"})
	require.Error(t, err)
	require.NoError(t, migration("up"))
	for _, role := range RoleDefaults().Keys() {
		_, err = s.ModelSettings(t.Context(), "set", []string{role, "opencode", "anthropic/fixture", "high"})
		require.NoError(t, err)
	}
	selected, err := modelOverrides(s.conn)
	require.NoError(t, err)
	for _, role := range RoleDefaults().Keys() {
		require.Equal(t, []any{"opencode", "anthropic/fixture", "high"}, selected.Get(role))
	}
	// Down refuses incompatible overrides, preserving the owner's data.
	var pg *pgconn.PgError
	require.ErrorAs(t, migration("down"), &pg)
	require.Equal(t, "model_role_settings_opencode_engineer_check", pg.ConstraintName)
	for _, role := range RoleDefaults().Keys() {
		if role == "engineer" {
			continue
		}
		_, err = s.ModelSettings(t.Context(), "reset", []string{role})
		require.NoError(t, err)
	}
	require.NoError(t, migration("down"))
	_, err = s.ModelSettings(t.Context(), "set", []string{"pm", "opencode", "anthropic/fixture", "high"})
	require.Error(t, err)
	require.NoError(t, migration("up"))
	_, err = s.ModelSettings(t.Context(), "set", []string{"pm", "opencode", "anthropic/fixture", "high"})
	require.NoError(t, err)
}
