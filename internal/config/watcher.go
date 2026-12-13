package config

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/uuta/sushisoup/internal/pytext"
)

func loadRequiredReviewers(lists configStringLists, value any, row int) ([]string, error) {
	if value == nil {
		return nil, nil
	}
	logins, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("repositories[%d].required_reviewers must be a list of GitHub logins", row)
	}
	return lists.convert(logins, func(i int, login any) (string, error) {
		s, ok := login.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return "", fmt.Errorf("repositories[%d].required_reviewers[%d] must be a non-empty string", row, i)
		}
		return pytext.Strip(s), nil
	})
}

// Called only after LoadRepositories has validated every optional field.
func retainWatcherSettings(entry *Repository, row map[string]any) {
	number := func(key string, fallback int) int {
		n, ok := row[key].(json.Number)
		if !ok {
			return fallback
		}
		v, e := n.Int64()
		if e != nil {
			return math.MaxInt64
		}
		return int(v)
	}
	entry.ReviewImportanceThreshold = number("review_importance_threshold", 4)
	entry.PRReviewFixMaxRounds = number("pr_review_fix_max_rounds", 1)
	entry.CIFixMaxAttempts = number("ci_fix_max_attempts", 2)
	entry.CIRetryMaxAttempts = number("ci_retry_max_attempts", 1)
}
