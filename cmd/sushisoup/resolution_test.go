package main

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolutionRegistration(t *testing.T) {
	run := isolatedRun(t)
	var out, stderr bytes.Buffer
	require.Zero(t, run([]string{"record-review-comment-resolution", "--help"}, &out, &stderr))
	require.Contains(t, out.String(), "--verification-ref")
	for _, args := range [][]string{nil, {"unknown"}} {
		stderr.Reset()
		require.Equal(t, 2, run(args, &out, &stderr))
		require.Contains(t, stderr.String(), "|record-review-comment-resolution|")
	}
}
