package reviewprocess

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/uuta/sushisoup/internal/pathutil"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func Digest(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }
func runtimeError(message string) error {
	return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, message)
}
func inside(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator)) && !filepath.IsAbs(relative)
}

func ArtifactDir(worktree string, job *pyjson.Object) (string, error) {
	path, _ := job.Get("artifact_relative_path").(string)
	return ExecutionArtifactDir(worktree, pyjson.Str(job.Get("execution_id")), path)
}

func ExecutionArtifactDir(worktree, executionID, artifactPath string) (string, error) {
	expected := pathutil.Join("tmp", "review-executions", executionID)
	if artifactPath != filepath.ToSlash(expected) {
		return "", runtimeError("unexpected execution artifact path")
	}
	directory := pathutil.Join(worktree, expected)
	resolved, err := pathutil.RealPath(directory)
	if err != nil {
		return "", err
	}
	root, err := pathutil.RealPath(worktree)
	if err != nil {
		return "", err
	}
	if !inside(root, resolved) {
		return "", runtimeError("artifact path escapes worktree")
	}
	return directory, nil
}
func stageBytes(path string, content []byte) (string, error) {
	if err := os.MkdirAll(pathutil.Parent(path), 0755); err != nil {
		return "", fileError(err)
	}
	file, err := os.CreateTemp(pathutil.Parent(path), "."+filepath.Base(path)+".")
	if err != nil {
		return "", fileError(err)
	}
	name := file.Name()
	complete := false
	defer func() {
		file.Close()
		if !complete {
			os.Remove(name)
		}
	}()
	if _, err = file.Write(content); err != nil {
		return "", fileError(err)
	}
	if err = file.Sync(); err != nil {
		return "", fileError(err)
	}
	if err = file.Close(); err != nil {
		return "", fileError(err)
	}
	complete = true
	return name, nil
}
func AtomicWrite(path string, content []byte) error {
	stage, err := stageBytes(path, content)
	if err != nil {
		return err
	}
	defer os.Remove(stage)
	if err = os.Rename(stage, path); err != nil {
		return fileError(err)
	}
	return nil
}
func WriteImmutable(path string, content []byte, description string) error {
	check := func(message string) error {
		info, err := os.Lstat(path)
		if err != nil {
			return fileError(err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return runtimeError(message)
		}
		raw, err := readArtifact(path, int64(len(content)))
		if errors.Is(err, ErrArtifactTooLarge) {
			return runtimeError(message)
		}
		if err != nil {
			return fileError(err)
		}
		if !bytes.Equal(raw, content) {
			return runtimeError(message)
		}
		return nil
	}
	if _, err := os.Stat(path); err == nil {
		return check(description + " already has different immutable input")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fileError(err)
	}
	stage, err := stageBytes(path, content)
	if err != nil {
		return err
	}
	defer os.Remove(stage)
	err = os.Link(stage, path)
	if errors.Is(err, os.ErrExist) {
		return check("concurrent " + description + " identity conflict")
	}
	if err != nil {
		return fileError(err)
	}
	return nil
}

func ExportReviewResult(worktree string, content []byte) error {
	root, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		return fileError(err)
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return fileError(err)
	}
	parent := pathutil.Join(root, "tmp")
	if err = os.MkdirAll(parent, 0755); err != nil {
		return fileError(err)
	}
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return fileError(err)
	}
	if !inside(root, resolved) {
		return runtimeError("canonical review path escapes worktree")
	}
	directory, err := os.OpenFile(parent, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return fileError(err)
	}
	defer directory.Close()
	// Root gives descriptor-relative rename/open operations on both supported
	// Unix platforms. Compare directory identities before any access so a
	// concurrent replacement between the two opens cannot redirect the export.
	bound, err := os.OpenRoot(parent)
	if err != nil {
		return fileError(err)
	}
	defer bound.Close()
	a, err := directory.Stat()
	if err != nil {
		return fileError(err)
	}
	b, err := bound.Stat(".")
	if err != nil {
		return fileError(err)
	}
	if !os.SameFile(a, b) {
		return runtimeError("canonical review directory changed")
	}
	const target = "review-result.json"
	info, err := bound.Lstat(target)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return runtimeError("canonical review target must not be a symlink")
		}
		if !info.Mode().IsRegular() {
			return runtimeError("canonical review target must be a regular file")
		}
		existing, err := bound.OpenFile(target, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return fileError(err)
		}
		raw, readErr := readRegularArtifact(existing, int64(len(content)))
		existing.Close()
		if readErr != nil && !errors.Is(readErr, ErrArtifactTooLarge) {
			return fileError(readErr)
		}
		if readErr == nil && bytes.Equal(raw, content) {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fileError(err)
	}
	var token [16]byte
	if _, err = rand.Read(token[:]); err != nil {
		return err
	}
	staged := fmt.Sprintf(".review-result.json.%x", token)
	file, err := bound.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return fileError(err)
	}
	defer bound.Remove(staged)
	defer file.Close()
	if _, err = file.Write(content); err != nil {
		return fileError(err)
	}
	if err = file.Sync(); err != nil {
		return fileError(err)
	}
	if err = file.Close(); err != nil {
		return fileError(err)
	}
	if err = bound.Rename(staged, target); err != nil {
		return fileError(err)
	}
	if err = directory.Sync(); err != nil {
		return fileError(err)
	}
	return nil
}

