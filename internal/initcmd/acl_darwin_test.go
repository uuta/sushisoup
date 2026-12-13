package initcmd

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func TestInitDefaultEnvDarwinACL(t *testing.T) {
	env, home, _ := fixture(t)
	conf := filepath.Join(home, ".config", "sushisoup")
	require.NoError(t, os.MkdirAll(conf, 0755))
	path := filepath.Join(conf, "env")
	const value = "private-value"
	require.NoError(t, os.WriteFile(path, []byte("SUSHISOUP_SLACK_WEBHOOK_URL="+value+"\n"), 0600))
	current, err := user.Current()
	require.NoError(t, err)
	setACL := func(path, entry string) {
		t.Helper()
		output, err := exec.Command("/bin/chmod", "+a", entry, path).CombinedOutput()
		require.NoError(t, err, "%s", output)
	}
	setACL(conf, "user:"+current.Username+" allow add_file,delete_child")
	setACL(conf, "group:everyone allow search")
	setACL(path, "group:everyone allow read")
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())

	load := func() (runtimeenv.Environment, error) {
		return runtimeenv.Resolve(os.Getwd, []string{"HOME=" + home}, runtimeenv.AccountHome)
	}
	_, err = load()
	require.ErrorContains(t, err, "ACL granting read access")
	require.NotContains(t, err.Error(), value)

	var warnings bytes.Buffer
	require.NoError(t, initialize(env, false, io.Discard, &warnings))
	require.Contains(t, warnings.String(), "env with unsafe permissions")
	require.Contains(t, warnings.String(), "sushisoup init --force")
	require.NotContains(t, warnings.String(), value)
	info, err = os.Stat(conf)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0700), info.Mode().Perm())
	_, err = load()
	require.ErrorContains(t, err, "ACL granting read access")

	require.NoError(t, initialize(env, true, io.Discard, io.Discard))
	_, err = load()
	require.NoError(t, err)
	setACL(path, "user:"+current.Username+" allow read,write")
	_, err = load()
	require.NoError(t, err)

	setACL(conf, "group:everyone allow list,file_inherit,only_inherit")
	before, err := os.Stat(path)
	require.NoError(t, err)
	require.ErrorContains(t, initialize(env, true, io.Discard, io.Discard), "ACL granting read access")
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
	_, err = load()
	require.NoError(t, err)
}
