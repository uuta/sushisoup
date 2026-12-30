package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// app.agent_runs.get_run uses the same repository validation as watcher writes.
func TestWatcherRun(t *testing.T) {
	s, _ := testStore(t)
	watcherSeed(t, s, 1)
	row, err := s.WatcherRun(testRunID(t, s, "o/r", 1))
	require.NoError(t, err)
	require.Equal(t, "pr_watching", fixtureJSON(row).Get("status"))
	_, err = s.WatcherRun(testRunID(t, s, "o/r", 2))
	watcherError(t, err, "AgentRunNotFound", "agent_runs row was not found")
}
