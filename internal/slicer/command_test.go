package slicer

import (
	"io"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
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
