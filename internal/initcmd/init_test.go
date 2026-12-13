package initcmd

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

func fixture(t *testing.T) (runtimeenv.Environment, string, string) {
	t.Helper()
	home := t.TempDir()
	binary := filepath.Join(t.TempDir(), "sushisoup")
	require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\n"), 0700))
	binary, err := filepath.EvalSymlinks(binary)
	require.NoError(t, err)
	env, err := runtimeenv.Resolve(os.Getwd, []string{
		"HOME=" + home, "SUSHISOUP_BIN=" + binary, runtimeenv.FileKey + "=",
	}, runtimeenv.AccountHome)
	require.NoError(t, err)
	return env, home, binary
}

func TestInitRepairsEnvWithoutReadingIt(t *testing.T) {
	_, home, binary := fixture(t)
	t.Setenv("HOME", home)
	t.Setenv("SUSHISOUP_BIN", binary)
	conf := filepath.Join(home, ".config/sushisoup")
	require.NoError(t, os.MkdirAll(conf, 0755))
	path := filepath.Join(conf, "env")
	const private = "malformed private value"
	require.NoError(t, os.WriteFile(path, []byte(private), 0600))
	require.NoError(t, os.Chmod(path, 0644))
	t.Setenv(runtimeenv.FileKey, path)
	var out, warnings bytes.Buffer
	require.Zero(t, Command(nil, &out, &warnings))
	require.Contains(t, warnings.String(), "sushisoup init --force")
	require.Contains(t, warnings.String(), "chmod 600")
	require.NotContains(t, out.String()+warnings.String(), private)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, private, string(raw))

	target := filepath.Join(home, "untouched")
	require.NoError(t, os.Rename(path, target))
	require.NoError(t, os.Symlink(target, path))
	require.Zero(t, Command([]string{"--force"}, &out, &warnings))
	require.NoError(t, os.Remove(target))
	raw, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(raw), "54329/CHANGE_ME_DB")
	require.NotContains(t, string(raw), "54329/sushisoup")
	require.NotContains(t, out.String()+warnings.String(), private)
	require.Contains(t, out.String(), "sushisoup provision-labels")
	require.Contains(t, out.String(), "sushisoup herdr-server")
	for _, file := range []string{"env", "herdr.toml", "repositories.yml"} {
		info, err := os.Lstat(filepath.Join(conf, file))
		require.NoError(t, err)
		require.True(t, info.Mode().IsRegular())
		require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	}
	for name, perm := range map[string]os.FileMode{".config/sushisoup": 0700, ".local/state/sushisoup": 0700, ".local/bin": 0755} {
		info, err := os.Lstat(filepath.Join(home, name))
		require.NoError(t, err)
		require.True(t, info.IsDir())
		require.Equal(t, perm, info.Mode().Perm())
	}
}

func TestInitForceRegularEnvAndPreservesLinkTarget(t *testing.T) {
	env, home, _ := fixture(t)
	require.NoError(t, initialize(env, false, io.Discard, io.Discard))
	path := filepath.Join(home, ".config/sushisoup/env")
	const original = "invalid content"
	require.NoError(t, os.WriteFile(path, []byte(original), 0600))
	require.NoError(t, os.Chmod(path, 0644))
	require.NoError(t, initialize(env, true, io.Discard, io.Discard))
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())

	require.NoError(t, os.Remove(path))
	target := filepath.Join(home, "sensitive")
	require.NoError(t, os.WriteFile(target, []byte(original), 0644))
	require.NoError(t, os.Symlink(target, path))
	var warnings bytes.Buffer
	require.NoError(t, initialize(env, false, io.Discard, &warnings))
	require.Contains(t, warnings.String(), "sushisoup init --force")
	require.NoError(t, initialize(env, true, io.Discard, io.Discard))
	raw, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, original, string(raw))
}

func TestInitGeneratesValidIdentity(t *testing.T) {
	env, home, _ := fixture(t)
	var previous store.Identity
	for _, force := range []bool{false, true} {
		require.NoError(t, initialize(env, force, io.Discard, io.Discard))
		generated, err := runtimeenv.Resolve(os.Getwd, []string{
			"HOME=" + home,
			"SUSHISOUP_DATABASE_URL=postgresql://fixture.invalid/db",
		}, runtimeenv.AccountHome)
		require.NoError(t, err)
		_, id, err := store.Environment(generated.Get)
		require.NoError(t, err)
		require.Regexp(t, `^runner-[0-9a-f]{16}$`, id.Runner)
		require.Regexp(t, `^machine-[0-9a-f]{16}$`, id.Machine)
		require.Equal(t, "external", generated.Get("SUSHISOUP_HERDR_SERVER_MODE"))
		require.NotEqual(t, previous.Runner, id.Runner)
		require.NotEqual(t, previous.Machine, id.Machine)
		previous = id
	}
}

