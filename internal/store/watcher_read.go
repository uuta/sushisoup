package store

// WatcherRun refreshes the selected watcher run and confirms refused writes.
func (s *Store) WatcherRun(runID string) (*WatcherRun, error) {
	return s.watcherCurrent(runID)
}
