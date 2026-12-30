package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func blockExternalCancelFixture(t *testing.T, s *Store, pr *int) string {
	t.Helper()
	id := testRunID(t, s, "o/r", 1)
	launcherExec(t, s, `UPDATE agent_runs SET status='blocked',block_reason='inspect',
		locked_by='worker',lease_until=now()+interval '1 hour',pr_number=$1,
		source_repository='source/upstream',approved_task='{"title":"Approved","body":"Task"}'`, pr)
	return id
}

func TestCommandCancel(t *testing.T) {
	for _, pr := range []*int{nil, new(7)} {
		t.Run(fmt.Sprint("recorded-PR=", pr != nil), func(t *testing.T) {
			s, url := testStore(t)
			seedCommandRun(t, s, 1)
			id := blockExternalCancelFixture(t, s, pr)
			launcherExec(t, s, `UPDATE agent_runs SET herdr_workspace_id='old-ws'`)
			before, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			other, err := pgx.Connect(t.Context(), url)
			require.NoError(t, err)
			defer other.Close(t.Context())
			calls := 0
			checkPR := func(repo string, number int) error {
				calls++
				require.Equal(t, "o/r", repo)
				require.Equal(t, 7, number)
				var pgErr *pgconn.PgError
				_, err := other.Exec(t.Context(), `SELECT run_id FROM agent_runs WHERE run_id=$1 FOR UPDATE NOWAIT`, id)
				require.ErrorAs(t, err, &pgErr)
				require.Equal(t, "55P03", pgErr.Code, "the PR read must hold the run lock")
				return nil
			}
			reason := "Inspected owner's request 界"
			require.NoError(t, s.CommandCancel(id, "owner", reason, checkPR))
			after, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			require.Equal(t, "cancelled", after.Get("status"))
			for _, key := range []string{"block_reason", "locked_by", "lease_until"} {
				require.Nil(t, after.Get(key), key)
			}
			for _, key := range []string{"metadata", "branch_name", "worktree_basename", "herdr_workspace_id", "pr_number"} {
				require.True(t, pyjson.Equal(before.Get(key), after.Get(key)), key)
			}
			events, err := reviewAll(s.conn, `SELECT actor,generation::text,payload FROM run_events WHERE agent_run_id=$1 AND kind=$2`, id, RunEventCancelled)
			require.NoError(t, err)
			require.Len(t, events, 1)
			require.Equal(t, "owner", events[0].Get("actor"))
			require.Equal(t, reviewObject(before.Get("metadata")).Get("orchestration_generation"), events[0].Get("generation"))
			require.True(t, pyjson.Equal(pyjson.O("reason", reason), events[0].Get("payload")))
			err = s.CommandCancel(id, "other", "repeat", checkPR)
			require.ErrorIs(t, err, ErrCancelRefused)
			require.ErrorContains(t, err, "status cancelled; use mark-blocked first")
			assertCancelUnchanged(t, s, after, len(events))

			rows, err := s.ListFinishedWorkspaceRuns()
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, id, rows[0].RunID)
			_, err = s.CommandResume(id, false, "owner", "work can continue")
			if pr != nil {
				require.Equal(t, 1, calls)
				require.ErrorContains(t, err, "cancelled run already has a PR")
				assertCancelUnchanged(t, s, after, len(events))
				return
			}
			require.Zero(t, calls)
			require.ErrorContains(t, err, "confirmed closed/absent")
			_, err = s.RecordWorkspaceClose(rows[0], WorkspaceClose{State: "closed", WorkspaceID: "old-ws"})
			require.NoError(t, err)
			resumed, err := s.CommandResume(id, false, "owner", "work can continue")
			require.NoError(t, err)
			require.Equal(t, "ready", resumed.Status)
		})
	}
}

func assertCancelUnchanged(t *testing.T, s *Store, before *pyjson.Object, events int) {
	t.Helper()
	after, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	require.True(t, pyjson.Equal(before, after), "run row changed")
	var count int
	require.NoError(t, s.conn.QueryRow(t.Context(), `SELECT count(*) FROM run_events`).Scan(&count))
	require.Equal(t, events, count)
}

