package agentrun

import (
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"testing"
	"time"
)

func TestDirectGH(t *testing.T) {
	start := time.Now()
	_, err := runDirectGH("sleep", 100*time.Millisecond, []string{"5"})
	require.Equal(t, "TimeoutError", class(err))
	require.EqualError(t, err, "gh timed out after 100ms: gh 5")
	require.Less(t, time.Since(start), time.Second)
	for _, tc := range []struct {
		program string
		code    int
	}{{"true", 0}, {"false", 1}} {
		t.Run(tc.program, func(t *testing.T) {
			result, err := runDirectGH(tc.program, time.Second, nil)
			require.NoError(t, err)
			require.Equal(t, tc.code, result.Code)
		})
	}
	_, err = runDirectGH(t.TempDir()+"/missing", time.Second, nil)
	require.Equal(t, "FileNotFoundError", class(err))
}

func TestDirectGHWaitDelay(t *testing.T) {
	previous := gh.WaitDelay
	gh.WaitDelay = 20 * time.Millisecond
	t.Cleanup(func() { gh.WaitDelay = previous })
	result, err := runDirectGH("/bin/sh", time.Second, []string{"-c", "/bin/sleep 0.2 &"})
	require.NoError(t, err)
	require.Zero(t, result.Code)
}