func TestInitRejectsRedirectedDirectories(t *testing.T) {
	for _, name := range []string{".config/sushisoup", ".local/state/sushisoup", ".local/bin", ".config"} {
		for _, kind := range []string{"symlink", "regular"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				env, home, _ := fixture(t)
				target := t.TempDir()
				if name == ".config" {
					// A symlinked intermediate directory is refused if its target is writable by others.
					require.NoError(t, os.Chmod(target, 0775))
				}
				path := filepath.Join(home, name)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
				if kind == "symlink" {
					require.NoError(t, os.Symlink(target, path))
				} else {
					require.NoError(t, os.WriteFile(path, nil, 0600))
				}
				require.Error(t, initialize(env, true, io.Discard, io.Discard))
				entries, err := os.ReadDir(target)
				require.NoError(t, err)
				require.Empty(t, entries)
			})
		}
	}
}

func TestInitBinaryEntry(t *testing.T) {
	for _, state := range []string{"absent", "broken", "different", "force-broken", "force-different", "same-link", "same-inode", "regular", "force-regular", "self"} {
		t.Run(state, func(t *testing.T) {
			env, home, binary := fixture(t)
			dir := filepath.Join(home, ".local/bin")
			require.NoError(t, os.MkdirAll(dir, 0755))
			entry := filepath.Join(dir, "sushisoup")
			other := filepath.Join(home, "other")
			require.NoError(t, os.WriteFile(other, []byte("unrelated"), 0700))
			switch state {
			case "broken", "force-broken":
				require.NoError(t, os.Symlink(other+".absent", entry))
			case "different", "force-different":
				require.NoError(t, os.Symlink(other, entry))
			case "same-link":
				require.NoError(t, os.Symlink(binary, entry))
			case "same-inode":
				require.NoError(t, os.Link(binary, entry))
			case "regular", "force-regular":
				require.NoError(t, os.Link(other, entry))
			case "self":
				require.NoError(t, os.Rename(binary, entry))
				var err error
				env, err = runtimeenv.Resolve(os.Getwd, []string{"HOME=" + home, "SUSHISOUP_BIN=" + entry, runtimeenv.FileKey + "="}, runtimeenv.AccountHome)
				require.NoError(t, err)
			}
			before, _ := os.Lstat(entry)
			var warnings bytes.Buffer
			require.NoError(t, initialize(env, strings.HasPrefix(state, "force-") || state == "self", io.Discard, &warnings))
			switch state {
			case "regular", "broken", "different", "self", "same-inode", "same-link":
				after, err := os.Lstat(entry)
				require.NoError(t, err)
				require.True(t, os.SameFile(before, after))
			default:
				target, err := os.Readlink(entry)
				require.NoError(t, err)
				require.Equal(t, binary, target)
			}
			require.Equal(t, state == "regular" || state == "broken" || state == "different", strings.Contains(warnings.String(), "--force"))
			raw, err := os.ReadFile(other)
			require.NoError(t, err)
			require.Equal(t, "unrelated", string(raw))
		})
	}
}

func TestConcurrentInit(t *testing.T) {
	env, home, binary := fixture(t)
	var calls sync.WaitGroup
	errs := make(chan error, 8)
	for i := range cap(errs) {
		calls.Go(func() { errs <- initialize(env, i%2 == 0, io.Discard, io.Discard) })
	}
	calls.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	conf := filepath.Join(home, ".config/sushisoup")
	entries, err := os.ReadDir(conf)
	require.NoError(t, err)
	require.Len(t, entries, 3)
	raw, err := os.ReadFile(filepath.Join(conf, "env"))
	require.NoError(t, err)
	ids := regexp.MustCompile(`(?m)^(SUSHISOUP_(?:RUNNER|MACHINE)_ID="(?:runner|machine)-)[0-9a-f]{16}"$`)
	require.Equal(t, envTemplate, ids.ReplaceAllString(string(raw), `${1}%x"`))
	target, err := os.Readlink(filepath.Join(home, ".local/bin/sushisoup"))
	require.NoError(t, err)
	require.Equal(t, binary, target)
}

func TestInitRejectsWritableConfigAncestor(t *testing.T) {
	env, home, _ := fixture(t)
	parent := filepath.Join(home, ".config")
	require.NoError(t, os.Mkdir(parent, 0700))
	require.NoError(t, os.Chmod(parent, 0770))
	require.ErrorContains(t, initialize(env, true, io.Discard, io.Discard), "protected against group or other writes")
	require.NoDirExists(t, filepath.Join(parent, "sushisoup"))
}
