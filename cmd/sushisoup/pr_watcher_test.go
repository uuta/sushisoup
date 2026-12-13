package main

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPRWatcherOutsideCheckoutReachesStore(t *testing.T) {
	run := isolatedRun(t)
	dir := t.TempDir()
	t.Chdir(dir)
	var out, stderr bytes.Buffer
	require.Equal(t, 1, run([]string{"pr-watcher", "--once"}, &out, &stderr))
	require.Empty(t, out.String())
	require.Contains(t, stderr.String(), "could not open store")
}
