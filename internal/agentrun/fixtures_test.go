package agentrun

import (
	"context"
	"encoding/json"
	"github.com/stretchr/testify/mock"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func fixtureJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := pyjson.EncodeEvidence(value, pyjson.Unicode)
	require.NoError(t, err)
	return raw
}

func fixtureRow[T any](t *testing.T, row *pyjson.Object) *T {
	t.Helper()
	if row == nil {
		return nil
	}
	var result T

	require.NoError(t, json.Unmarshal(fixtureJSON(t, row), &result))
	if run, ok := any(&result).(*store.PMRun); ok && run.RunID == "" {
		run.RunID = "selected-run"
	}
	return &result
}

func fixtureRows[T any](t *testing.T, rows []*pyjson.Object) []*T {
	t.Helper()
	result := make([]*T, 0, len(rows))
	for _, row := range rows {
		result = append(result, fixtureRow[T](t, row))
	}
	return result
}

func fixtureResume(t *testing.T, row *pyjson.Object) *store.ResumeResult {
	t.Helper()
	result := fixtureRow[store.ResumeResult](t, row)
	if result.Status == "" {
		result.Status = "ready"
	}
	result.Audit = fixtureJSON(t, row)
	return result
}

func fixtureModelSettings(t *testing.T, row *pyjson.Object) *store.ModelSettingsSnapshot {
	t.Helper()
	result := &store.ModelSettingsSnapshot{}
	raw := fixtureJSON(t, row.Get("catalog"))
	require.NoError(t, json.Unmarshal(raw, &result.Catalog))
	policy := func(value any) store.ReviewModelPolicy {
		fields, _ := value.([]any)
		if len(fields) == 0 {
			return store.ReviewModelPolicy{}
		}
		return store.ReviewModelPolicy{Engine: str(fields[0]), Model: str(fields[1]), Effort: str(fields[2])}
	}
	for _, field := range obj(row.Get("roles")).Fields {
		role := obj(field.Value)
		entry := store.ModelRoleSetting{Role: field.Key, Default: policy(role.Get("default")), Effective: policy(role.Get("effective"))}
		if value := role.Get("override"); value != nil {
			entry.Override = new(policy(value))
		}
		result.Roles = append(result.Roles, entry)
	}
	return result
}

func fixtureDecode(raw []byte) any {
	value, err := pyjson.DecodeWithOptions(raw, pyjson.DecodeOptions{Evidence: true})
	if err != nil {
		panic(err)
	}
	return value
}

func newSelectedStore(t *testing.T) *MockStore {
	db := NewMockStore(t)
	db.EXPECT().ResolveRun(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _, repo string, issue int) (store.LauncherRun, error) {
			return store.LauncherRun{ID: "selected-run", Run: store.Run{Repo: repo, Issue: issue}}, nil
		}).Maybe()
	return db
}

func parseEngineerFixtureReport(o options, issue int) (store.EngineerReport, error) {
	report, err := parseEngineerReport(o, issue)
	report.RunID = "selected-run"
	return report, err
}
