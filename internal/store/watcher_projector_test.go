package store_test

import (
	"context"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/projector"
	"github.com/uuta/sushisoup/internal/store"
)

type projectionGitHub func([]string) gh.Result

func (run projectionGitHub) Run(args []string) gh.Result { return run(args) }

type staleProjectionList struct {
	*store.Store
	rows []store.Run
}

func (s staleProjectionList) List(context.Context, []string, *int, int) ([]store.Run, error) {
	return s.rows, nil
}

func TestOwnerCancelSuppressesIssueProjection(t *testing.T) {
	for _, sibling := range []string{"", "done", "reviewing"} {
		t.Run("sibling="+sibling, func(t *testing.T) {
			ctx := context.Background()
			repos := []string{"o/r"}
			s, run := store.NewCancelProjectionTestStore(t, sibling)
			queued, err := s.List(ctx, repos, nil, 10)
			require.NoError(t, err)
			require.NotEmpty(t, queued)
			require.NoError(t, s.CommandCancel(run, "owner", "Work abandoned"))
			noWrites := projectionGitHub(func(args []string) gh.Result {
				t.Fatalf("projector attempted GitHub access: %q", args)
				return gh.Result{}
			})
			for _, db := range []projector.Store{s, staleProjectionList{s, queued}} {
				ok, failed, err := projector.Once(ctx, db, s.Identity, noWrites, time.Now, repos, nil, 10, io.Discard)
				require.NoError(t, err)
				require.Zero(t, ok)
				require.Zero(t, failed)
			}
			require.NotNil(t, run.WorkspaceID)
			finished, err := s.ListFinishedWorkspaceRuns()
			require.NoError(t, err)
			require.Len(t, finished, 1)
			_, err = s.RecordWorkspaceClose(finished[0], store.WorkspaceClose{State: "closed", WorkspaceID: *run.WorkspaceID})
			require.NoError(t, err)
			_, err = s.CommandResume(run.RunID, false, "owner", "Work can continue")
			require.NoError(t, err)
			rows, err := s.List(ctx, repos, nil, 10)
			require.NoError(t, err)
			require.True(t, slices.ContainsFunc(rows, func(row store.Run) bool {
				return row.RunID == run.RunID && row.Status == "ready"
			}))
		})
	}
}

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
