package store

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestCommandCancel(t *testing.T) {
	s, _ := testStore(t)
	for i, scenario := range []string{"no PR", "closed PR", "discovered closed PR", "engineering", "read failed", "event failed"} {
		t.Run(scenario, func(t *testing.T) {
			r := projectionSeed(t, s, i+1, "claimed", nil)
			launcherExec(t, s, `UPDATE agent_runs SET source_repository='upstream/repo',approved_task='{}',status='blocked',block_reason='stopped'
				WHERE run_id=$1`, r.RunID)
			var pr *int
			switch scenario {
			case "closed PR", "discovered closed PR":
				number := 73
				pr = &number
				if scenario == "closed PR" {
					launcherExec(t, s, `UPDATE agent_runs SET pr_number=$2 WHERE run_id=$1`, r.RunID, number)
				}
			case "engineering":
				launcherExec(t, s, `UPDATE agent_runs SET status='engineering',block_reason=NULL WHERE run_id=$1`, r.RunID)
			case "event failed":
				launcherExec(t, s, `ALTER TABLE run_events ADD CONSTRAINT refuse_cancel_event CHECK (payload->>'reason' <> 'failed audit')`)
			}

			reason := "Owner stopped this work"
			if scenario == "event failed" {
				reason = "failed audit"
			}
			before, err := s.ReadPMRun(r.RunID)
			require.NoError(t, err)
			err = s.CommandCancel(r.RunID, "operator", reason, func(run *PMRun, path string) (*int, error) {
				require.NotEqual(t, "engineering", scenario)
				require.Empty(t, path)
				require.Equal(t, before.PRNumber, run.PRNumber)
				if scenario == "read failed" {
					return nil, errors.New("GitHub unavailable")
				}
				return pr, nil
			})
			after, readErr := s.ReadPMRun(r.RunID)
			require.NoError(t, readErr)
			switch scenario {
			case "engineering", "read failed", "event failed":
				require.Error(t, err)
				require.Equal(t, before, after)
				if scenario == "engineering" {
					require.True(t, reviewprotocol.IsClass(err, reviewprotocol.ClassValueError))
					require.ErrorContains(t, err, "engineering; stop the run first with mark-blocked")
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, "cancelled", after.Status)
			require.Nil(t, after.BlockReason)
			require.Equal(t, pr, after.PRNumber)
			var actor, saved string
			require.NoError(t, s.conn.QueryRow(t.Context(), `SELECT actor,payload->>'reason' FROM run_events
				WHERE agent_run_id=$1 AND kind=$2`, r.RunID, RunEventCancelled).Scan(&actor, &saved))
			require.Equal(t, "operator", actor)
			require.Equal(t, reason, saved)

			err = s.CommandCancel(r.RunID, "operator", "repeat", func(*PMRun, string) (*int, error) {
				t.Fatal("repeat cancellation read GitHub")
				return nil, nil
			})
			require.ErrorContains(t, err, "status cancelled")
			resume, err := s.CommandResume(r.RunID, false, "operator", "restart")
			if pr == nil {
				require.NoError(t, err)
				require.Equal(t, "ready", resume.Status)
			} else {
				require.ErrorContains(t, err, "cancelled run already has a PR")
			}
		})
	}
}

func TestCancelFencesPRPreparation(t *testing.T) {
	s, _ := testStore(t)
	effect := seedPREffect(t, s)
	r := projectionGet(t, s, Run{Repo: "o/r", Issue: 1})
	// Even a previous generation can still have a reserved writer.
	require.Equal(t, "applying", effect.Get("effect_state"))
	id := pyjson.Str(effect.Get("step_execution_id"))
	launcherExec(t, s, `UPDATE pm_step_executions SET run_generation=gen_random_uuid() WHERE step_execution_id=$1`, id)
	_, err := s.CommandMarkBlocked(r.RunID, "stop")
	require.NoError(t, err)
	for _, disposition := range []string{"applying", "uncertain"} {
		if disposition == "uncertain" {
			_, err := s.PMBlock(id, "writer completion unknown", "effect_pr_writer_completion_unverified", true, nil)
			require.NoError(t, err)
		}
		err := s.CommandCancel(r.RunID, "operator", "stop", func(*PMRun, string) (*int, error) {
			t.Fatalf("read GitHub with %s PR preparation", disposition)
			return nil, nil
		})
		require.ErrorContains(t, err, "PR preparation is in flight or unresolved")
		require.Equal(t, "blocked", projectionGet(t, s, r).Status)
	}
}

func TestCancelAfterUncertainPRWriterExit(t *testing.T) {
	s, _ := testStore(t)
	effect := seedPREffect(t, s)
	id := pyjson.Str(effect.Get("step_execution_id"))
	r := projectionGet(t, s, Run{Repo: "o/r", Issue: 1})
	require.NoError(t, s.PMRecordEffectProcess(id, 701, 701, time.Now().Add(time.Minute)))
	require.NoError(t, s.PMCompleteEffectProcess(id))
	blocked, err := s.PMBlock(id, "PR state could not be read", "effect_pr_created_identity_unverified", true, nil)
	require.NoError(t, err)
	require.True(t, blocked)

	err = s.CommandCancel(r.RunID, "operator", "stop", func(*PMRun, string) (*int, error) {
		return nil, errors.New("work PR #23 is open")
	})
	require.ErrorContains(t, err, "work PR #23 is open")
	require.Equal(t, "blocked", projectionGet(t, s, r).Status)

	require.NoError(t, s.CommandCancel(r.RunID, "operator", "stop", func(*PMRun, string) (*int, error) {
		return nil, nil
	}))
	require.Equal(t, "cancelled", projectionGet(t, s, r).Status)
}

func TestCancelUsesAssignedPathBeforePlanning(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	r := projectionSeed(t, s, 1, "claimed", nil)
	claim, err := s.ResolveRun(ctx, r.RunID, "", 0)
	require.NoError(t, err)
	const assigned = "/configured/work/.worktrees/1"
	require.NoError(t, s.RecordRunWorktree(ctx, claim, assigned))
	_, err = s.CommandMarkBlocked(r.RunID, "stop before checkout creation")
	require.NoError(t, err)
	require.Error(t, s.RecordRunWorktree(ctx, claim, "/unrelated/.worktrees/1"))

	require.NoError(t, s.CommandCancel(r.RunID, "operator", "stop", func(_ *PMRun, recorded string) (*int, error) {
		require.Equal(t, assigned, recorded)
		return nil, nil
	}))
}

func TestCancelRetainsWorktreeBindingAcrossSameMachineReclaim(t *testing.T) {
	const assigned = "/configured/work/.worktrees/1"
	for _, scenario := range []string{"assignment", "historical planning", "different machine"} {
		t.Run(scenario, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := t.Context()
			claim, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
			require.NoError(t, err)
			if scenario == "historical planning" {
				require.NoError(t, s.EnqueuePlanning(ctx, claim, map[string]any{"worktree": assigned}))
			} else {
				require.NoError(t, s.RecordRunWorktree(ctx, claim, assigned))
			}
			_, err = s.CommandMarkBlocked(claim.ID, "stopped")
			require.NoError(t, err)
			_, err = s.CommandResume(claim.ID, false, "operator", "retry")
			require.NoError(t, err)
			ready, err := s.ResolveRun(ctx, claim.ID, "", 0)
			require.NoError(t, err)
			wantPath := assigned
			if scenario == "different machine" {
				s.Identity.Machine = "different-machine"
				wantPath = ""
			}
			reclaimed, err := s.ClaimReady(ctx, ready, time.Now())
			require.NoError(t, err)
			require.NotEqual(t, claim.Generation(), reclaimed.Generation())
			require.Equal(t, s.Identity.Machine, reclaimed.Machine)
			_, err = s.CommandMarkBlocked(claim.ID, "stopped before worktree preparation")
			require.NoError(t, err)
			require.NoError(t, s.CommandCancel(claim.ID, "operator", "stop", func(_ *PMRun, recorded string) (*int, error) {
				require.Equal(t, wantPath, recorded)
				return nil, nil
			}))
		})
	}
}

