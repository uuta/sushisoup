package reviewservice

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/store"
)

func TestUsageIncludesFailedAttemptAndRetry(t *testing.T) {
	e, db, model := lensExecution(t)
	e.w.errout = io.Discard
	for attempt := 1; attempt <= 2; attempt++ {
		e.attempt = attempt
		db.EXPECT().ReviewCallEvent("job", "old-owner", fmt.Sprintf("requirements_policy_attempt_%d", attempt), mock.Anything).Return(nil).Once()
		db.EXPECT().ReviewEvent("job", "old-owner", "requirements_started").Return(nil).Once()
		outcome := "completed"
		if attempt == 1 {
			outcome = "failed"
			db.EXPECT().ReviewCallEvent("job", "old-owner", "requirements_failure_attempt_1", mock.Anything).Return(nil).Once()
		} else {
			db.EXPECT().ReviewCallEvent("job", "old-owner", callCompletionKey("requirements", attempt), mock.Anything).Return(nil).Once()
		}
		db.EXPECT().RecordModelCallUsage(mock.MatchedBy(func(u store.ModelCallUsage) bool {
			return u.Source == "review" && u.ExecutionID == "job" && u.CallName == "requirements" && u.Attempt == attempt && u.Outcome == outcome && u.InputFresh == 40 && !u.ObservedAt.IsZero()
		})).Return(errors.New("usage store unavailable")).Once()
		model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
			o.OnUsage(reviewprocess.Usage{InputFresh: 40})
			if attempt == 1 {
				return nil, errors.New("provider failure")
			}
			return executionDocument(false), nil
		}).Once()
		_, err := e.call("requirements", []any{"codex", "model", "low"}, "prompt", "floor", "schema.json", lensValidator)
		if attempt == 1 {
			require.ErrorContains(t, err, "provider failure")
		} else {
			require.NoError(t, err)
		}
	}
}