func TestCommandCancelRefusalsAndRollback(t *testing.T) {
	for _, tc := range []struct {
		name, setup, diagnostic string
		refused                 bool
		prError                 error
	}{
		{name: "task issue", setup: `UPDATE agent_runs SET source_repository='',approved_task=NULL`, diagnostic: "close its issue instead", refused: true},
		{name: "not blocked", setup: `UPDATE agent_runs SET status='pr_watching'`, diagnostic: "status pr_watching; use mark-blocked first", refused: true},
		{name: "open PR", diagnostic: "PR o/r#7 is open", refused: true, prError: fmt.Errorf("%w: PR o/r#7 is open", ErrCancelRefused)},
		{name: "unreadable PR", diagnostic: "PR read failed", prError: errors.New("PR read failed")},
		{name: "event failure", setup: `ALTER TABLE run_events ADD CONSTRAINT refuse_cancel_event CHECK (kind <> 'run_cancelled')`, diagnostic: "refuse_cancel_event"},
		{name: "unknown ID", diagnostic: "agent run must already be claimed"},
		{name: "blank reason", diagnostic: "cancel requires an actor and reason"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testStore(t)
			seedCommandRun(t, s, 1)
			id := blockExternalCancelFixture(t, s, new(7))
			if tc.setup != "" {
				launcherExec(t, s, tc.setup)
			}
			before, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			reason := "inspected"
			switch tc.name {
			case "unknown ID":
				id = "00000000-0000-4000-8000-000000000001"
			case "blank reason":
				reason = "\u3000"
			}
			calls := 0
			err = s.CommandCancel(id, "owner", reason, func(string, int) error {
				calls++
				return tc.prError
			})
			require.ErrorContains(t, err, tc.diagnostic)
			require.Equal(t, tc.refused, errors.Is(err, ErrCancelRefused))
			require.Equal(t, tc.prError != nil || tc.name == "event failure", calls == 1)
			assertCancelUnchanged(t, s, before, 0)
		})
	}
}

func TestCommandCancelPRWriterFence(t *testing.T) {
	for _, tc := range []struct{ state, effect, code string }{
		{"running", "pending", ""}, {"uncertain", "pending", ""},
		{"completed", "applying", ""}, {"completed", "uncertain", ""},
		{"completed", "applied", ResidualPreviewUnverified},
	} {
		t.Run(tc.state+"/"+tc.effect, func(t *testing.T) {
			s, _ := testStore(t)
			seedPRPreparation(t, s)
			id := blockExternalCancelFixture(t, s, nil)
			// Older generations can still have an uncertain writer.
			launcherExec(t, s, `UPDATE pm_step_executions SET
				run_generation=CASE WHEN $2='uncertain' THEN gen_random_uuid() ELSE run_generation END,
				state=$1,effect_state=$2,error_code=NULLIF($3,''),result='{}',result_sha256=repeat('a',64),completed_at=now()
				WHERE step_kind='pr_preparation'`, tc.state, tc.effect, tc.code)
			before, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			err = s.CommandCancel(id, "owner", "inspected", nil)
			if tc.effect == "applied" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrCancelRefused)
			require.ErrorContains(t, err, "PR preparation writer")
			assertCancelUnchanged(t, s, before, 0)
		})
	}
}