func TestCancelProjectionHoldsOnlyUnchangedRuns(t *testing.T) {
	for _, siblingStatus := range []string{"done", "pr_watching"} {
		t.Run(siblingStatus, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := t.Context()
			cancelled := projectionSeed(t, s, 1, "claimed", nil)
			_, err := s.CommandMarkBlocked(cancelled.RunID, "stop")
			require.NoError(t, err)
			sibling := projectionSeed(t, s, 2, "claimed", nil)
			launcherExec(t, s, `UPDATE agent_runs SET github_issue_number=1,parent_branch='release',pr_number=7,status=$2 WHERE run_id=$1`, sibling.RunID, siblingStatus)
			listed, err := s.List(ctx, []string{"o/r"}, nil, 10)
			require.NoError(t, err)
			require.Len(t, listed, 2)

			require.NoError(t, s.CommandCancel(cancelled.RunID, "operator", "stop", func(*PMRun, string) (*int, error) {
				return nil, nil
			}))
			listed, err = s.List(ctx, []string{"o/r"}, nil, 10)
			require.NoError(t, err)
			require.Empty(t, listed, "periodic projection must not edit labels or close the issue due to cancellation")
			current, err := s.ProjectionRuns(ctx, cancelled)
			require.NoError(t, err)
			require.Len(t, current, 2)
			for _, run := range current {
				require.Contains(t, []string{ProjectionHeld, ProjectionCancelled}, run.ProjectionMode, "already selected candidates must be fenced too")
			}
			if siblingStatus == "done" {
				return
			}

			require.NoError(t, s.CommandMergeMetadata(sibling.RunID, pyjson.O(ProjectionKey,
				pyjson.O("attention", pyjson.O("attention:ci-failed", true)))))
			listed, err = s.List(ctx, []string{"o/r"}, nil, 10)
			require.NoError(t, err)
			require.Len(t, listed, 1)
			require.Equal(t, sibling.RunID, listed[0].RunID)
			launcherExec(t, s, `UPDATE agent_runs SET status='done' WHERE run_id=$1`, sibling.RunID)
			listed, err = s.List(ctx, []string{"o/r"}, nil, 10)
			require.NoError(t, err)
			require.Len(t, listed, 1)
			require.Equal(t, "done", listed[0].Status)
		})
	}
}

