package store

// WatcherRun is get_run for watcher refreshes and refused-write reconciliation.
// Keep the watcher's Python repository validation (including a final newline)
// rather than the stricter ReviewRun command boundary.
func (s *Store) WatcherRun(repo string, issue int) (*WatcherRun, error) {
	if err := validateWatcherCoordinates(repo, issue); err != nil {
		return nil, err
	}
	return s.watcherCurrent(repo, issue)
}
