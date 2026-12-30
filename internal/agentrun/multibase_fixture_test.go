package agentrun

import (
	"context"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/uuta/sushisoup/internal/store"
)

const testRunID = "00000000-0000-4000-8000-000000000001"

func newSelectingStore(t *testing.T) *MockStore {
	db := NewMockStore(t)
	db.EXPECT().Lock(mock.Anything, mock.Anything).Return(nil).Maybe()
	db.EXPECT().Unlock(mock.Anything, mock.Anything).Return(nil).Maybe()
	db.EXPECT().ResolveRun(mock.Anything, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, id, repo string, issue int) (store.LauncherRun, error) {
		return store.LauncherRun{ID: testRunID, Run: store.Run{Repo: repo, Issue: issue}}, nil
	}).Maybe()
	return db
}

func parseTestEngineerReport(o options, issue int) (store.EngineerReport, error) {
	report, err := parseEngineerReport(o, issue)
	report.RunID = testRunID
	return report, err
}
