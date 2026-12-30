package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestRoleDefaults(t *testing.T) {
	// app.model_settings.DEFAULTS and app.review_service.LENS_POLICY.
	roles := map[string][]any{
		"engineer": {"codex", "gpt-6.1-sol", "medium"}, "pm": {"codex", "gpt-6.1-sol", "low"},
		"pm.challenger":                  {"claude", "claude-opus-5-5", "medium"},
		"review.standard.requirements":   {"codex", "gpt-6.1-sol", "low"},
		"review.standard.correctness":    {"codex", "gpt-6.1-sol", "medium"},
		"review.standard.security":       {"codex", "gpt-6.1-sol", "medium"},
		"review.standard.resilience":     {"codex", "gpt-6.1-sol", "low"},
		"review.standard.reuse":          {"codex", "gpt-6.1-sol", "low"},
		"review.standard.concurrency":    {"codex", "gpt-6.1-sol", "medium"},
		"review.standard.data-migration": {"codex", "gpt-6.1-sol", "medium"},
		"review.standard.api-contract":   {"codex", "gpt-6.1-sol", "medium"},
		"review.standard.ui-visual":      {"claude", "claude-opus-5-5", "high"},
		"review.standard.i18n-a11y":      {"claude", "claude-opus-5-5", "medium"},
		"review.standard.manager":        {"codex", "gpt-6.1-sol", "low"},
		"review.lightweight.combined":    {"codex", "gpt-6.1-sol", "low"},
		"review.lightweight.manager":     {"codex", "gpt-6.1-sol", "medium"},
	}
	got := RoleDefaults()
	require.Len(t, got.Fields, len(roles))
	require.Equal(t, []string{"engineer", "pm", "pm.challenger", "review.standard.requirements", "review.standard.correctness", "review.standard.security", "review.standard.resilience", "review.standard.reuse", "review.standard.concurrency", "review.standard.data-migration", "review.standard.api-contract", "review.standard.ui-visual", "review.standard.i18n-a11y", "review.standard.manager", "review.lightweight.combined", "review.lightweight.manager"}, got.Keys())
	for role, want := range roles {
		require.Equal(t, want, got.Get(role), role)
	}
}

func TestModelSettings(t *testing.T) {
	s, databaseURL := testStore(t)
	defaultPM := ReviewModelPolicy{DefaultPMEngine, DefaultPMModel, DefaultPMEffort}
	for _, url := range []string{"", databaseURL} {
		resolved, err := ReadPMModel(t.Context(), url)
		require.NoError(t, err)
		require.Equal(t, defaultPM, resolved)
	}
	call := func(command string, args ...string) *ModelSettingsSnapshot {
		t.Helper()
		r, e := s.ModelSettings(t.Context(), command, args)
		require.NoError(t, e)
		return r
	}
	show := func(override *ReviewModelPolicy) {
		t.Helper()
		roles := call("show").Roles
		defaults := RoleDefaults()
		require.Len(t, roles, 16)
		for i, role := range roles {
			f := defaults.Fields[i]
			require.Equal(t, f.Key, role.Role)
			require.Equal(t, modelPolicy(f.Value), role.Default)
			if f.Key == "pm" && override != nil {
				require.Equal(t, override, role.Override)
				require.Equal(t, *override, role.Effective)
			} else {
				require.Nil(t, role.Override)
				require.Equal(t, role.Default, role.Effective)
			}
		}
	}
	show(nil)
	catalog := call("show").Catalog
	// app.model_settings.show: catalog sorted by engine/model/effort, no seeded overrides.
	var triples []string
	for _, row := range catalog {
		triples = append(triples, row.Engine+"/"+row.Model+"/"+row.Effort)
	}
	require.Equal(t, []string{"claude/claude-opus-5-5/high", "claude/claude-opus-5-5/low", "claude/claude-opus-5-5/medium", "codex/gpt-6.1-sol/high", "codex/gpt-6.1-sol/low", "codex/gpt-6.1-sol/medium"}, triples)
	call("catalog-add", "codex", "模型", "low", "medium")
	call("catalog-add", "codex", "模型", "low")
	call("set", "pm", "codex", "模型", "low")
	show(&ReviewModelPolicy{"codex", "模型", "low"})
	call("set", "pm", "codex", "模型", "medium")
	show(&ReviewModelPolicy{"codex", "模型", "medium"})
	resolved, err := ReadPMModel(t.Context(), databaseURL)
	require.NoError(t, err)
	require.Equal(t, ReviewModelPolicy{"codex", "模型", "medium"}, resolved)
	_, err = s.ModelSettings(t.Context(), "catalog-remove", []string{"codex", "模型"})
	require.Error(t, err)
	show(&ReviewModelPolicy{"codex", "模型", "medium"})
	call("reset", "pm")
	call("reset", "pm")
	show(nil)
	call("catalog-remove", "codex", "模型", "low")
	var efforts []string
	rows, err := s.conn.Query(context.Background(), `SELECT effort FROM model_catalog WHERE model='模型'`)
	require.NoError(t, err)
	for rows.Next() {
		var effort string
		require.NoError(t, rows.Scan(&effort))
		efforts = append(efforts, effort)
	}
	rows.Close()
	require.Equal(t, []string{"medium"}, efforts)
	call("catalog-remove", "codex", "模型")
	require.Len(t, call("show").Catalog, 6)
	_, err = s.ModelSettings(t.Context(), "set", []string{"pm", "codex", "not-in-catalog", "low"})
	require.Error(t, err)
	show(nil)
	call("set", "engineer", "claude", "claude-opus-5-5", "low") // migration 020 permits Claude.
	sentinel := errors.New("presentation failed")
	_, err = s.ModelSettings(t.Context(), "show", nil, func(r *ModelSettingsSnapshot) error { require.NotNil(t, r.Roles); return sentinel })
	require.ErrorIs(t, err, sentinel)
	call("reset", "engineer")
	_, err = s.ModelSettings(t.Context(), "catalog-add", []string{"codex", "atomic-model", "low", ""})
	require.Error(t, err)
	var count int
	require.NoError(t, s.conn.QueryRow(context.Background(), `SELECT count(*) FROM model_catalog WHERE model='atomic-model'`).Scan(&count))
	require.Zero(t, count)
}