func TestCancellationProjectionClockSkewAndPendingAttention(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprint(pending), func(t *testing.T) {
			s, _ := testStore(t)
			ctx := t.Context()
			cancelled := projectionSeed(t, s, 1, "claimed", nil)
			_, err := s.CommandMarkBlocked(cancelled.RunID, "stop")
			require.NoError(t, err)
			sibling := projectionSeed(t, s, 2, "claimed", nil)
			launcherExec(t, s, `UPDATE agent_runs SET github_issue_number=1,parent_branch='release',pr_number=7,status='pr_watching',
				metadata=metadata || '{"github_issue_label_projection":{"last_reconciled_at":"2099-01-01T00:00:00Z",
				"last_reconciled_status":"pr_watching","last_reconciled_generation":"d81cb84c-803b-4e70-835a-99702c108cac",
				"last_reconciled_attention":{"attention:ci-failed":false},"attention":{"attention:ci-failed":false}}}'
				WHERE run_id=$1`, sibling.RunID)
			if pending {
				launcherExec(t, s, `UPDATE agent_runs SET metadata=jsonb_set(metadata,
				    '{github_issue_label_projection,attention,attention:ci-failed}', 'true') WHERE run_id=$1`, sibling.RunID)
			}
			require.NoError(t, s.CommandCancel(cancelled.RunID, "operator", "stop", func(*PMRun, string) (*int, error) {
				return nil, nil
			}))
			siblings, err := s.ProjectionRuns(ctx, cancelled)
			require.NoError(t, err)
			for _, run := range siblings {
				if run.RunID != sibling.RunID {
					continue
				}
				mode := ProjectionHeld
				if pending {
					mode = ProjectionPendingAttention
				}
				require.Equal(t, mode, run.ProjectionMode)
			}
			listed, err := s.List(ctx, []string{"o/r"}, nil, 10)
			require.NoError(t, err)
			if pending {
				require.Len(t, listed, 1)
				require.Equal(t, sibling.RunID, listed[0].RunID)
				require.Equal(t, ProjectionPendingAttention, listed[0].ProjectionMode)
				// A second observation arrives during the GitHub write. Its
				// attention must remain due after the first receipt.
				launcherExec(t, s, `UPDATE agent_runs SET metadata=jsonb_set(metadata,
				    '{github_issue_label_projection,attention,attention:review}', 'true') WHERE run_id=$1`, sibling.RunID)
				require.ErrorIs(t, s.Reconciled(ctx, listed[0]), pgx.ErrNoRows)
				listed, err = s.List(ctx, []string{"o/r"}, nil, 10)
				require.NoError(t, err)
				require.Len(t, listed, 1)
				require.Equal(t, sibling.RunID, listed[0].RunID)
				require.NoError(t, s.Reconciled(ctx, listed[0]))
			}
			listed, err = s.List(ctx, []string{"o/r"}, nil, 10)
			require.NoError(t, err)
			require.Empty(t, listed, "a periodic pass cannot turn cancellation into a label write")
		})
	}
}
