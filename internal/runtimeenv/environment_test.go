package runtimeenv

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestResolve(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "account")
	path := filepath.Join(home, ".config/sushisoup/env")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte(`# comment
export SUSHISOUP_DATABASE_URL=postgres://secret-sentinel@invalid/db
export PORT=old
PORT=5432
LITERAL='  $OTHER `+"\x60"+`command`+"\x60"+`  '
DOUBLE="${HOME}/a \"quote\" \\ $HOME/b"`+"   \n"+`SUSHISOUP_ENV_FILE=/ignored
SUSHISOUP_BIN=./bin/../sushisoup
HERDR_CONFIG_PATH="$HOME/herdr"
CUSTOM_WEBHOOK=custom-secret-sentinel
`), 0400))
	cwd := func() (string, error) { return root, nil }
	account := func() (string, error) { return home, nil }
	env, err := Resolve(cwd, nil, account)
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NotNil(t, env.LoadedFile())
	require.True(t, os.SameFile(info, env.LoadedFile().Info))
	require.Equal(t, "5432", env.Get("PORT"))
	require.Equal(t, "  $OTHER "+string(rune(96))+"command"+string(rune(96))+"  ", env.Get("LITERAL"))
	require.Equal(t, home+`/a "quote" \ `+home+"/b", env.Get("DOUBLE"))
	require.Equal(t, "postgres://secret-sentinel@invalid/db", env.Get("SUSHISOUP_DATABASE_URL"))
	require.Equal(t, "custom-secret-sentinel", env.Get("CUSTOM_WEBHOOK"))
	_, set := env.Lookup(FileKey)
	require.False(t, set)
	require.Contains(t, env.Child(), "HERDR_CONFIG_PATH="+home+"/herdr")
	for _, entry := range env.Child() {
		require.NotContains(t, entry, "secret-sentinel")
	}
	binary, err := env.Binary()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "sushisoup"), binary)

	env, err = Resolve(cwd, []string{"HOME=" + home, FileKey + "=account/.config/sushisoup/./env", "SUSHISOUP_DATABASE_URL="}, account)
	require.NoError(t, err)
	require.Equal(t, path, env.Get(FileKey))
	got, present := env.Lookup("SUSHISOUP_DATABASE_URL")
	require.True(t, present)
	require.Empty(t, got)
	env, err = Resolve(cwd, []string{FileKey + "="}, func() (string, error) {
		t.Fatal("explicit empty env-file selection must not resolve HOME")
		return "", nil
	})
	require.NoError(t, err)
	require.Empty(t, env.Get("PORT"))
	require.Contains(t, env.Child(), FileKey+"=")
	require.Nil(t, env.LoadedFile())
}

func TestLoadedFileIdentitySurvivesSymlinkRetarget(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	original := filepath.Join(dir, "env (deleted)")
	alias := filepath.Join(dir, "env")
	other := filepath.Join(dir, "replacement")
	require.NoError(t, os.WriteFile(original, []byte("FIXTURE=original\n"), 0600))
	require.NoError(t, os.WriteFile(other, []byte("FIXTURE=alternate\n"), 0600))
	require.NoError(t, os.Symlink(original, alias))
	env, err := Resolve(os.Getwd, []string{FileKey + "=" + alias}, AccountHome)
	require.NoError(t, err)
	require.Equal(t, "original", env.Get("FIXTURE"))
	require.NoError(t, os.Remove(alias))
	require.NoError(t, os.Symlink(other, alias))
	identity := env.LoadedFile()
	require.NotNil(t, identity)
	require.Equal(t, original, identity.Path)
	opened, err := os.Stat(original)
	require.NoError(t, err)
	retargeted, err := os.Stat(alias)
	require.NoError(t, err)
	require.True(t, os.SameFile(opened, identity.Info))
	require.False(t, os.SameFile(retargeted, identity.Info))
}

