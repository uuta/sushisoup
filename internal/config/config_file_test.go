package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestRepositoryConfigRejectsFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repositories.yml")
	require.NoError(t, unix.Mkfifo(path, 0600))
	_, err := LoadRepositoriesContext(t.Context(), path)
	require.ErrorContains(t, err, "config must be a regular file")
}

func TestRepositoryConfigRejectsDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repositories.yaml")
	require.NoError(t, os.Mkdir(path, 0700))
	_, err := LoadRepositoriesContext(t.Context(), path)
	require.ErrorContains(t, err, "config must be a regular file")
}
