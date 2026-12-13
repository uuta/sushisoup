package pmservice

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/reviewprocess"
	"github.com/uuta/sushisoup/internal/store"
)

func TestPMUsageBestEffort(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "completed", true: "failed"}[failed], func(t *testing.T) {
			w, job, db, model := executeFixture(t, "planning")
			w.errout = io.Discard
			job.Set("engine", "claude")
			job.Set("model", "claude-opus-5-5")
			job.Set("effort", "low")
			want := "completed"
			if failed {
				want = "failed"
			}
			db.EXPECT().RecordModelCallUsage(mock.MatchedBy(func(u store.ModelCallUsage) bool {
				return u.Source == "pm" && u.Engine == "claude" && u.CallName == "planning" && u.Outcome == want && u.InputFresh == 12 && u.CacheRead == 30
			})).Return(errors.New("DB down")).Once()
			model.EXPECT().Run(mock.Anything).RunAndReturn(func(o reviewprocess.Options) (any, error) {
				o.OnUsage(reviewprocess.Usage{InputFresh: 12, CacheRead: 30})
				if failed {
					return nil, errors.New("provider failed")
				}
				return executeResult("handoff_engineer"), nil
			}).Once()
			_, err := w.runModel(fixtureRow[store.PMStep](t, job), w.serviceCwd, time.Second)
			if failed {
				require.ErrorContains(t, err, "provider failed")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
