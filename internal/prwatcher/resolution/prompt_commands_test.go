package resolution

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/prwatcher"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pyshlex"
	"github.com/uuta/sushisoup/internal/store"
)

// Pass paste-ready shell text through a temporary executable to recover exact
// argv. No rendered command ever invokes a real owner, Git, or DB writer.
func renderedResolutionArgv(t *testing.T, key string, fill *strings.Replacer) []string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "pm's bin", "sushisoup")
	require.NoError(t, os.MkdirAll(filepath.Dir(binary), 0700))
	require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\0' \"$@\"\n"), 0700))
	builder := prwatcher.PromptBuilder{Binary: func() (string, error) { return binary, nil }}
	run := pyjson.O("run_id", testRunID, "repository_full_name", "o/r", "github_issue_number", 12)
	prompt, e := builder.BuildValidation(fixtureAs[store.WatcherRun](run), prwatcher.PRReality{PRNumber: "45"}, []string{key})
	require.NoError(t, e)
	_, command, ok := strings.Cut(prompt, "\n       "+pyshlex.Quote(binary)+" record-review-comment-resolution ")
	require.True(t, ok, "resolution command missing from prompt")
	command, _, _ = strings.Cut(command, "\n")
	command = fill.Replace(pyshlex.Quote(binary) + " record-review-comment-resolution " + command)
	out, e := exec.Command("/bin/sh", "-c", command).Output()
	require.NoError(t, e)
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

func TestRenderedResolutionCommandParser(t *testing.T) {
	const key = "111:198cdd09d3f6"
	args := renderedResolutionArgv(t, key, strings.NewReplacer(
		"<unresolved|addressed|rejected|needs_user_judgment>", "addressed",
		"<verdict>", "valid_must_fix",
		"[--commit-sha <sha>]", "--commit-sha abc",
		"<text>", "'verified locally'",
		"[--verification-ref <durable-ref>]", "--verification-ref 'test:unit'",
		"[--github-reply-id <id>]", "--github-reply-id 123",
		"[--user-question <question>]", "--user-question 'a question'",
	))
	var out, stderr bytes.Buffer
	values, refs, help, e := parseResolution(args[1:])
	require.NoError(t, e)
	require.False(t, help)
	require.Equal(t, key, values["comment-key"])
	require.Equal(t, []any{"test:unit"}, refs)
	opened := false
	code := RunResolution(args[1:], ResolutionDependencies{Open: func() (Store, error) { opened = true; return nil, errors.New("parser reached open hook") }}, &out, &stderr)
	require.Equal(t, 1, code, stderr.String())
	require.True(t, opened, stderr.String())
}

func TestRecordResolutionCommandCommentKey(t *testing.T) {
	for _, key := range []string{"-6194136791439984026:c60662d21aa5", "4798908425:59b25e8ed308"} {
		t.Run(key, func(t *testing.T) {
			args := renderedResolutionArgv(t, key, strings.NewReplacer(
				"<unresolved|addressed|rejected|needs_user_judgment>", "unresolved",
				"<verdict>", "valid_must_fix",
				"[--commit-sha <sha>]", "",
				"<text>", "'verified locally'",
				"[--verification-ref <durable-ref>]", "--verification-ref test:unit",
				"[--github-reply-id <id>]", "",
				"[--user-question <question>]", "",
			))
			values, _, help, err := parseResolution(args[1:])
			require.NoError(t, err)
			require.False(t, help)
			require.Equal(t, key, values["comment-key"])
		})
	}
}