func seedCommandFailure(t *testing.T, s *Store, issue int, key, date string) {
	t.Helper()
	_, err := s.conn.Exec(context.Background(), `INSERT INTO required_check_failures(agent_run_id,failure_key,pr_number,head_sha,check_name,check_url,check_state,check_bucket,first_seen_at) SELECT run_id,$2,7,repeat('a',40),'fixture check','https://example.invalid/check','FAILURE','fail',$3::timestamptz FROM agent_runs WHERE github_issue_number=$1`, issue, key, date)
	require.NoError(t, err)
}
func TestReadCIFailures(t *testing.T) {
	s, _ := testStore(t)
	seedCommandRun(t, s, 1)
	seedCommandRun(t, s, 2)
	for _, key := range []string{"2222222222222222", "1111111111111111"} {
		seedCommandFailure(t, s, 1, key, "2000-01-02")
	}
	seedCommandFailure(t, s, 1, "3333333333333333", "2000-01-01")
	seedCommandFailure(t, s, 2, "4444444444444444", "1999-01-01")
	rows, err := s.ReadCIFailures(testRunID(s, "o/r", 1))
	require.NoError(t, err)
	var keys []string
	for _, r := range rows {
		keys = append(keys, fixtureJSON(r).Get("failure_key").(string))
		require.Equal(t, "fixture check", fixtureJSON(r).Get("check_name"))
		require.Equal(t, "unresolved", fixtureJSON(r).Get("resolution_status"))
	}
	require.Equal(t, []string{"3333333333333333", "1111111111111111", "2222222222222222"}, keys)
	_, err = s.conn.Exec(context.Background(), `UPDATE agent_runs SET repository_full_name='other/repo',github_issue_number=1 WHERE github_issue_number=2`)
	require.NoError(t, err)
	rows, err = s.ReadCIFailures(testRunID(s, "o/r", 1))
	require.NoError(t, err)
	require.Len(t, rows, 3)
	rows, err = s.ReadCIFailures(testRunID(s, "other/repo", 1))
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "4444444444444444", fixtureJSON(rows[0]).Get("failure_key"))
	for _, repo := range []string{"o/r", "other/repo"} {
		rows, err = s.ReadCIFailures(testRunID(s, repo, 99))
		require.NoError(t, err)
		require.Empty(t, rows)
	}
	for _, tc := range []struct {
		repo  string
		issue int
	}{{"bad", 1}, {"o/ r", 1}, {"o/r", 0}} {
		_, err = s.ResolveRun(context.Background(), "", tc.repo, tc.issue)
		require.Error(t, err)
	}
}
func TestCommandClassifyCI(t *testing.T) {
	for _, classification := range []string{"valid_must_fix", "retryable_external", "needs_user_judgment", "obsolete"} {
		t.Run(classification, func(t *testing.T) {
			s, _ := testStore(t)
			seedCommandRun(t, s, 1)
			seedCommandFailure(t, s, 1, "0123456789abcdef", "2000-01-01")
			user := ""
			if classification == "needs_user_judgment" {
				user = "  Approve fixture change\u3000"
			}
			r, err := s.CommandClassifyCI(testRunID(s, "o/r", 1), "0123456789abcdef", classification, "\u3000Fixture failure ", []string{"tmp/ci.log", "tmp/extra.log"}, user)
			require.NoError(t, err)
			resolution := "classified"
			if classification == "obsolete" {
				resolution = "obsolete"
			}
			if classification == "needs_user_judgment" {
				resolution = "blocked"
				require.Equal(t, "Approve fixture change", fixtureJSON(r).Get("user_action"))
			} else {
				require.Nil(t, fixtureJSON(r).Get("user_action"))
			}
			require.Equal(t, classification, fixtureJSON(r).Get("classification"))
			require.Equal(t, "Fixture failure", fixtureJSON(r).Get("decision_summary"))
			require.Equal(t, []any{"tmp/ci.log", "tmp/extra.log"}, fixtureJSON(r).Get("decision_refs"))
			require.Equal(t, resolution, fixtureJSON(r).Get("resolution_status"))
			require.Equal(t, resolution != "classified", fixtureJSON(r).Get("resolved_at") != nil)
			_, err = s.CommandClassifyCI(testRunID(s, "o/r", 1), "0123456789abcdef", classification, "updated", []string{"again"}, user)
			require.NoError(t, err)
			other := "obsolete"
			if classification == other {
				other = "valid_must_fix"
			}
			_, err = s.CommandClassifyCI(testRunID(s, "o/r", 1), "0123456789abcdef", other, "conflict", []string{"ref"}, "")
			require.ErrorContains(t, err, "different classification")
			rows, err := s.ReadCIFailures(testRunID(s, "o/r", 1))
			require.NoError(t, err)
			require.Equal(t, classification, fixtureJSON(rows[0]).Get("classification"))
			require.Equal(t, "updated", fixtureJSON(rows[0]).Get("decision_summary"))
		})
	}
}
func TestCommandClassifyCIValidation(t *testing.T) {
	s, _ := testStore(t)
	seedCommandRun(t, s, 1)
	seedCommandFailure(t, s, 1, "0123456789abcdef", "2000-01-01")
	for _, tc := range []struct {
		name, key, classification, summary string
		refs                               []string
		user                               string
	}{
		{"bad-key", "ABC", "valid_must_fix", "summary", []string{"ref"}, ""},
		{"blank-summary", "0123456789abcdef", "valid_must_fix", "\u3000", []string{"ref"}, ""},
		{"no-refs", "0123456789abcdef", "valid_must_fix", "summary", nil, ""},
		{"blank-ref", "0123456789abcdef", "valid_must_fix", "summary", []string{"ok", "\u3000"}, ""},
		{"missing-user-action", "0123456789abcdef", "needs_user_judgment", "summary", []string{"ref"}, "\u3000"},
		{"missing-key", "fedcba9876543210", "valid_must_fix", "summary", []string{"ref"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.CommandClassifyCI(testRunID(s, "o/r", 1), tc.key, tc.classification, tc.summary, tc.refs, tc.user)
			require.Error(t, err)
			rows, e := s.ReadCIFailures(testRunID(s, "o/r", 1))
			require.NoError(t, e)
			require.Empty(t, rows[0].Classification)
		})
	}
}
func TestOpenOwnerIdentity(t *testing.T) {
	// No connection is attempted for invalid owner URLs.
	for _, u := range []string{"", "\u3000", "placeholder", "sqlite://test"} {
		_, err := OpenOwner(func(string) string { return u })
		require.ErrorContains(t, err, "must use postgresql:// or postgres://")
	}
}

