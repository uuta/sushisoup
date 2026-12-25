package slicer

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func TestCheckoutContext(t *testing.T) {
	checkout := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = checkout
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
	}
	git("init")
	paths := []string{
		"README.md", "docs/AGENTS.md", "internal/approval_rules.go",
		"internal/disapproval.go", "docs/unrelated.md",
		"approval/.env", "approval/.env.local", "approval/server.pem", "approval/server.KEY",
	}
	for _, name := range paths {
		full := filepath.Join(checkout, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0700))
		require.NoError(t, os.WriteFile(full, []byte(name), 0600))
	}
	git("add", "-f", ".")
	git("-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "fixture")

	inventory, excerpts, err := checkoutContext(t.Context(), checkout, runtimeenv.Environment{}, "Review approval behavior")
	require.NoError(t, err)
	require.ElementsMatch(t, paths, inventory)
	require.ElementsMatch(t, []sourceExcerpt{
		{"README.md", "README.md"},
		{"docs/AGENTS.md", "docs/AGENTS.md"},
		{"internal/approval_rules.go", "internal/approval_rules.go"},
	}, excerpts)
}
