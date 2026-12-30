package store

import (
	"context"
	"fmt"
	"github.com/uuta/sushisoup/internal/herdr"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func TestCommandResume(t *testing.T) {
	s, _ := testStore(t)
	for i, status := range append(append([]string{"ready", "blocked", "done", "cancelled"}, commandActive...), "blocked") {
		for _, reset := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d-%s-reset-%t", i, status, reset), func(t *testing.T) {
				issue := 2*i + 1
				if reset {
					issue++
				}
				seedCommandRun(t, s, issue)
				launcherExec(t, s, `UPDATE agent_runs SET status=$1,block_reason=CASE WHEN $1='blocked' THEN 'repair budget exhausted' END,
					locked_by='old-owner',lease_until=now()+interval '1 hour',pr_review_fix_rounds=3,
					local_review_fix_rounds_used=2,metadata=metadata||'{"resume_history":[{"actor":"earlier"}],"unknown":{"nested":{"value":[null,42,"kept"],"precision":0.12345678901234567890123456789}},"unknown_null":null}'
					WHERE github_issue_number=$2`, status, issue)
				// Cover both pre-PR and PR recovery without rewriting the PR coordinate.
				if status == "cancelled" || (status == "blocked" && i%2 == 1) {
					launcherExec(t, s, `UPDATE agent_runs SET pr_number=NULL WHERE github_issue_number=$1`, issue)
				}
				before, err := s.reviewRun("o/r", issue)
				require.NoError(t, err)
				result, err := s.CommandResume("o/r", issue, reset, "operator", "Approved after inspection 界")
				after, readErr := s.reviewRun("o/r", issue)
				require.NoError(t, readErr)
				if status != "blocked" && status != "cancelled" {
					require.ErrorContains(t, err, "changed 0 rows; nothing committed")
					require.True(t, pyjson.Equal(before, after))
					return
				}
				require.NoError(t, err)
				event := resumeAudit(t, result)
				require.Equal(t, "ready", after.Get("status"))
				require.Nil(t, after.Get("block_reason"))
				require.Nil(t, after.Get("locked_by"))
				require.Nil(t, after.Get("lease_until"))
				wantRounds := 3
				if reset {
					wantRounds = 0
				}
				require.True(t, pyjson.Equal(wantRounds, after.Get("pr_review_fix_rounds")))
				for _, key := range []string{"pr_number", "branch_name", "runner_id", "machine_id", "orchestration_mode", "orchestration_generation", "local_review_fix_rounds_used", "local_review_budget_cycle"} {
					require.True(t, pyjson.Equal(before.Get(key), after.Get(key)), key)
				}
				metadata := reviewObject(after.Get("metadata"))
				require.Equal(t, "preserve", metadata.Get("unmanaged"))
				beforeMetadata := reviewObject(before.Get("metadata"))
				for _, key := range []string{"unknown", "unknown_null"} {
					actual, ok := metadata.Lookup(key)
					require.True(t, ok, key)
					require.True(t, pyjson.Equal(beforeMetadata.Get(key), actual), key)
				}
				var precision string
				require.NoError(t, s.conn.QueryRow(t.Context(), `SELECT metadata#>>'{unknown,nested,precision}' FROM agent_runs WHERE github_issue_number=$1`, issue).Scan(&precision))
				require.Equal(t, "0.12345678901234567890123456789", precision)
				history := metadata.Get("resume_history").([]any)
				require.Len(t, history, 2)
				require.True(t, pyjson.Equal(pyjson.O("actor", "earlier"), history[0]))
				for _, field := range reviewObject(history[1]).Fields {
					require.True(t, pyjson.Equal(field.Value, event.Get(field.Key)))
				}
				require.Equal(t, "operator", event.Get("actor"))
				require.Equal(t, "Approved after inspection 界", event.Get("reason"))
				require.Equal(t, reset, event.Get("reset_fix_rounds"))
				require.Equal(t, before.Get("block_reason"), event.Get("previous_block_reason"))
				require.Equal(t, status, event.Get("previous_status"))
				require.True(t, pyjson.Equal(3, event.Get("previous_pr_review_fix_rounds")))
				_, err = time.Parse(time.RFC3339Nano, event.Get("resumed_at").(string))
				require.NoError(t, err)
				_, err = s.CommandResume("o/r", issue, true, "other", "repeat")
				require.Error(t, err)
				unchanged, err := s.reviewRun("o/r", issue)
				require.NoError(t, err)
				require.True(t, pyjson.Equal(after, unchanged))
			})
		}
	}
	_, err := s.CommandResume("o/r", 999, true, "operator", "missing")
	require.ErrorContains(t, err, "changed 0 rows")
}

