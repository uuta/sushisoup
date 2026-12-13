package monitor

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLaunchdConfigFailure(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		want         bool
	}{
		{"refused", "\tstate = spawn scheduled\n\tlast exit code = 78: EX_CONFIG\n", true},
		{"numeric", "state = not running\nlast exit code = 78\n", true},
		{"recovered", "state = running\nlast exit code = 78: EX_CONFIG\n", false},
		{"starting", "state = active\npid = 123\nlast exit code = 78: EX_CONFIG\n", false},
		{"successful interval", "state = not running\nlast exit code = 0\n", false},
		{"another failure", "state = not running\nlast exit code = 1\n", false},
		{"unstarted", "state = not running\n", false},
		{"environment value", "environment = {\nTOKEN => last exit code = 78\n}\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, launchdConfigFailure(tc.output))
		})
	}
}
