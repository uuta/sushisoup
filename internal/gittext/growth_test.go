package gittext

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMeasureRepairGrowth(t *testing.T) {
	tree := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", tree, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test"}, args...)...)
		raw, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", raw)
		return strings.TrimSpace(string(raw))
	}
	write := func(path, content string) {
		t.Helper()
		full := filepath.Join(tree, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0600))
	}
	git("init")
	write("src/a.go", "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\n")
	write("src/日本語 file", "old\n")
	write("prior/src/a.go", "unchanged path\n")
	write("legacy.go", "moved without a code change\n")
	git("add", ".")
	git("commit", "-m", "first submission")
	first := git("rev-parse", "HEAD")
	write("src/a.go", "a\nreplacement\nc\nd\ne\nf\ng\nh\nnew1\nnew2\ni\nj\nk\n")
	write("src/日本語 file", "new\n")
	write("binary", "\x01\x00")
	git("mv", "legacy.go", "moved.go")
	git("add", ".")
	git("commit", "-m", "two hunks and a quoted path")
	locations := []string{"src/a.go:2", "/checkout/src/a.go:8-9", "src/a.go:10", "src/a.go:3", "src/a.go:12", "othersrc/a.go:2", "src/a.go", "`src/a.go:3`, src/a.go:9", "`src/日本語 file`:1", "src/a.go:2:5", "prior/src/a.go:2", "/fixture/prior/src/a.go:2", "moved.go:1"}
	got, err := MeasureRepairGrowth(t.Context(), "git", nil, tree, first, git("rev-parse", "HEAD"), locations)
	require.NoError(t, err)
	require.Equal(t, 4, got.Added)
	require.Equal(t, 2, got.Deleted)
	require.Len(t, got.Files, 4)
	require.Nil(t, got.Files[0].Added)
	require.Equal(t, []LineRange{{2, 2}, {9, 10}}, got.Files[2].AddedLines)
	require.Equal(t, []LineRange{{1, 1}}, got.Files[3].AddedLines)
	require.Empty(t, got.Files[1].AddedLines)
	want := []*bool{new(true), new(true), new(true), new(false), new(false), new(false), nil, new(false), new(true), new(true), new(false), new(false), new(false)}
	for i, f := range got.Findings {
		require.Equal(t, want[i], f.InRepairAddedCode, locations[i])
	}
}