func seedCommandRun(t *testing.T, s *Store, issue int) {
	t.Helper()
	projectionSeed(t, s, issue, "engineering", nil)
	_, err := s.conn.Exec(context.Background(), `UPDATE agent_runs SET pr_number=7,status='pr_watching' WHERE github_issue_number=$1`, issue)
	require.NoError(t, err)
}

func TestSetVerifiedModel(t *testing.T) {
	s, _ := testStore(t)
	before, err := s.ModelSettings(t.Context(), "show", nil)
	require.NoError(t, err)
	for _, tc := range []struct{ role, model, effort string }{
		{"engineer", "fixture/AsTrA-model", "high"},
		{"engineer", " ", "high"},
		{"engineer", "fixture/empty-effort", ""},
		{"invalid-role", "fixture/rollback", "max"},
	} {
		require.Error(t, s.SetVerifiedModel(t.Context(), tc.role, "opencode", tc.model, tc.effort))
		after, err := s.ModelSettings(t.Context(), "show", nil)
		require.NoError(t, err)
		require.Equal(t, before, after)
	}
	for _, engine := range []string{"opencode", "codex", "claude"} {
		before, err := s.ModelSettings(t.Context(), "show", nil)
		require.NoError(t, err)
		model := "fixture-model"
		if engine == "claude" {
			model = "opus"
		}
		for i := 0; i < 2; i++ {
			require.NoError(t, s.SetVerifiedModel(t.Context(), "engineer", engine, model, "max"))
			after, err := s.ModelSettings(t.Context(), "show", nil)
			require.NoError(t, err)
			require.Len(t, after.Catalog, len(before.Catalog)+1)
			require.Equal(t, &ReviewModelPolicy{engine, model, "max"}, after.Roles[0].Override)
			var count int
			require.NoError(t, s.conn.QueryRow(context.Background(), `SELECT count(*) FROM model_catalog WHERE engine=$1 AND model=$2 AND effort='max'`, engine, model).Scan(&count))
			require.Equal(t, 1, count)
		}
	}
}

