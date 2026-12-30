package store

// WatcherRun reads the selected run for watcher refreshes and refused writes.
func (s *Store) WatcherRun(runID string) (*WatcherRun, error) {
	return s.watcherCurrent(runID)
}
