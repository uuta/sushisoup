// Package gittext is the shared text=True subprocess boundary for review and
// finite-run commands. Decode both streams before inspecting exit status.
package gittext

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

func Text(program string, environment []string, worktree string, args ...string) (string, error) {
	return textContext(context.Background(), program, environment, worktree, args...)
}

func textContext(parent context.Context, program string, environment []string, worktree string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	cmd := runtimeenv.Command(ctx, environment, program, append([]string{"-C", worktree}, args...)...)
	cmd.WaitDelay = time.Second
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	err := cmd.Run()
	fail := func(class, message string) (string, error) {
		return "", &reviewprotocol.Error{Class: class, Message: message}
	}
	if ctx.Err() != nil {
		return fail("TimeoutExpired", "git command timed out")
	}
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil {
		if cmd.ProcessState.ExitCode() == 0 {
			err = nil
		} else {
			err = &exec.ExitError{ProcessState: cmd.ProcessState}
		}
	}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return fail("FileNotFoundError", "could not run git")
		}
	}
	if !utf8.Valid(out.Bytes()) || !utf8.Valid(stderr.Bytes()) {
		return fail("UnicodeDecodeError", "git output is not UTF-8")
	}
	if err != nil {
		return fail("CalledProcessError", "git returned a nonzero exit status")
	}
	if slices.Contains(args, "-z") {
		return out.String(), nil
	}
	return strings.ReplaceAll(strings.ReplaceAll(out.String(), "\r\n", "\n"), "\r", "\n"), nil
}
func CheckedHead(program string, environment []string, worktree string) (string, error) {
	return CheckedHeadContext(context.Background(), program, environment, worktree)
}

func CheckedHeadContext(ctx context.Context, program string, environment []string, worktree string) (string, error) {
	if _, err := textContext(ctx, program, environment, worktree, "diff", "--no-ext-diff", "--quiet", "HEAD", "--"); err != nil {
		return "", err
	}
	return headContext(ctx, program, environment, worktree)
}

func Head(program string, environment []string, worktree string) (string, error) {
	return headContext(context.Background(), program, environment, worktree)
}

func headContext(ctx context.Context, program string, environment []string, worktree string) (string, error) {
	head, err := textContext(ctx, program, environment, worktree, "rev-parse", "--verify", "HEAD")
	return pytext.Strip(head), err
}

// TrackingRefConflict checks a for-each-ref listing of names and symbolic
// targets separated by tabs for refs that would obstruct or redirect a write.
func TrackingRefConflict(ref, refs string) bool {
	for line := range strings.SplitSeq(refs, "\n") {
		name, symbolic, _ := strings.Cut(line, "\t")
		if strings.HasPrefix(ref, name+"/") || strings.HasPrefix(name, ref+"/") || (name == ref && symbolic != "") {
			return true
		}
	}
	return false
}
