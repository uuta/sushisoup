package pathutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestManagedDirectoryIntermediateSymlinks(t *testing.T) {
	for _, relative := range []string{".config/sushisoup", ".local/bin", ".local/state/sushisoup"} {
		t.Run(relative, func(t *testing.T) {
			home := t.TempDir()
			parent := filepath.Join(home, filepath.Dir(relative))
			require.NoError(t, os.MkdirAll(filepath.Dir(parent), 0700))
			target := filepath.Join(home, "dotfiles")
			require.NoError(t, os.Mkdir(target, 0755))
			require.NoError(t, os.Symlink(target, parent))

			created, err := OpenDirectoryBelow(home, relative, 0700)
			require.NoError(t, err)
			defer created.Close()
			opened, err := OpenTrustedDirectory(home, relative)
			require.NoError(t, err)
			defer opened.Close()
			expected, err := os.Stat(filepath.Join(target, filepath.Base(relative)))
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0700), expected.Mode().Perm())
			for _, dir := range []*os.File{created, opened} {
				info, err := dir.Stat()
				require.NoError(t, err)
				require.True(t, os.SameFile(info, expected))
			}
		})
	}
}

func TestManagedDirectoryRejectsUntrustedSymlinks(t *testing.T) {
	for _, scenario := range []string{"broken parent", "file parent", "writable parent", "config leaf", "bin leaf", "state leaf"} {
		t.Run(scenario, func(t *testing.T) {
			home := t.TempDir()
			target := filepath.Join(home, "target")
			relative, link := ".config/sushisoup", ".config"
			switch scenario {
			case "file parent":
				require.NoError(t, os.WriteFile(target, nil, 0600))
			case "writable parent":
				require.NoError(t, os.MkdirAll(filepath.Join(target, "sushisoup"), 0700))
				require.NoError(t, os.Chmod(target, 0775))
			case "config leaf", "bin leaf", "state leaf":
				if scenario == "bin leaf" {
					relative = ".local/bin"
				}
				if scenario == "state leaf" {
					relative = ".local/state/sushisoup"
				}
				link = relative
				require.NoError(t, os.MkdirAll(filepath.Join(home, filepath.Dir(link)), 0700))
				require.NoError(t, os.Mkdir(target, 0700))
			}
			require.NoError(t, os.Symlink(target, filepath.Join(home, link)))
			dir, err := OpenTrustedDirectory(home, relative)
			require.Error(t, err)
			require.NotErrorIs(t, err, os.ErrNotExist)
			require.Nil(t, dir)
			dir, err = OpenDirectoryBelow(home, relative, 0700)
			require.Error(t, err)
			require.NotErrorIs(t, err, os.ErrNotExist)
			require.Nil(t, dir)
		})
	}
}
