package store_test

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/projector"
	"github.com/uuta/sushisoup/internal/store"
)

type projectionGitHub func([]string) gh.Result

func (run projectionGitHub) Run(args []string) gh.Result { return run(args) }

func TestWatcherProjectionCompatibility(t *testing.T) {
	ctx := context.Background()
	s := store.NewWatcherProjectionTestStore(t)
	selected, err := s.ResolveRun(ctx, "", "o/r", 1)
	require.NoError(t, err)
	for _, tc := range []struct {
		name      string
		review    *bool
		direction string
		labels    string
	}{
		{"true", new(true), "--add-label", `[{"name":"status:pr-open"},{"name":"attention:ci-failed"}]`},
		{"false", new(false), "--remove-label", `[{"name":"status:pr-open"},{"name":"attention:ci-failed"},{"name":"attention:review"}]`},
		{"null", nil, "", `[{"name":"status:pr-open"},{"name":"attention:ci-failed"},{"name":"attention:review"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Microsecond)
			at := store.PythonTimestamp(now)
			_, applied, err := s.RecordIssueLabelProjectionObservation(selected.ID, "pr_watching", 7, "feat/1", at,
				store.IssueLabelProjection{HeadSHA: new("abcdef1234567"), ObservedAt: &at,
					Attention: &store.IssueAttention{CIFailed: true, Review: tc.review}})
			require.NoError(t, err)
			require.True(t, applied)

			row, err := s.Get(ctx, store.Run{RunID: selected.ID})
			require.NoError(t, err)
			projection := row.Metadata[store.ProjectionKey].(map[string]any)
			require.Equal(t, at, projection["observed_at"])
			require.Equal(t, "abcdef1234567", projection["head_sha"])
			var review any
			if tc.review != nil {
				review = *tc.review
			}
			require.Equal(t, map[string]any{
				"attention:ci-failed": true, "attention:conflict": false, "attention:review": review,
			}, projection["attention"])

			var calls [][]string
			github := projectionGitHub(func(args []string) gh.Result {
				calls = append(calls, args)
				if args[1] == "view" {
					return gh.Result{Out: `{"labels":` + tc.labels + `}`}
				}
				return gh.Result{}
			})
			ok, failed, err := projector.Once(ctx, s, s.Identity, github, func() time.Time { return now }, []string{"o/r"}, nil, 1, io.Discard)
			require.NoError(t, err)
			require.Equal(t, 1, ok)
			require.Zero(t, failed)

			want := [][]string{{"issue", "view", "1", "--repo", "o/r", "--json", "labels"}}
			if tc.direction != "" {
				want = append(want, []string{"issue", "edit", "1", "--repo", "o/r", tc.direction, "attention:review"})
			}
			require.Equal(t, want, calls)
		})
	}
}
