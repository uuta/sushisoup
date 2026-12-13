package config

import (
	"github.com/stretchr/testify/require"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestWatcherSettings(t *testing.T) {
	for _, tc := range []struct {
		extra                 string
		reviewers             []string
		threshold, fix, retry int
	}{
		{"", nil, 4, 2, 1},
		{`,"required_reviewers":["\u001calice\u001f"," Bob "],"review_importance_threshold":7,"ci_fix_max_attempts":0,"ci_retry_max_attempts":3`, []string{"alice", "Bob"}, 7, 0, 3},
		{`,"review_importance_threshold":999999999999999999999999,"ci_fix_max_attempts":999999999999999999999999,"ci_retry_max_attempts":999999999999999999999999`, nil, math.MaxInt64, math.MaxInt64, math.MaxInt64},
	} {
		p := filepath.Join(t.TempDir(), "config.json")
		require.NoError(t, os.WriteFile(p, []byte(`{"repositories":[{"full_name":"o/r","workspace_root":"/w","default_branch":"main"`+tc.extra+`}]}`), 0600))
		r, e := LoadRepositories(p)
		require.NoError(t, e)
		require.Equal(t, tc.reviewers, r[0].RequiredReviewers)
		require.Equal(t, tc.threshold, r[0].ReviewImportanceThreshold)
		require.Equal(t, tc.fix, r[0].CIFixMaxAttempts)
		require.Equal(t, tc.retry, r[0].CIRetryMaxAttempts)
	}
}

func TestPRReviewFixMaxRounds(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    int
		invalid bool
	}{
		{"", 1, false}, {"0", 0, false}, {"3", 3, false}, {"-1", 0, true}, {"1.5", 0, true}, {"true", 0, true}, {`"2"`, 0, true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "config.json")
			extra := ""
			if tc.value != "" {
				extra = `,"pr_review_fix_max_rounds":` + tc.value
			}
			require.NoError(t, os.WriteFile(p, []byte(`{"repositories":[{"full_name":"o/r","workspace_root":"/w","default_branch":"main"`+extra+`}]}`), 0600))
			rows, err := LoadRepositories(p)
			if tc.invalid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, rows[0].PRReviewFixMaxRounds)
		})
	}
}