const maxArtifactBytes = 16 * 1024 * 1024

var (
	ErrNonRegularArtifact = errors.New("review artifact must be a regular file")
	ErrArtifactTooLarge   = errors.New("review artifact exceeds the size limit")
)

// ReadArtifact checks the opened file before reading. A FIFO without a
// writer cannot block the open, including when it races path resolution.
func ReadArtifact(path string) ([]byte, error) {
	return readArtifact(path, maxArtifactBytes)
}

func readArtifact(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readRegularArtifact(f, limit)
}

func readRegularArtifact(f *os.File, limit int64) ([]byte, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, &os.PathError{Op: "read", Path: f.Name(), Err: syscall.EISDIR}
	}
	if !info.Mode().IsRegular() {
		return nil, &os.PathError{Op: "read", Path: f.Name(), Err: ErrNonRegularArtifact}
	}
	if info.Size() > limit {
		return nil, &os.PathError{Op: "read", Path: f.Name(), Err: ErrArtifactTooLarge}
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(raw)) > limit {
		return nil, &os.PathError{Op: "read", Path: f.Name(), Err: ErrArtifactTooLarge}
	}
	return raw, err
}

func ReadJSON(path string) (any, error) {
	return readJSON(path, pyjson.DecodeOptions{})
}

// ReadMetadata bounds the structure of saved decisions and metrics, including
// duplicate members, before decoding worktree data without a stored digest.
func ReadMetadata(path string) (any, error) {
	return readJSON(path, pyjson.DecodeOptions{MaxValues: 256, MaxDepth: 16, MaxIntegerDigits: 128})
}

func readJSON(path string, options pyjson.DecodeOptions) (any, error) {
	raw, err := ReadArtifact(path)
	if err != nil {
		if errors.Is(err, ErrNonRegularArtifact) || errors.Is(err, ErrArtifactTooLarge) {
			return nil, err
		}
		return nil, fileError(err)
	}
	return decodeJSON(raw, options)
}
func DecodeJSON(raw []byte) (any, error) {
	return decodeJSON(raw, pyjson.DecodeOptions{})
}
func decodeJSON(raw []byte, options pyjson.DecodeOptions) (any, error) {
	v, err := pyjson.DecodeWithOptions(raw, options)
	if err != nil {
		class := string(reviewprotocol.ClassJSONDecodeError)
		if errors.Is(err, pyjson.ErrUTF8) {
			class = string(reviewprotocol.ClassUnicodeDecodeError)
		}
		return nil, &reviewprotocol.Error{Class: class, Message: err.Error()}
	}
	return v, nil
}
func WriteJSON(path string, value any, mode pyjson.Mode, newline bool) error {
	raw, err := pyjson.Encode(value, mode)
	if err != nil {
		return reviewprotocol.NewError(reviewprotocol.ClassUnicodeEncodeError, err.Error())
	}
	if newline {
		raw = append(raw, '\n')
	}
	return AtomicWrite(path, raw)
}