func TestCommandResumeAuditFailureRollsBack(t *testing.T) {
	s, _ := testStore(t)
	seedCommandRun(t, s, 1)
	launcherExec(t, s, `UPDATE agent_runs SET status='blocked',block_reason='old',pr_review_fix_rounds=3`)
	launcherExec(t, s, `ALTER TABLE agent_runs ADD CONSTRAINT reject_resume_audit CHECK (NOT metadata ? 'resume_history')`)
	before, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	_, err = s.CommandResume("o/r", 1, true, "operator", "inspect")
	require.Error(t, err)
	after, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	require.True(t, pyjson.Equal(before, after))
}

func TestCommandResumeConcurrent(t *testing.T) {
	s, raw := testStore(t)
	seedCommandRun(t, s, 1)
	launcherExec(t, s, `UPDATE agent_runs SET status='blocked',block_reason='old',pr_review_fix_rounds=3`)
	conn, err := pgx.Connect(context.Background(), raw)
	require.NoError(t, err)
	defer conn.Close(context.Background())
	other := &Store{conn: conn}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, db := range []*Store{s, other} {
		go func(db *Store) {
			<-start
			_, err := db.CommandResume("o/r", 1, true, "operator", "inspect")
			results <- err
		}(db)
	}
	close(start)
	first, second := <-results, <-results
	require.NotEqual(t, first == nil, second == nil, "exactly one caller must succeed")
	after, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	require.Len(t, reviewObject(after.Get("metadata")).Get("resume_history"), 1)
	require.Equal(t, "ready", after.Get("status"))
}

func TestCancelledResumeArchivesTerminal(t *testing.T) {
	for _, status := range []string{"blocked", "cancelled"} {
		for _, closeState := range []string{"closed", "absent", "mismatch", ""} {
			t.Run(status+"/"+closeState, func(t *testing.T) {
				s, _ := testStore(t)
				seedCommandRun(t, s, 1)
				launcherExec(t, s, `UPDATE agent_runs SET status=$1,pr_number=CASE WHEN $1='blocked' THEN 7 END,block_reason=CASE WHEN $1='blocked' THEN 'inspection' END,herdr_session='test-session',herdr_workspace_id='old-ws',herdr_pane_id='old-pane',herdr_agent_name='eng-old',herdr_terminal_id='old-term',metadata=metadata || jsonb_build_object('cancel_reason','issue closed while blocked','herdr_workspace_close',jsonb_build_object('state',$2::text),'engineer_delivery',jsonb_build_object('state','delivered'),'engineer_assignment',jsonb_build_object('step_id','old-step'))`, status, closeState)
				before, err := s.reviewRun("o/r", 1)
				require.NoError(t, err)
				result, err := s.CommandResume("o/r", 1, false, "owner", "investigated")
				after, readErr := s.reviewRun("o/r", 1)
				require.NoError(t, readErr)
				if status == "cancelled" && closeState != "closed" && closeState != "absent" {
					require.ErrorContains(t, err, "confirmed closed/absent")
					require.True(t, pyjson.Equal(before, after))
					return
				}
				require.NoError(t, err)
				event := resumeAudit(t, result)
				for _, key := range []string{"session", "workspace_id", "pane_id", "agent_name", "terminal_id"} {
					if status == "cancelled" {
						require.Nil(t, after.Get("herdr_"+key))
						require.Equal(t, before.Get("herdr_"+key), reviewObject(event.Get("previous_terminal")).Get(key))
					} else {
						require.Equal(t, before.Get("herdr_"+key), after.Get("herdr_"+key))
					}
				}
				for _, key := range []string{"herdr_workspace_close", "engineer_delivery", "engineer_assignment"} {
					if status == "cancelled" {
						require.Nil(t, reviewObject(after.Get("metadata")).Get(key))
						require.True(t, pyjson.Equal(reviewObject(before.Get("metadata")).Get(key), reviewObject(event.Get("previous_terminal")).Get(key)))
					} else {
						require.True(t, pyjson.Equal(reviewObject(before.Get("metadata")).Get(key), reviewObject(after.Get("metadata")).Get(key)))
					}
				}
				require.Equal(t, "issue closed while blocked", event.Get("previous_cancel_reason"))
				events, err := reviewAll(s.conn, `SELECT actor,payload FROM run_events WHERE kind='run_resumed'`)
				require.NoError(t, err)
				require.Len(t, events, 1)
				require.Equal(t, "owner", events[0].Get("actor"))
				require.True(t, pyjson.Equal(event, events[0].Get("payload")))
			})
		}
	}
}

