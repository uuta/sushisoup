package slicer

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func TestSliceFlags(t *testing.T) {
	base := []string{"--repo", "owner/repo", "--goal", "Add behavior"}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--goal-file", "goal.md"}, "exactly one"},
		{[]string{"--from-issue", "0"}, "exactly one"},
		{[]string{"--max-slices", "6"}, "between 1 and 5"},
		{[]string{"--max-slices", "0"}, "between 1 and 5"},
		{[]string{"--parent", "-1"}, "must be positive"},
		{[]string{"--create", "--dry-run"}, "mutually exclusive"},
		{[]string{"--model", "fixture"}, "non-empty model tokens"},
		{[]string{"--engine", "AsTrA", "--model", "fixture", "--effort", "low"}, "astra is not supported"},
		{[]string{"--engine", "codex", "--model", "fixture", "--effort", `low" + ""`}, "non-empty model tokens"},
	} {
		_, err := parse(append(slices.Clone(base), tc.args...), io.Discard, io.Discard)
		require.ErrorContains(t, err, tc.want, "%v", tc.args)
	}
	o, err := parse(base, io.Discard, io.Discard)
	require.NoError(t, err)
	require.Equal(t, 3, o.maximum)
	require.False(t, o.create)
}

func TestConfiguredCheckoutUsesHomeInsteadOfCurrentDirectory(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	trusted := filepath.Join(root, "trusted")
	shadow := filepath.Join(root, "shadow")
	for _, checkout := range []string{trusted, shadow} {
		require.NoError(t, os.MkdirAll(checkout, 0700))
		require.NoError(t, exec.Command("git", "init", "--quiet", checkout).Run())
	}
	writeConfig := func(path, checkout string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		data := fmt.Appendf(nil, "repositories:\n- full_name: owner/repo\n  workspace_root: %q\n  default_branch: main\n  main_checkout_path: %q\n", root, checkout)
		require.NoError(t, os.WriteFile(path, data, 0600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(shadow, "go.mod"), []byte("module github.com/uuta/sushisoup\n"), 0600))
	writeConfig(filepath.Join(shadow, "app/config/repositories.yml"), shadow)
	writeConfig(filepath.Join(home, ".config/sushisoup/repositories.yml"), trusted)
	t.Chdir(shadow)

	load := func(source string) runtimeenv.Environment {
		t.Helper()
		env, err := runtimeenv.Resolve(os.Getwd, []string{"HOME=" + home, runtimeenv.FileKey + "=", "SUSHISOUP_SOURCE_CHECKOUT=" + source}, func() (string, error) {
			return home, nil
		})
		require.NoError(t, err)
		return env
	}
	o := options{repo: "owner/repo"}
	checkout, err := configuredCheckout(t.Context(), o, load(""))
	require.NoError(t, err)
	expected, err := filepath.EvalSymlinks(trusted)
	require.NoError(t, err)
	require.Equal(t, expected, checkout)

	_, err = configuredCheckout(t.Context(), o, load("."))
	require.ErrorContains(t, err, "must be absolute")
	checkout, err = configuredCheckout(t.Context(), o, load(shadow))
	require.NoError(t, err)
	expected, err = filepath.EvalSymlinks(shadow)
	require.NoError(t, err)
	require.Equal(t, expected, checkout)
}

func TestMacCodexContextIncludesOnlyTrackedGuidance(t *testing.T) {
	checkout := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		raw, err := exec.Command("git", append([]string{"-C", checkout}, args...)...).CombinedOutput()
		require.NoError(t, err, string(raw))
	}
	git("init", "--quiet")
	for name, text := range map[string]string{
		"README.md": "Tracked repository guidance",
		"main.go":   "package main",
		"AGENTS.md": "Untracked fixture guidance",
		".env":      "Untracked fixture credential",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(checkout, name), []byte(text), 0600))
	}
	git("add", "--", "README.md", "main.go")
	got, err := macCodexContext(t.Context(), checkout, os.Environ())
	require.NoError(t, err)
	require.Contains(t, got, "Tracked repository guidance")
	require.Contains(t, got, "main.go")
	require.NotContains(t, got, "Untracked")
}