func TestReadValidatesOpenedFileAndHidesValues(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".config/sushisoup/env")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	load := func(process ...string) (Environment, error) {
		return Resolve(os.Getwd, append([]string{"HOME=" + home}, process...), AccountHome)
	}
	_, err := load()
	require.NoError(t, err)
	_, err = load(FileKey + "=" + path)
	require.ErrorIs(t, err, os.ErrNotExist)
	for _, tc := range []struct {
		name, reason string
		makeFile     func(*testing.T)
	}{
		{"dangling symlink", "regular file", func(t *testing.T) { require.NoError(t, os.Symlink(path+".missing", path)) }},
		{"directory", "regular file", func(t *testing.T) { require.NoError(t, os.Mkdir(path, 0700)) }},
		{"FIFO", "regular file", func(t *testing.T) { require.NoError(t, unix.Mkfifo(path, 0600)) }},
		{"0644", "chmod 600", func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte("X=secret-sentinel"), 0600))
			require.NoError(t, os.Chmod(path, 0644))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.makeFile(t)
			t.Cleanup(func() { require.NoError(t, os.Remove(path)) })
			_, err := load()
			require.ErrorContains(t, err, path)
			require.ErrorContains(t, err, tc.reason)
			require.NotContains(t, err.Error(), "secret-sentinel")
		})
	}
	for _, value := range []string{"$OTHER", "space separated", `"secret-sentinel$UNSUPPORTED"`, `"secret-sentinel$HOMELESS"`, `"secret-sentinel$(command)"`,
		"\"secret-sentinel " + string(rune(96)) + "command" + string(rune(96)) + "\"", `"secret-sentinel" trailing`, "'secret-sentinel", "\"secret-sentinel\n\"", "\xffsecret-sentinel"} {
		require.NoError(t, os.WriteFile(path, []byte("# header\nX="+value+"\n"), 0600))
		_, err := load()
		require.ErrorContains(t, err, "invalid assignment at line 2")
		require.NotContains(t, err.Error(), "secret-sentinel")
	}
	require.NoError(t, os.WriteFile(path, []byte("X=valid\n"), 0600))
	relative, err := Resolve(os.Getwd, []string{FileKey + "=" + path, "HOME=./relative//home/../name"}, AccountHome)
	require.NoError(t, err)
	got, err := relative.Home()
	require.NoError(t, err)
	require.Equal(t, "relative/home/../name", got)
	_, err = Resolve(func() (string, error) { return "", errors.New("cwd unavailable") }, []string{FileKey + "=relative"}, AccountHome)
	require.ErrorContains(t, err, "cwd unavailable")
}

func TestBinaryAcceptsRelativeOverrideWithColon(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "env")
	require.NoError(t, os.WriteFile(path, []byte("SUSHISOUP_BIN=https:sushisoup\nCUSTOM_WEBHOOK=opaque-webhook-sentinel\n"), 0600))
	env, err := Resolve(func() (string, error) { return root, nil }, []string{FileKey + "=" + path}, nil)
	require.NoError(t, err)
	binary, err := env.Binary()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "https:sushisoup"), binary)
	require.Contains(t, env.Child(), "SUSHISOUP_BIN=https:sushisoup")
	require.Equal(t, "opaque-webhook-sentinel", env.Get("CUSTOM_WEBHOOK"))
	_, present := env.ChildLookup("CUSTOM_WEBHOOK")
	require.False(t, present)
}

func TestDefaultEnvRejectsWritableParent(t *testing.T) {
	home := t.TempDir()
	parent := filepath.Join(home, ".config")
	conf := filepath.Join(parent, "sushisoup")
	require.NoError(t, os.MkdirAll(conf, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(conf, "env"), []byte("HERDR_CONFIG_PATH=/redirected\n"), 0600))
	require.NoError(t, os.Chmod(parent, 0770))
	_, err := Resolve(os.Getwd, []string{"HOME=" + home}, AccountHome)
	require.ErrorContains(t, err, "protected against group or other writes")
}
