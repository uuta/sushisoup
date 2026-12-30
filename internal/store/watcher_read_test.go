package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// app.agent_runs.get_run uses the same repository validation as watcher writes.
func TestWatcherRun(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	row, err := s.WatcherRun(testRunID(s, "o/r", 1))
	require.NoError(t, err)
	require.Equal(t, "pr_watching", fixtureJSON(row).Get("status"))
	// A final newline passes Python validation and reaches the lookup. The DB
	// constraint forbids such stored repositories, so it returns not-found.
	_, err = s.WatcherRun(testRunID(s, "o/r\n", 1))
	watcherError(t, err, "AgentRunNotFound", "agent_runs row was not found")
	_, err = s.WatcherRun(testRunID(s, "o/r", 2))
	watcherError(t, err, "AgentRunNotFound", "agent_runs row was not found")
	_, err = s.ResolveRun(t.Context(), "", "o /r", 1)
	watcherError(t, err, "ValueError", "repository_full_name must be owner/name with no whitespace")
	_, err = s.ResolveRun(t.Context(), "", "o/r", 0)
	watcherError(t, err, "ValueError", "github_issue_number must be a positive integer")
}
