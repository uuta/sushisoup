package launcher

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/runtimeenv"
	"github.com/uuta/sushisoup/internal/store"
)

func TestCheckoutAndCLIParseWithoutAmbientState(t *testing.T) {
	root := t.TempDir()
	for _, key := range []string{"SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID", "SUSHISOUP_SLACK_WEBHOOK_URL", "SUSHISOUP_SOURCE_CHECKOUT"} {
		t.Setenv(key, "")
	}
	t.Setenv("HOME", root)
	t.Setenv("PATH", root)
	t.Chdir(root)
	t.Setenv(runtimeenv.FileKey, "")
	var stdout, stderr bytes.Buffer
	if code := Command(nil, root, runtimeenv.Load, &stdout, &stderr); code != 1 || !strings.HasPrefix(stderr.String(), "No config found.") || strings.Contains(stderr.String(), "app/config") {
		t.Fatalf("outside checkout: %d %s", code, stderr.String())
	}
	if e := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module github.com/uuta/sushisoup\n"), 0600); e != nil {
		t.Fatal(e)
	}
	for _, tt := range []struct {
		args []string
		code int
	}{{[]string{"--help"}, 0}, {[]string{"--bad-option"}, 2}, {[]string{"--issue", "not-an-integer"}, 2}} {
		stderr.Reset()
		if code := Command(tt.args, root, runtimeenv.Load, &stdout, &stderr); code != tt.code {
			t.Errorf("%q: code %d want %d: %s", tt.args, code, tt.code, stderr.String())
		}
	}
}
func TestEmptyConfigIsGivenAndSelfUpdateRunsFirst(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	updated := false
	var stderr bytes.Buffer
	launcherGit(t, root, "init", "-q")
	launcherFile(t, filepath.Join(root, "go.mod"), "module github.com/uuta/sushisoup\n")
	d := Dependencies{Lookup: func(key string) string {
		if key == "HOME" {
			return root
		}
		return ""
	}, update: func(string, string, bool) { updated = true }, Open: func(context.Context) (Store, store.Identity, error) {
		t.Fatal("DB opened for unreadable config")
		return nil, store.Identity{}, nil
	}}
	if code := Run([]string{"--config", ""}, root, d, &bytes.Buffer{}, &stderr); code != 1 || !updated {
		t.Fatalf("code=%d updated=%t stderr=%s", code, updated, stderr.String())
	}
}
func TestConfigDiscoveryPreservesHomeSymlinkAndDotDot(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	if e := os.MkdirAll(filepath.Join(home, ".config/sushisoup"), 0700); e != nil {
		t.Fatal(e)
	}
	alias := filepath.Join(root, "alias")
	if e := os.Symlink(home, alias); e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(home, ".config/sushisoup/repositories.yaml")
	os.WriteFile(path, []byte("{}"), 0600)
	got, e := FindConfig(filepath.Join(root, "checkout"), alias, "", false)
	if e != nil || got != filepath.Join(alias, ".config/sushisoup/repositories.yaml") {
		t.Fatalf("%q,%v", got, e)
	}
}

func TestIssueIntegerUsesDecimal(t *testing.T) {
	for value, want := range map[string]int{"010": 10, "+1_000": 1000, " -2 ": -2, "0": 0} {
		got, e := parseIssueNumber(value)
		if e != nil || got != want {
			t.Errorf("%q: %d,%v want=%d", value, got, e, want)
		}
	}
	for _, value := range []string{"0x10", "_1", "1_", "1__0", "1.0", ""} {
		if _, e := parseIssueNumber(value); e == nil {
			t.Errorf("accepted invalid Python integer %q", value)
		}
	}
}

