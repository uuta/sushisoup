package reviewprocess

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func TestImmutableAndExportRefusals(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "inputs", "request.json")
	content := []byte("immutable")
	if err := WriteImmutable(path, content, "request"); err != nil {
		t.Fatal(err)
	}
	if err := WriteImmutable(path, content, "request"); err != nil {
		t.Fatal(err)
	}
	if err := WriteImmutable(path, []byte("changed"), "request"); codeOf(err) != "RuntimeError" {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("mode=%v error=%v", info, err)
	}
	t.Run("identical export", func(t *testing.T) {
		worktree := t.TempDir()
		if err := ExportReviewResult(worktree, content); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(filepath.Join(worktree, "tmp", "review-result.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err = ExportReviewResult(worktree, content); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(filepath.Join(worktree, "tmp", "review-result.json"))
		if err != nil || !os.SameFile(before, after) || after.Mode().Perm() != 0600 {
			t.Fatalf("identical export replaced: %v", err)
		}
	})
	for _, kind := range []string{"outside tmp", "inside tmp symlink", "target symlink", "target directory"} {
		t.Run(kind, func(t *testing.T) {
			worktree := t.TempDir()
			outside := t.TempDir()
			tmp := filepath.Join(worktree, "tmp")
			switch kind {
			case "outside tmp":
				if err := os.Symlink(outside, tmp); err != nil {
					t.Fatal(err)
				}
			case "inside tmp symlink":
				if err := os.Mkdir(filepath.Join(worktree, "other"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("other", tmp); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.Mkdir(tmp, 0700); err != nil {
					t.Fatal(err)
				}
				if kind == "target symlink" {
					if err := os.Symlink(filepath.Join(outside, "result"), filepath.Join(tmp, "review-result.json")); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Mkdir(filepath.Join(tmp, "review-result.json"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := ExportReviewResult(worktree, content); err == nil {
				t.Fatal("accepted unsafe export")
			}
			entries, err := os.ReadDir(outside)
			if err != nil || len(entries) != 0 {
				t.Fatalf("wrote outside worktree: %v", err)
			}
		})
	}
}

func TestArtifactAndDiffRefusals(t *testing.T) {
	worktree := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(worktree, "tmp")); err != nil {
		t.Fatal(err)
	}
	job := pyjson.O("execution_id", "fixed", "artifact_relative_path", "tmp/review-executions/fixed")
	if _, err := ArtifactDir(worktree, job); codeOf(err) != "RuntimeError" || err.Error() != "artifact path escapes worktree" {
		t.Fatal(err)
	}
	job.Set("artifact_relative_path", "elsewhere")
	if _, err := ArtifactDir(worktree, job); codeOf(err) != "RuntimeError" {
		t.Fatal(err)
	}
}

func TestMetricsAggregate(t *testing.T) {
	directory := t.TempDir()
	metrics := pyjson.O("execution_id", "fixed", "model_call_count", 2, "model_calls_by_stage", pyjson.O("floor", 1, "optional", 0, "manager", 1), "input_bytes_by_lens", pyjson.O("requirements", 10, "manager", 20), "queue_wait_seconds", 1.0, "floor_runtime_seconds", 2.0, "optional_runtime_seconds", 0.0, "manager_runtime_seconds", 3.0, "total_runtime_seconds", 5.0)
	if err := PersistMetrics(directory, metrics, 1); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"metrics.attempt-3.json", "metrics.attempt-arbitrary.json"} {
		require.NoError(t, WriteJSON(filepath.Join(directory, name), metrics, pyjson.Indent, true))
	}
	metrics.Set("model_call_count", 1)
	metrics.Set("model_calls_by_stage", pyjson.O("floor", 0, "optional", 0, "manager", 1))
	metrics.Set("input_bytes_by_lens", pyjson.O("manager", 30))
	metrics.Set("queue_wait_seconds", 100.0)
	if err := PersistMetrics(directory, metrics, 2); err != nil {
		t.Fatal(err)
	}
	value, err := ReadJSON(filepath.Join(directory, "metrics.json"))
	if err != nil {
		t.Fatal(err)
	}
	got := value.(*pyjson.Object)
	if !pyjson.Equal(got.Get("attempts"), 2) || !pyjson.Equal(got.Get("model_call_count"), 3) || !pyjson.Equal(metricObject(got.Get("input_bytes_by_lens")).Get("manager"), 50) || !pyjson.Equal(got.Get("queue_wait_seconds"), 1.0) {
		t.Fatalf("aggregate %v", got)
	}
	// Duplicate fields still consume the decode budget of a saved attempt.
	oversized := "{" + strings.Repeat(`"x":0,`, 256) + `"execution_id":"fixed"}`
	require.NoError(t, os.WriteFile(filepath.Join(directory, "metrics.attempt-1.json"), []byte(oversized), 0600))
	require.NoError(t, PersistMetrics(directory, metrics, 2))
	value, err = ReadMetadata(filepath.Join(directory, "metrics.json"))
	require.NoError(t, err)
	require.True(t, pyjson.Equal(value.(*pyjson.Object).Get("attempts"), 1))
}

func TestValidateDiffStreamsLargeFiles(t *testing.T) {
	root := t.TempDir()
	file, err := os.Create(filepath.Join(root, "full.diff"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = file.Close() })
	const size = int64(100*1024*1024 + 1)
	require.NoError(t, file.Truncate(size))
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	require.NoError(t, err)
	summary := pyjson.O("text", "", "sha256", Digest(nil), "bytes", 0, "truncated", false)
	manifest := pyjson.O("kind", "review-diff-artifact/v1", "base_sha", "base", "head_sha", "head",
		"artifact_relative_path", "full.diff", "sha256", fmt.Sprintf("%x", hash.Sum(nil)), "bytes", size,
		"stat", summary, "name_status", summary)
	request := pyjson.O("diff", manifest, "reviewed_from_sha", "base", "head_sha", "head")
	got, err := ValidateDiff(root, root, request, nil)
	require.NoError(t, err)
	require.Equal(t, size, got)

	checks := 0
	_, err = ValidateDiff(root, root, request, func() bool { checks++; return checks == 2 })
	require.Equal(t, "diff_artifact_validation_cancelled", codeOf(err))

	var grow sync.Once
	_, err = ValidateDiff(root, root, request, func() bool {
		// Grow the file after its size is checked on the opened descriptor.
		grow.Do(func() { require.NoError(t, file.Truncate(size+1)) })
		return false
	})
	require.Equal(t, "diff_artifact_invalid", codeOf(err))
}

func TestArtifactPathsResolveSymlinksBeforeDotDot(t *testing.T) {
	root := t.TempDir()
	physical := filepath.Join(root, "physical")
	logical := filepath.Join(root, "logical")
	for _, dir := range []string{filepath.Join(physical, "nested"), filepath.Join(physical, "worktree"), logical} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(physical, "nested"), filepath.Join(logical, "link")); err != nil {
		t.Fatal(err)
	}
	worktree := pathutil.Join(logical, "link", "..", "worktree")
	job := pyjson.O("execution_id", "fixed", "artifact_relative_path", "tmp/review-executions/fixed")
	dir, err := ArtifactDir(worktree, job)
	if err != nil {
		t.Fatal(err)
	}
	if err = AtomicWrite(pathutil.Join(dir, "request.json"), []byte("request")); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(physical, "worktree/tmp/review-executions/fixed/request.json"))
	if err != nil || string(raw) != "request" {
		t.Fatalf("lost symlink-before-dot-dot semantics: %q %v", raw, err)
	}
	if pathutil.Join("/.worktrees", "1") != "/.worktrees/1" {
		t.Fatal("root workspace became relative")
	}
}

func TestReadArtifactSizeLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "request.json")
	require.NoError(t, os.WriteFile(path, []byte("1234"), 0600))
	raw, err := readArtifact(path, 4)
	require.NoError(t, err)
	require.Equal(t, "1234", string(raw))

	require.NoError(t, os.Truncate(path, 1<<30))
	raw, err = ReadArtifact(path)
	require.ErrorIs(t, err, ErrArtifactTooLarge)
	require.Nil(t, raw)
}
