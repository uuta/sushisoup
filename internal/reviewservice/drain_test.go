package reviewservice

import (
	"context"
	"io"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/store"
)

func TestSupervisedTransitionRetry(t *testing.T) {
	aborted := &pgconn.PgError{Code: "57014"}
	disposition := &store.ReviewExecution{RunID: fixtureRunID, State: "uncertain"}
	fields := store.ReviewTransition{Outcome: pointer("uncertain_writer")}
	for _, tc := range []struct {
		name          string
		first, second error
		want          *store.ReviewExecution
	}{
		{name: "confirmed rollback", first: aborted, want: disposition},
		{name: "persistent contention", first: aborted, second: aborted},
		{name: "lost confirmation", first: io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := NewMockStore(t)
			command, cancel := context.WithCancel(t.Context())
			cancel()
			w := worker{db: db, d: Dependencies{commandContext: command}}
			db.EXPECT().ReviewTransition("job", "owner", "running", "uncertain", fields).Return(nil, tc.first).Once()
			if tc.first == aborted {
				db.EXPECT().ReviewTransition("job", "owner", "running", "uncertain", fields).Return(tc.want, tc.second).Once()
			}
			got, err := w.transition("job", "owner", "running", "uncertain", fields)
			require.Equal(t, tc.want, got)
			if tc.want != nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, errUnconfirmedReview)
			}
		})
	}
}