func TestPythonHomeUsesAccountOnlyWhenUnset(t *testing.T) {
	account := filepath.Join(t.TempDir(), "account")
	for _, tt := range []struct {
		name, value, want string
		given             bool
	}{
		{"unset", "", account, false},
		{"empty", "", "/", true},
		{"relative", "./relative//home/../name", "relative/home/../name", true},
		{"absolute", account, account, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var environment []string
			if tt.given {
				environment = []string{"HOME=" + tt.value}
			}
			called := false
			home, err := pythonHome(func(string) string { return tt.value }, environment, func() (string, error) {
				called = true
				return account, nil
			})
			if err != nil || home != tt.want || called == tt.given {
				t.Fatalf("home=%q err=%v account lookup=%t; want=%q", home, err, called, tt.want)
			}
		})
	}
}

func TestOptionalCheckoutRequiresGitRoot(t *testing.T) {
	root := t.TempDir()
	launcherFile(t, filepath.Join(root, "go.mod"), "module github.com/uuta/sushisoup\n")
	launcherFile(t, filepath.Join(root, ".git"), "invalid git metadata")
	checkout, err := OptionalCheckout(root)
	require.NoError(t, err)
	require.Empty(t, checkout)
	require.NoError(t, os.Remove(filepath.Join(root, ".git")))
	launcherGit(t, root, "init", "-q")
	launcherGit(t, root, "add", "go.mod")
	launcherGit(t, root, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-qm", "initial")

	child := filepath.Join(root, "child")
	launcherFile(t, filepath.Join(child, "go.mod"), "module github.com/uuta/sushisoup\n")
	checkout, err = OptionalCheckout(child)
	require.NoError(t, err)
	require.Empty(t, checkout)

	linked := filepath.Join(t.TempDir(), "worktree")
	launcherGit(t, root, "worktree", "add", "--detach", linked)
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(linked, alias))
	resolved, err := filepath.EvalSymlinks(linked)
	require.NoError(t, err)
	checkout, err = OptionalCheckout(alias)
	require.NoError(t, err)
	require.Equal(t, resolved, checkout)
	_, err = OptionalCheckout(filepath.Join(root, "absent"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestLauncherCheckoutSelection(t *testing.T) {
	cwd, source, home := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{cwd, source} {
		launcherFile(t, filepath.Join(dir, "go.mod"), "module github.com/uuta/sushisoup\n")
	}
	launcherFile(t, filepath.Join(cwd, "app/config/repositories.yml"), "bad decoy")
	launcherFile(t, filepath.Join(cwd, "app/provider_tips/claude.txt"), "bad decoy")
	launcherFile(t, filepath.Join(home, ".config/sushisoup/repositories.yml"), "repositories: []\n")
	launcherFile(t, filepath.Join(source, "app/config/repositories.yml"), "repositories: []\n")
	launcherGit(t, source, "init", "-q")
	realSource, err := filepath.EvalSymlinks(source)
	require.NoError(t, err)
	invalid := filepath.Join(cwd, "absent")
	for _, tc := range []struct {
		name, env, flag         string
		wantUpdate, wantSuccess bool
	}{
		{name: "implicit outside", wantSuccess: true},
		{name: "non git flag", flag: cwd},
		{name: "absent flag", flag: invalid},
		{name: "non git environment", env: cwd},
		{name: "absent environment", env: invalid},
		{name: "valid flag overrides environment", env: invalid, flag: source, wantUpdate: true, wantSuccess: true},
		{name: "resolved environment", env: source, wantUpdate: true, wantSuccess: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"--dry-run"}
			if tc.flag != "" {
				args = append(args, "--checkout", tc.flag)
			}
			db := NewMockStore(t)
			if tc.wantSuccess {
				db.EXPECT().ListClaimCandidates(mock.Anything, []string{}).Return(nil, nil).Once()
				db.EXPECT().ListActive(mock.Anything).Return(nil, nil).Once()
				db.EXPECT().Close().Twice()
			}
			updated := false
			d := Dependencies{
				Home: func() (string, error) { return home, nil },
				Lookup: func(key string) string {
					if key == "SUSHISOUP_SOURCE_CHECKOUT" {
						return tc.env
					}
					return ""
				},
				update: func(checkout, installDir string, dry bool) {
					require.Equal(t, realSource, checkout)
					require.Equal(t, filepath.Join(home, ".local/share/sushisoup/bin"), installDir)
					require.True(t, dry)
					updated = true
				},
				Open: func(context.Context) (Store, store.Identity, error) {
					require.True(t, tc.wantSuccess)
					return db, store.Identity{}, nil
				},
			}
			var out, stderr bytes.Buffer
			code := Run(args, cwd, d, &out, &stderr)
			require.Equal(t, tc.wantSuccess, code == 0, stderr.String())
			require.Equal(t, tc.wantUpdate, updated)
			if tc.wantUpdate {
				running, err := os.Executable()
				require.NoError(t, err)
				running, err = filepath.EvalSymlinks(running)
				require.NoError(t, err)
				realHome, err := filepath.EvalSymlinks(home)
				require.NoError(t, err)
				require.Contains(t, stderr.String(), "WARN: launcher is running a different binary")
				require.Contains(t, stderr.String(), running)
				require.Contains(t, stderr.String(), filepath.Join(realHome, ".local/share/sushisoup/bin/sushisoup"))
			} else {
				require.NotContains(t, stderr.String(), "WARN:")
			}
			if !tc.wantSuccess {
				require.Equal(t, 1, code)
			}
		})
	}
}

func TestLauncherCheckoutUsesResolvedGitContext(t *testing.T) {
	checkout := launcherRepo(t).MainCheckout()
	realCheckout, err := filepath.EvalSymlinks(checkout)
	require.NoError(t, err)
	other := launcherRepo(t).MainCheckout()
	launcherGit(t, other, "switch", "-c", "wrong-repository")
	launcherFile(t, filepath.Join(checkout, "go.mod"), "module github.com/uuta/sushisoup\n")
	launcherFile(t, filepath.Join(checkout, "app/config/repositories.yml"), "repositories: []\n")
	launcherGit(t, checkout, "add", ".")
	launcherGit(t, checkout, "commit", "-qm", "sushisoup checkout fixture")
	launcherGit(t, checkout, "push", "origin", "main")

	home := t.TempDir()
	launcherFile(t, filepath.Join(home, ".config/sushisoup/env"), "PATH="+os.Getenv("PATH")+"\n")
	t.Setenv("PATH", "")
	require.NoError(t, os.Unsetenv("PATH"))

	// Reproduce a launcher invoked from a hook for a different Git repository.
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	t.Setenv("GIT_COMMON_DIR", filepath.Join(other, ".git"))
	load := func() (runtimeenv.Environment, error) {
		return runtimeenv.Resolve(os.Getwd, []string{
			"HOME=" + home,
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_DIR=" + os.Getenv("GIT_DIR"),
			"GIT_WORK_TREE=" + os.Getenv("GIT_WORK_TREE"),
			"GIT_COMMON_DIR=" + os.Getenv("GIT_COMMON_DIR"),
		}, runtimeenv.AccountHome)
	}
	for _, mode := range []string{"implicit", "explicit"} {
		t.Run(mode, func(t *testing.T) {
			dir := checkout
			args := []string{"--dry-run"}
			if mode == "explicit" {
				dir = t.TempDir()
				args = append(args, "--checkout", checkout)
			}
			var stderr bytes.Buffer
			// A successful update probe and config discovery reach the DB
			// gate. The fixture deliberately has no DB URL or runner identity.
			require.Equal(t, 2, Command(args, dir, load, &bytes.Buffer{}, &stderr), stderr.String())
			require.Contains(t, stderr.String(), "self-update: "+realCheckout+" already at origin/main")
			require.Contains(t, stderr.String(), "DB infra gate")
			require.NotContains(t, stderr.String(), "self-update skipped")
		})
	}
}