// ValidateDiff verifies the bound bytes without retaining the external diff.
func ValidateDiff(worktree, directory string, request *pyjson.Object, stopping func() bool) (int64, error) {
	if text, ok := request.Get("diff").(string); ok {
		return int64(len(text)), nil
	}
	m, err := reviewprotocol.ValidateDiffManifest(request.Get("diff"))
	if err != nil {
		return 0, err
	}
	path := pathutil.Join(directory, "full.diff")
	relative, err := filepath.Rel(worktree, path)
	if err != nil {
		return 0, err
	}
	if m.Get("artifact_relative_path") != filepath.ToSlash(relative) || !pyjson.Equal(m.Get("base_sha"), request.Get("reviewed_from_sha")) || !pyjson.Equal(m.Get("head_sha"), request.Get("head_sha")) {
		return 0, executionError(reviewprotocol.CodeDiffArtifactInvalid)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return 0, executionError(reviewprotocol.CodeDiffArtifactMissing)
	}
	if errors.Is(err, syscall.ELOOP) {
		return 0, executionError(reviewprotocol.CodeDiffArtifactInvalid)
	}
	if err != nil {
		return 0, fileError(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, fileError(err)
	}
	size := info.Size()
	if !info.Mode().IsRegular() || !pyjson.Equal(size, m.Get("bytes")) {
		return 0, executionError(reviewprotocol.CodeDiffArtifactInvalid)
	}
	hash := sha256.New()
	buffer := make([]byte, 64*1024)
	remaining := size
	for {
		if stopping != nil && stopping() {
			return 0, executionError(reviewprotocol.CodeDiffArtifactValidationCancelled)
		}
		// Probe for EOF after hashing the exact byte count, even if the file
		// grew after Stat. Never read more than one byte beyond the manifest.
		n, readErr := f.Read(buffer[:min(int64(len(buffer)), max(remaining, 1))])
		if int64(n) > remaining {
			return 0, executionError(reviewprotocol.CodeDiffArtifactInvalid)
		}
		hash.Write(buffer[:n])
		remaining -= int64(n)
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return 0, fileError(readErr)
		}
	}
	if remaining != 0 || fmt.Sprintf("%x", hash.Sum(nil)) != m.Get("sha256") {
		return 0, executionError(reviewprotocol.CodeDiffArtifactInvalid)
	}
	return size, nil
}

func metricNumber(value any) float64 {
	switch n := value.(type) {
	case float64:
		return n
	default:
		var result float64
		fmt.Sscan(pyjson.Str(value), &result)
		return result
	}
}
func metricObject(value any) *pyjson.Object {
	o, _ := value.(*pyjson.Object)
	if o == nil {
		return pyjson.O()
	}
	return o
}
func PersistMetrics(directory string, metrics *pyjson.Object, attempt int) error {
	if attempt < 1 || attempt > reviewprotocol.MaxExecutionAttempts {
		return runtimeError("invalid review metrics attempt")
	}
	attemptPath := func(n int) string {
		return pathutil.Join(directory, fmt.Sprintf("metrics.attempt-%d.json", n))
	}
	if err := WriteJSON(attemptPath(attempt), metrics, pyjson.Indent, true); err != nil {
		return err
	}
	attempts := make([]*pyjson.Object, 0, attempt)
	for n := 1; n < attempt; n++ {
		value, err := ReadMetadata(attemptPath(n))
		if prior, ok := value.(*pyjson.Object); err == nil && ok &&
			pyjson.Equal(prior.Get("execution_id"), metrics.Get("execution_id")) &&
			pyjson.Equal(prior.Get("generation"), metrics.Get("generation")) {
			attempts = append(attempts, prior)
		}
	}
	attempts = append(attempts, metrics)
	aggregate := metrics.Copy()
	aggregate.Set("attempts", len(attempts))
	stages := pyjson.O("floor", 0, "optional", 0, "manager", 0)
	inputs := pyjson.O()
	calls := 0
	for _, a := range attempts {
		calls += int(metricNumber(a.Get("model_call_count")))
		for _, stage := range []string{"floor", "optional", "manager"} {
			stages.Set(stage, int(metricNumber(stages.Get(stage)))+int(metricNumber(metricObject(a.Get("model_calls_by_stage")).Get(stage))))
		}
		for _, f := range metricObject(a.Get("input_bytes_by_lens")).Fields {
			inputs.Set(f.Key, int(metricNumber(inputs.Get(f.Key)))+int(metricNumber(f.Value)))
		}
	}
	aggregate.Set("model_call_count", calls)
	aggregate.Set("model_calls_by_stage", stages)
	aggregate.Set("input_bytes_by_lens", inputs)
	for _, key := range []string{"floor_runtime_seconds", "optional_runtime_seconds", "manager_runtime_seconds", "total_runtime_seconds"} {
		sum := 0.0
		for _, a := range attempts {
			sum += metricNumber(a.Get(key))
		}
		aggregate.Set(key, sum)
	}
	aggregate.Set("queue_wait_seconds", attempts[0].Get("queue_wait_seconds"))
	return WriteJSON(pathutil.Join(directory, "metrics.json"), aggregate, pyjson.Indent, true)
}