func TestModelSettingsCancellationWhileWaitingForDatabaseLock(t *testing.T) {
	for _, operation := range []string{"show", "reset", "set", "verified save"} {
		t.Run(operation, func(t *testing.T) {
			s, url := testStore(t)
			_, err := s.ModelSettings(t.Context(), "set", []string{"pm", "codex", "gpt-6.1-sol", "low"})
			require.NoError(t, err)
			locker, err := pgx.Connect(t.Context(), url)
			require.NoError(t, err)
			defer locker.Close(t.Context())
			lock, err := locker.Begin(t.Context())
			require.NoError(t, err)
			defer lock.Rollback(t.Context())
			if operation == "show" {
				_, err = lock.Exec(t.Context(), "LOCK TABLE model_role_settings IN ACCESS EXCLUSIVE MODE")
			} else {
				_, err = lock.Exec(t.Context(), "SELECT role FROM model_role_settings WHERE role='pm' FOR UPDATE")
			}
			require.NoError(t, err)

			pid := s.conn.PgConn().PID()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			done := make(chan struct{})
			result := make(chan error, 1)
			defer func() {
				cancel()
				_ = lock.Rollback(t.Context())
				<-done
			}()
			go func() {
				defer close(done)
				var err error
				switch operation {
				case "show":
					_, err = s.ModelSettings(ctx, "show", nil)
				case "reset":
					_, err = s.ModelSettings(ctx, "reset", []string{"pm"})
				case "set":
					_, err = s.ModelSettings(ctx, "set", []string{"pm", "codex", "gpt-6.1-sol", "high"})
				case "verified save":
					err = s.SetVerifiedModel(ctx, "pm", "codex", "fixture-cancelled-model", "low")
				}
				result <- err
			}()

			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				var blocked bool
				require.NoError(t, lock.QueryRow(ctx, "SELECT cardinality(pg_blocking_pids($1)) > 0", int32(pid)).Scan(&blocked))
				if blocked {
					break
				}
				select {
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatal("model settings operation never waited on the database lock")
				}
			}
			cancel()
			select {
			case err := <-result:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(5 * time.Second):
				t.Fatal("model settings operation did not return while the lock was held")
			}
			require.NoError(t, lock.Rollback(t.Context()))
			var model, effort string
			require.NoError(t, locker.QueryRow(t.Context(), "SELECT model,effort FROM model_role_settings WHERE role='pm'").Scan(&model, &effort))
			require.Equal(t, "gpt-6.1-sol", model)
			require.Equal(t, "low", effort)
			var registered bool
			require.NoError(t, locker.QueryRow(t.Context(), "SELECT EXISTS(SELECT 1 FROM model_catalog WHERE model='fixture-cancelled-model')").Scan(&registered))
			require.False(t, registered)
		})
	}
}