func TestCommandCancelConcurrent(t *testing.T) {
	s, url := testStore(t)
	seedCommandRun(t, s, 1)
	id := blockExternalCancelFixture(t, s, new(7))
	conn, err := pgx.Connect(t.Context(), url)
	require.NoError(t, err)
	defer conn.Close(t.Context())
	start := make(chan struct{})
	results := make(chan error, 2)
	checks := make(chan struct{}, 2)
	for _, db := range []*Store{s, {conn: conn}} {
		go func() {
			<-start
			results <- db.CommandCancel(id, "owner", "inspected", func(string, int) error {
				checks <- struct{}{}
				return nil
			})
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	require.ErrorIs(t, second, ErrCancelRefused)
	require.Len(t, checks, 1)
	var count int
	require.NoError(t, s.conn.QueryRow(t.Context(), `SELECT count(*) FROM run_events WHERE kind=$1`, RunEventCancelled).Scan(&count))
	require.Equal(t, 1, count)
}

// afterCancelRollback lets the PM worker finish after cancel releases its first run lock.
type afterCancelRollback struct {
	finish   func()
	rollback bool
}

func (trace *afterCancelRollback) TraceQueryStart(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	trace.rollback = query.SQL == "rollback"
	return ctx
}

func (trace *afterCancelRollback) TraceQueryEnd(_ context.Context, _ *pgx.Conn, query pgx.TraceQueryEndData) {
	if trace.rollback && query.Err == nil && trace.finish != nil {
		finish := trace.finish
		trace.finish = nil
		finish()
	}
}

func TestCommandCancelWhileTriageApplies(t *testing.T) {
	worker, url := testStore(t)
	seedCommandResult(t, worker, "blocked", "product")
	id := testRunID(t, worker, "o/r", 1)
	launcherExec(t, worker, `UPDATE pm_step_executions SET state='failed',effect_state='applied';
		UPDATE agent_runs SET source_repository='source/upstream',approved_task='{"title":"Approved","body":"Task"}'`)
	head := strings.Repeat("a", 40)
	input := pyjson.O("source_review_status", "blocked", "review_status", "blocked", "next_step", "blocked", "head_sha", head)
	_, err := worker.ApplyCurrentResult(id, selectionExecution, head, func(tx *ReviewTx, run *PMRun, _ *AppliedReviewResult) error {
		return tx.PMEnqueueReviewTriage(run, selectionExecution, fixtureProtocol(t, input))
	})
	require.NoError(t, err)
	run, err := worker.ReadPMRun(id)
	require.NoError(t, err)
	require.Equal(t, "blocked", run.Status)
	require.Nil(t, run.PRNumber)
	step, err := worker.PMClaim(selectionOwner)
	require.NoError(t, err)
	require.NotNil(t, step)
	require.Equal(t, "triage", step.Kind)
	const attention = "Owner decision"
	result := pyjson.O("action", "human_attention", "summary", "Review complete", "instructions", nil, "title", nil, "body", nil, "human_attention_reason", attention)
	_, err = worker.pmComplete(step.ID, selectionOwner, step.Generation, result)
	require.NoError(t, err)
	step, err = worker.PMBeginEffect(step.ID)
	require.NoError(t, err)
	require.NotNil(t, step)
	require.Equal(t, "applying", step.EffectState)
	var finishErr error
	trace := &afterCancelRollback{finish: func() { finishErr = worker.PMFinishHuman(step.ID, attention) }}
	config, err := pgx.ParseConfig(url)
	require.NoError(t, err)
	config.Tracer = trace
	conn, err := pgx.ConnectConfig(t.Context(), config)
	require.NoError(t, err)
	defer conn.Close(t.Context())
	owner := &Store{conn: conn}
	require.NoError(t, owner.CommandCancel(id, "owner", "cancel after review", nil))
	require.Nil(t, trace.finish, "triage must settle after the first cancellation attempt releases the row")
	require.NoError(t, finishErr)
	finished, err := worker.EngineerStep(step.ID)
	require.NoError(t, err)
	require.Equal(t, "applied", finished.EffectState)
	after, err := worker.reviewRun("o/r", 1)
	require.NoError(t, err)
	require.Equal(t, "cancelled", after.Get("status"))
	for _, key := range []string{"block_reason", "locked_by", "lease_until"} {
		require.Nil(t, after.Get(key), key)
	}
	events, err := reviewAll(worker.conn, `SELECT actor,generation::text,payload FROM run_events WHERE agent_run_id=$1 AND kind=$2`, id, RunEventCancelled)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, "owner", events[0].Get("actor"))
	require.Equal(t, step.Generation, events[0].Get("generation"))
	require.True(t, pyjson.Equal(pyjson.O("reason", "cancel after review"), events[0].Get("payload")))
}
