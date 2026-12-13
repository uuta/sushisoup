package pathutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTrustedDarwinACL(t *testing.T) {
	home := t.TempDir()
	dir, err := OpenDirectoryBelow(home, ".config/sushisoup", 0700)
	require.NoError(t, err)
	defer dir.Close()

	path := filepath.Join(dir.Name(), "herdr.toml")
	require.NoError(t, os.WriteFile(path, nil, 0600))
	setACL := func(path, entry string) {
		t.Helper()
		output, err := exec.Command("/bin/chmod", "+a", entry, path).CombinedOutput()
		require.NoError(t, err, "%s", output)
	}

	t.Cleanup(func() { require.NoError(t, exec.Command("/bin/chmod", "-N", path).Run()) })
	setACL(path, "everyone deny delete")
	require.NoError(t, CheckTrustedFile(dir, "herdr.toml"))
	setACL(path, "everyone allow write")
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	require.ErrorContains(t, CheckTrustedFile(dir, "herdr.toml"), "ACL granting write")

	parent := filepath.Join(home, ".config")
	require.NoError(t, os.Symlink(parent, filepath.Join(home, ".config-linked")))
	setACL(parent, "everyone allow add_subdirectory,delete_child")
	for _, relative := range []string{".config/sushisoup", ".config-linked/sushisoup"} {
		_, err = OpenDirectoryBelow(home, relative, 0700)
		require.ErrorContains(t, err, "ACL granting write")
		_, err = OpenTrustedDirectory(home, relative)
		require.ErrorContains(t, err, "ACL granting write")
	}
}
