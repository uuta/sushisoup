package resolution

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/prwatcher"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pyshlex"
	"github.com/uuta/sushisoup/internal/store"
)

const renderedRunID = "11111111-1111-4111-8111-111111111177"

// Pass paste-ready shell text through a temporary executable to recover exact
// argv. No rendered command ever invokes a real owner, Git, or DB writer.
func renderedResolutionArgv(t *testing.T, key string, fill *strings.Replacer) []string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "pm's bin", "sushisoup")
	require.NoError(t, os.MkdirAll(filepath.Dir(binary), 0700))
	require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\0' \"$@\"\n"), 0700))
	builder := prwatcher.PromptBuilder{Binary: func() (string, error) { return binary, nil }}
	run := pyjson.O("run_id", renderedRunID, "repository_full_name", "o/r", "github_issue_number", 12)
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
	values, refs, help, e := parseResolution(args[1:])
	require.NoError(t, e)
	require.False(t, help)
	require.Equal(t, key, values["comment-key"])
	require.Equal(t, []any{"test:unit"}, refs)
	h := resolutionTest(t)
	row := fixtureAs[store.ReviewComment](resolutionRow())
	row.CommentKey, row.PRNumber = key, 45
	selected := store.LauncherRun{ID: renderedRunID, Parent: "develop", Run: store.Run{Repo: "o/r", Issue: 12}}
	h.db.EXPECT().ResolveRun(mock.Anything, renderedRunID, "", 0).Return(selected, nil).Once()
	h.db.EXPECT().GetReviewComment(renderedRunID, key).Return(row, nil).Once()
	h.verifier.EXPECT().VerifyAddressedCommit("o/r", 45, "abc", row.Timestamp(), "lib/a.dart").Return("abc", nil).Once()
	h.db.EXPECT().RecordReviewCommentResolution(renderedRunID, key, mock.MatchedBy(func(f store.ReviewCommentResolution) bool {
		return f.ResolutionStatus == "addressed" && f.PMDecision == "valid_must_fix"
	})).Return(row, nil).Once()
	h.db.EXPECT().Close().Once()
	require.Zero(t, h.run(args[1:]), h.stderr.String())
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