func TestCancelledResumeLifecycle(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	original, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
	require.NoError(t, err)
	launcherExec(t, s, "UPDATE agent_runs SET "+transitionAssignment("status", "'engineering'")+`,herdr_session='test-session',herdr_workspace_id='old-ws',herdr_pane_id='old-pane',herdr_agent_name='eng-old',herdr_terminal_id='old-term'`)
	launcherExec(t, s, "UPDATE agent_runs SET "+transitionAssignment("status", "'cancelled'")+`,metadata=metadata || '{"cancel_reason":"test cancellation","herdr_workspace_close":{"state":"closed"},"engineer_assignment":{"step_id":"old"}}'`)
	_, err = s.CommandResume("o/r", 1, false, "owner", "inspection complete")
	require.NoError(t, err)
	claimed, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
	require.NoError(t, err)
	require.Equal(t, original.ID, claimed.ID)
	require.NotEqual(t, original.Generation(), claimed.Generation())
	require.NoError(t, s.EnqueuePlanning(ctx, claimed, map[string]any{"issue": 1}))
	// Complete planning's durable effect with a fresh Engineer terminal identity.
	launcherExec(t, s, `UPDATE pm_step_executions SET state='completed',effect_state='applying',result='{"action":"handoff_engineer"}',result_sha256=repeat('a',64),completed_at=now(),effect_started_at=now(),input='{"base_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}'`)
	step, err := reviewOne(s.conn, `SELECT step_execution_id::text FROM pm_step_executions WHERE run_generation=$1`, claimed.Generation())
	require.NoError(t, err)
	run, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	identity := pyjson.O("session", "test-session", "workspace_id", "new-ws", "pane_id", "new-pane", "agent_name", "eng-new", "terminal_id", "new-term")
	id := pyjson.Str(step.Get("step_execution_id"))
	_, err = s.PMRecordTerminal(fixturePMRow[PMRun](t, run), id, fixturePMRow[herdr.SessionIdentity](t, identity), fixtureTerminalReceipt(t, pyjson.O("step_id", id, "state", "delivered")))
	require.NoError(t, err)
	applied, err := s.PMFinishEngineer(id, claimed.Generation(), "")
	require.NoError(t, err)
	require.True(t, applied)
	run, err = s.reviewRun("o/r", 1)
	require.NoError(t, err)
	require.Equal(t, "engineering", run.Get("status"))
	require.Equal(t, "new-ws", run.Get("herdr_workspace_id"))
	launcherExec(t, s, `UPDATE agent_runs SET pr_number=7`)
	for _, next := range []string{"reviewing", "pr_open", "pr_watching", "ready_to_merge", "done"} {
		launcherExec(t, s, "UPDATE agent_runs SET "+transitionAssignment("status", "$1"), next)
	}
	requireListedHistory(t, s, 0, " -> claimed", "claimed -> engineering", "engineering -> cancelled", "cancelled -> ready", "ready -> claimed", "claimed -> engineering", "engineering -> reviewing", "reviewing -> pr_open", "pr_open -> pr_watching", "pr_watching -> ready_to_merge", "ready_to_merge -> done")
	require.NoError(t, s.RegisterRunTransitionAlerts(ctx, []string{"o/r"}))
	pending, err := s.PendingMonitor(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestAlternateBaseWorktreeConflictSurvivesResume(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	payload := launcherClaim(t, s, 1)
	payload.Parent = "release"
	run, err := s.AcquireClaim(ctx, payload)
	require.NoError(t, err)
	require.NoError(t, s.CancelClaim(ctx, run, AlternateBaseWorktreeConflict))
	for range 2 {
		resumed, err := s.CommandResume("o/r", 1, false, "owner", "inspect competing worktree")
		require.NoError(t, err)
		require.Equal(t, "ready", resumed.Status)
		next, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
		require.NoError(t, err)
		require.Equal(t, run.ID, next.ID)
		require.NotEqual(t, run.Generation(), next.Generation())
		require.Equal(t, "release", next.Parent)
		require.Equal(t, AlternateBaseWorktreeConflict, next.Metadata["cancel_reason"])
		run = next
		require.NoError(t, s.CancelClaim(ctx, run, AlternateBaseWorktreeConflict))
	}
	_, err = s.CommandResume("o/r", 1, false, "owner", "competing worktree relocated")
	require.NoError(t, err)
	run, err = s.AcquireClaim(ctx, launcherClaim(t, s, 1))
	require.NoError(t, err)
	require.NoError(t, s.EnqueuePlanning(ctx, run, map[string]any{"issue": 1}))
	current, err := s.GetLauncherRun(ctx, "o/r", 1)
	require.NoError(t, err)
	require.NotContains(t, current.Metadata, "cancel_reason")
}

func TestCommandResumeEventFailureRollsBack(t *testing.T) {
	s, _ := testStore(t)
	seedCommandRun(t, s, 1)
	launcherExec(t, s, `UPDATE agent_runs SET status='cancelled',pr_number=NULL,herdr_workspace_id='old-ws',metadata=metadata || '{"herdr_workspace_close":{"state":"closed"},"cancel_reason":"closed issue"}'`)
	launcherExec(t, s, `ALTER TABLE run_events ADD CONSTRAINT refuse_resume_event CHECK (kind <> 'run_resumed')`)
	before, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	_, err = s.CommandResume("o/r", 1, false, "owner", "investigated")
	require.Error(t, err)
	after, err := s.reviewRun("o/r", 1)
	require.NoError(t, err)
	require.True(t, pyjson.Equal(before, after))
}

func TestCancelledResumeWithPRRejected(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(fmt.Sprint(reset), func(t *testing.T) {
			s, _ := testStore(t)
			seedCommandRun(t, s, 1)
			launcherExec(t, s, `UPDATE agent_runs SET status='cancelled',pr_review_fix_rounds=3,herdr_workspace_id='old-ws',metadata=metadata || '{"herdr_workspace_close":{"state":"closed"},"cancel_reason":"closed issue"}'`)
			before, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			historyStart := transitionHistoryStart(t, s)
			_, err = s.CommandResume("o/r", 1, reset, "owner", "investigated")
			require.ErrorContains(t, err, "create a new Issue")
			after, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			require.True(t, pyjson.Equal(before, after))
			requireListedHistory(t, s, historyStart)
			events, err := reviewAll(s.conn, `SELECT * FROM run_events WHERE kind='run_resumed'`)
			require.NoError(t, err)
			require.Empty(t, events)
		})
	}
}

func resumeAudit(t *testing.T, result *ResumeResult) *pyjson.Object {
	t.Helper()
	event, err := pyjson.Decode(result.Audit)
	require.NoError(t, err)
	return reviewObject(event)
}

func TestCommandResumeRejectsLegacy(t *testing.T) {
	for _, status := range []string{"blocked", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			s, _ := testStore(t)
			launcherExec(t, s, `INSERT INTO agent_runs
				(repository_full_name,github_issue_number,parent_branch,branch_name,status,runner_id,machine_id,
				 worktree_basename,tmux_window,pr_review_fix_rounds,local_review_fix_rounds_used,block_reason,metadata)
				VALUES ('o/r',1,'main','feat/1',$1,'runner','machine','1','audit',3,2,'legacy stop',
				 '{"orchestration_mode":"legacy_pm","orchestration_generation":"d81cb84c-803b-4e70-835a-99702c108cac","resume_history":[{"actor":"previous"}],"unknown":{"nested":true}}')`, status)
			before, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			eventsBefore := engineerCount(t, s, "run_events")
			result, err := s.CommandResume("o/r", 1, true, "operator", "inspect")
			require.ErrorContains(t, err, "legacy PM runs are read-only")
			require.Nil(t, result)
			after, err := s.reviewRun("o/r", 1)
			require.NoError(t, err)
			require.True(t, pyjson.Equal(before, after))
			require.Equal(t, eventsBefore, engineerCount(t, s, "run_events"))
		})
	}
}
