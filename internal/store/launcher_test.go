package store

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestCanonicalBytes(t *testing.T) {
	input := map[string]any{"z": 1, "body": "<>&日本語\u2028\u2029\"\\\t\b\f\u0001 literal \\u2028"}
	want := []byte("{\"body\":\"<>&日本語\u2028\u2029\\\"\\\\\\t\\b\\f\\u0001 literal \\\\u2028\",\"z\":1}")
	got, e := CanonicalBytes(input)
	if e != nil || !bytes.Equal(got, want) {
		t.Fatalf("got %q,%v want %q", got, e, want)
	}
	for _, body := range []string{"\\\u2028", "\\\\u2028", "\u2028\\u2029\u2029"} {
		got, e := CanonicalBytes(map[string]any{"body": body})
		if e != nil {
			t.Fatal(e)
		}
		if bytes.Contains(got, []byte("\n")) {
			t.Fatal("encoder newline retained")
		}
	}
}

func TestCanonicalNumbersRetainPythonTypes(t *testing.T) {
	raw, err := CanonicalBytes(map[string]any{"float": json.Number("1.0"), "integer": json.Number("123456789012345678901234567890")})
	if err != nil || string(raw) != `{"float":1.0,"integer":123456789012345678901234567890}` {
		t.Fatalf("%s: %v", raw, err)
	}
}
func TestPythonTimestampAndClaim(t *testing.T) {
	for _, tt := range []struct {
		nsec int
		want string
	}{{0, "2026-01-02T12:00:00+00:00"}, {123456789, "2026-01-02T12:00:00.123456+00:00"}, {999, "2026-01-02T12:00:00+00:00"}} {
		at := time.Date(2026, 1, 2, 12, 0, 0, tt.nsec, time.UTC)
		if got := PythonTimestamp(at); got != tt.want {
			t.Errorf("%q want %q", got, tt.want)
		}
	}
	at := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	r, e := NewClaim("o/r", 1, "main", "r", Identity{"test-runner", "test-machine"}, at)
	if e != nil {
		t.Fatal(e)
	}
	if r.Lease.Sub(at) != 900*time.Second || *r.LockedBy != "test-runner@test-machine" || r.Window != "r-1" {
		t.Fatalf("%+v", r)
	}
	if _, e := NewClaim("o/r", 1, "main", "r", Identity{"bad runner", "test-machine"}, at); e == nil {
		t.Fatal("whitespace identity accepted")
	}
}

func launcherClaim(t *testing.T, s *Store, n int) LauncherRun {
	t.Helper()
	r, err := NewClaim("o/r", n, "main", "r", s.Identity, time.Now())
	require.NoError(t, err)
	return r
}
func launcherExec(t *testing.T, s *Store, sql string, args ...any) {
	t.Helper()
	_, err := s.conn.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}
func reclaimLauncher(t *testing.T, s *Store, issue int) (LauncherRun, error) {
	t.Helper()
	ctx := context.Background()
	observed, err := s.GetLauncherRun(ctx, "o/r", issue)
	require.NoError(t, err)
	return s.ClaimReady(ctx, observed, "", s.Identity, time.Now())
}

func TestLauncherClaims(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"launcher-first-claim", "launcher-ready-other-owner", "launcher-missing-backend", "launcher-legacy-normal", "launcher-reclaim-pr", "launcher-claim-race"} {
		t.Run(name, func(t *testing.T) {
			s, raw := testStore(t)
			if name == "launcher-legacy-normal" {
				launcherExec(t, s, `INSERT INTO agent_runs(repository_full_name,github_issue_number,parent_branch,branch_name,status,runner_id,machine_id,worktree_basename,tmux_window,metadata) VALUES('o/r',1,'main','feat/1','ready',$1,$2,'1','r-1','{"review_backend":"noninteractive","orchestration_mode":"legacy_pm","orchestration_generation":"d81cb84c-803b-4e70-835a-99702c108cac"}')`, s.Identity.Runner, s.Identity.Machine)
				_, e := reclaimLauncher(t, s, 1)
				require.Error(t, e)
				return
			}
			r, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
			require.NoError(t, err)
			require.Equal(t, "finite_steps", r.Mode())
			require.Equal(t, "noninteractive", r.Metadata["review_backend"])
			require.NotEmpty(t, r.ID)
			require.NotEmpty(t, r.Generation())
			require.Equal(t, "feat/1", r.Branch)
			require.Equal(t, "herdr", r.Metadata["engineer_terminal_backend"])
			if name == "launcher-first-claim" {
				return
			}
			launcherExec(t, s, `UPDATE agent_runs SET status='ready',runner_id='another',machine_id='another',metadata=metadata||'{"keep":true}'`)
			switch name {
			case "launcher-missing-backend":
				launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata-'review_backend'`)
			case "launcher-reclaim-pr":
				launcherExec(t, s, `UPDATE agent_runs SET pr_number=23,parent_branch='release',branch_name='kept/pr-branch'`)
			}
			if name == "launcher-claim-race" {
				other, e := OpenWithLookup(ctx, func(k string) string {
					return map[string]string{"SUSHISOUP_DATABASE_URL": raw, "SUSHISOUP_RUNNER_ID": s.Identity.Runner, "SUSHISOUP_MACHINE_ID": s.Identity.Machine}[k]
				})
				require.NoError(t, e)
				defer other.Close()
				start := make(chan struct{})
				results := make(chan error, 2)
				var wg sync.WaitGroup
				for _, conn := range []*Store{s, other} {
					observed, err := conn.GetLauncherRun(ctx, "o/r", 1)
					require.NoError(t, err)
					wg.Add(1)
					go func(c *Store) {
						defer wg.Done()
						<-start
						_, e := c.ClaimReady(ctx, observed, "", c.Identity, time.Now())
						results <- e
					}(conn)
				}
				close(start)
				wg.Wait()
				close(results)
				wins := 0
				for e := range results {
					if e == nil {
						wins++
					}
				}
				require.Equal(t, 1, wins)
				return
			}
			got, e := reclaimLauncher(t, s, 1)
			if name == "launcher-missing-backend" || name == "launcher-legacy-normal" {
				require.Error(t, e)
				return
			}
			require.NoError(t, e)
			require.Equal(t, r.ID, got.ID)
			require.NotEqual(t, r.Generation(), got.Generation())
			require.Equal(t, true, got.Metadata["keep"])
			require.Equal(t, true, got.Metadata["reclaimed"])
			require.Equal(t, s.Identity.Runner, got.Runner)
			if name == "launcher-reclaim-pr" {
				require.Equal(t, "pr_open", got.Status)
				require.Equal(t, 23, *got.PR)
				require.Equal(t, "release", got.Parent)
				require.Equal(t, "kept/pr-branch", got.Branch)
			}
			require.NoError(t, s.CancelClaim(ctx, r, "stale-process"))
			current, e := s.GetLauncherRun(ctx, "o/r", 1)
			require.NoError(t, e)
			require.Equal(t, got, current)
			require.NoError(t, s.CancelClaim(ctx, got, "github_reverification_failed"))
			current, e = s.GetLauncherRun(ctx, "o/r", 1)
			require.NoError(t, e)
			require.Equal(t, "cancelled", current.Status)
			require.Nil(t, current.LockedBy)
			require.Nil(t, current.Lease)
			require.Equal(t, "github_reverification_failed", current.Metadata["cancel_reason"])
			_, e = s.AcquireClaim(ctx, launcherClaim(t, s, 1))
			require.Error(t, e)
		})
	}
}
func TestLauncherSelection(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	statuses := []string{"ready", "claimed", "pm_started", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge", "blocked", "done", "cancelled"}
	for i, status := range statuses {
		_, e := s.AcquireClaim(ctx, launcherClaim(t, s, i+1))
		require.NoError(t, e)
		launcherExec(t, s, `UPDATE agent_runs SET status=$1,block_reason=CASE WHEN $1='blocked' THEN 'test blocker' END,pr_number=CASE WHEN $1 IN ('pr_open','pr_watching','ready_to_merge') THEN 23 END,updated_at='2026-01-01'::timestamptz + $2 * interval '1 second' WHERE github_issue_number=$2`, status, i+1)
	}
	launcherExec(t, s, `UPDATE agent_runs SET repository_full_name='other/r',runner_id='other',machine_id='other' WHERE github_issue_number=4`)
	active, e := s.ListActive(ctx)
	require.NoError(t, e)
	var nums []int
	for _, r := range active {
		nums = append(nums, r.Issue)
	}
	require.Equal(t, []int{2, 3, 5, 6, 7, 8, 9, 4}, nums)
	rows, e := s.ListClaimCandidates(ctx, []string{"o/r"})
	require.NoError(t, e)
	nums = nil
	for _, r := range rows {
		nums = append(nums, r.Issue)
	}
	require.Equal(t, []int{1, 2, 3, 5, 6, 7, 8, 9, 10, 11, 12}, nums)
	rows, e = s.ListClaimCandidates(ctx, nil)
	require.NoError(t, e)
	require.Empty(t, rows)
	for _, repo := range []string{"invalid", "o/ r"} {
		_, e = s.ListClaimCandidates(ctx, []string{repo})
		require.Error(t, e)
	}
}
func TestLauncherPlanning(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"enqueue", "generation", "owner", "status", "launcher-old-process-running", "launcher-old-process-uncertain", "launcher-old-process-completed", "launcher-reclaim-fences-reuses-base"} {
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			r, e := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
			require.NoError(t, e)
			input := map[string]any{"repository": "o/r", "issue": 1, "issue_title": "Issue title", "issue_url": "https://example.invalid/issue", "worktree": "/tmp/worktree", "branch": "feat/1", "parent_branch": "main", "base_sha": strings.Repeat("a", 40), "required_outcome": "Supplement only what is not written in the Issue; do not rewrite Issue content. No supplement is needed when the Issue is complete. Otherwise provide supplements, or a specific human-attention reason for an unresolved product or permission question. Successful work must submit a typed candidate for the pinned assignment and must not choose or start a reviewer.", "issue_contract": "<>&日本語\u2028\u2029\"\\\t\b\f\u0001 literal \\u2028"}
			if strings.HasPrefix(name, "launcher-") {
				state := "queued"
				pid := any(nil)
				switch name {
				case "launcher-old-process-running":
					state = "running"
					pid = 12345
				case "launcher-old-process-uncertain":
					state = "uncertain"
					pid = 12345
				case "launcher-old-process-completed":
					state = "completed"
					pid = 12345
				}
				launcherExec(t, s, `INSERT INTO pm_step_executions(step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input_sha256,input,state,deadline_at,process_pid,process_group_id,result,result_sha256,completed_at) VALUES(gen_random_uuid(),$1,$2,'planning','old',repeat('0',64),'{}',$3,now()+interval '900 seconds',$4,$4,CASE WHEN $3='completed' THEN '{}'::jsonb END,CASE WHEN $3='completed' THEN repeat('0',64) END,CASE WHEN $3='completed' THEN now() END)`, r.ID, r.Generation(), state, pid)
				launcherExec(t, s, `UPDATE agent_runs SET status='ready'`)
				r, e = reclaimLauncher(t, s, 1)
				require.NoError(t, e)
				var got, code string
				var retainedPID *int
				require.NoError(t, s.conn.QueryRow(ctx, `SELECT state,COALESCE(error_code,''),process_pid FROM pm_step_executions`).Scan(&got, &code, &retainedPID))
				if pid != nil {
					require.NotNil(t, retainedPID)
					require.Equal(t, 12345, *retainedPID)
				} else {
					require.Nil(t, retainedPID)
				}
				if state == "running" || state == "queued" {
					require.Equal(t, "failed", got)
					require.Equal(t, "superseded_generation", code)
				} else {
					require.Equal(t, state, got)
				}
			}
			switch name {
			case "generation":
				r.Metadata["orchestration_generation"] = "00000000-0000-4000-8000-000000000000"
			case "owner":
				launcherExec(t, s, `UPDATE agent_runs SET runner_id='other'`)
			case "status":
				launcherExec(t, s, `UPDATE agent_runs SET status='engineering'`)
			}
			e = s.EnqueuePlanning(ctx, r, input)
			if name == "generation" || name == "owner" || name == "status" {
				require.Error(t, e)
				return
			}
			if name == "launcher-old-process-running" || name == "launcher-old-process-uncertain" {
				require.EqualError(t, e, "recorded_process_ownership_unproven")
				require.NoError(t, s.CancelClaim(ctx, r, "finite_planning_enqueue_failed"))
				return
			}
			require.NoError(t, e)
			require.NoError(t, s.EnqueuePlanning(ctx, r, input))
			var hash, key, state, engine, model, effort string
			var stored map[string]any
			var deadline time.Time
			require.NoError(t, s.conn.QueryRow(ctx, `SELECT input_sha256,dedupe_key,state,input,deadline_at,engine,model,effort FROM pm_step_executions WHERE run_generation=$1`, r.Generation()).Scan(&hash, &key, &state, &stored, &deadline, &engine, &model, &effort))
			// Literal replaces app.pm_steps.sha256 for this fixed planning input.
			require.Equal(t, "62343ca84036e11d81af724e83396aa4ea3e126697e5ce84eb4867538b48f2d1", hash)
			require.Equal(t, input["issue_contract"], stored["issue_contract"])
			require.Equal(t, []any{"claude", "claude-opus-5-5", "medium"}, stored["challenger_policy"])
			require.Equal(t, "claim:"+r.Generation(), key)
			require.Equal(t, "queued", state)
			require.Equal(t, "codex", engine)
			require.Equal(t, "gpt-6.1-sol", model)
			require.Equal(t, "low", effort)
			require.WithinDuration(t, time.Now().Add(900*time.Second), deadline, 5*time.Second)
			launcherExec(t, s, `UPDATE agent_runs SET status='engineering'`)
			require.NoError(t, s.EnqueuePlanning(ctx, r, input))
			input["issue_contract"] = "changed"
			require.EqualError(t, s.EnqueuePlanning(ctx, r, input), "PM step identity already has different input")
		})
	}
}

func TestRecordTmpIgnoreWarning(t *testing.T) {
	for _, name := range []string{"record", "stale-generation", "key-present"} {
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			run, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
			require.NoError(t, err)
			launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata||'{"keep":true}'`)
			if name == "key-present" {
				launcherExec(t, s, `UPDATE agent_runs SET metadata=metadata||'{"tmp_ignore_warning":null}'`)
			}
			before, err := s.GetLauncherRun(ctx, run.Repo, run.Issue)
			require.NoError(t, err)
			if name == "stale-generation" {
				run.Metadata["orchestration_generation"] = "00000000-0000-4000-8000-000000000000"
			}
			at := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
			recorded, err := s.RecordTmpIgnoreWarning(ctx, run, at)
			require.NoError(t, err)
			require.Equal(t, name == "record", recorded)
			after, err := s.GetLauncherRun(ctx, run.Repo, run.Issue)
			require.NoError(t, err)
			if name != "record" {
				require.Equal(t, before, after)
				return
			}
			require.Equal(t, true, after.Metadata["keep"])
			require.Equal(t, map[string]any{"at": PythonTimestamp(at)}, after.Metadata["tmp_ignore_warning"])
			recorded, err = s.RecordTmpIgnoreWarning(ctx, run, at.Add(time.Hour))
			require.NoError(t, err)
			require.False(t, recorded)
			require.NoError(t, s.CancelClaim(ctx, run, "test"))
			launcherExec(t, s, `UPDATE agent_runs SET status='ready'`)
			reclaimed, err := reclaimLauncher(t, s, 1)
			require.NoError(t, err)
			require.NotEqual(t, run.Generation(), reclaimed.Generation())
			require.Equal(t, after.Metadata["tmp_ignore_warning"], reclaimed.Metadata["tmp_ignore_warning"])
			recorded, err = s.RecordTmpIgnoreWarning(ctx, reclaimed, at.Add(time.Hour))
			require.NoError(t, err)
			require.False(t, recorded)
		})
	}
}

func TestReclaimKeepsFirstClaimBase(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	payload := launcherClaim(t, s, 1)
	payload.Parent = "release"
	first, err := s.AcquireClaim(ctx, payload)
	require.NoError(t, err)
	require.Equal(t, "release", first.Parent)
	require.NoError(t, s.CancelClaim(ctx, first, "finite_planning_enqueue_failed"))
	_, err = s.CommandResume("o/r", 1, false, "test-owner", "retry preparation")
	require.NoError(t, err)
	known, err := s.ListClaimCandidates(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, known, 1)
	require.Equal(t, "ready", known[0].Status)
	require.Equal(t, "release", known[0].Parent)
	reclaimed, err := reclaimLauncher(t, s, 1)
	require.NoError(t, err)
	require.Equal(t, "release", reclaimed.Parent)
	require.NotEqual(t, first.Generation(), reclaimed.Generation())
}

func TestLauncherCancelledNeedsExplicitResume(t *testing.T) {
	for _, reason := range []string{"github_reverification_failed", "issue_snapshot_read_failed", "issue_snapshot_write_failed", "workspace_preparation_failed", "starting_head_unavailable", "finite_planning_enqueue_failed", "issue closed while blocked", "unknown"} {
		t.Run(reason, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			original, err := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
			require.NoError(t, err)
			require.NoError(t, s.CancelClaim(ctx, original, reason))
			for _, event := range []string{"", "100", "101"} {
				payload := launcherClaim(t, s, 1)
				payload.ReadyEvent = event
				_, err = s.AcquireClaim(ctx, payload)
				require.Error(t, err, "labels cannot resume cancelled runs")
			}
			_, err = s.CommandResume("o/r", 1, false, "owner", "setup investigated")
			require.NoError(t, err)
			reclaimed, err := reclaimLauncher(t, s, 1)
			require.NoError(t, err)
			require.Equal(t, original.ID, reclaimed.ID)
			require.NotEqual(t, original.Generation(), reclaimed.Generation())
			require.Equal(t, "claimed", reclaimed.Status)
			require.NoError(t, s.EnqueuePlanning(ctx, reclaimed, map[string]any{"issue": 1}))
		})
	}
}

func TestEnqueueAndLabelClaimInsertRace(t *testing.T) {
	ctx := t.Context()
	s, raw := testStore(t)
	conn, err := pgx.Connect(ctx, raw)
	require.NoError(t, err)
	defer conn.Close(ctx)
	labelDB := &Store{conn: conn, Identity: s.Identity}
	control, err := pgx.Connect(ctx, raw)
	require.NoError(t, err)
	defer control.Close(ctx)
	commandPID, labelPID := s.conn.PgConn().PID(), conn.PgConn().PID()
	waitForBlock := func(t *testing.T, waiter, blocker uint32) {
		t.Helper()
		require.Eventually(t, func() bool {
			var blocked bool
			err := control.QueryRow(ctx, "SELECT $2::int = ANY(pg_blocking_pids($1::int))", waiter, blocker).Scan(&blocked)
			return err == nil && blocked
		}, 5*time.Second, 20*time.Millisecond, "database session %d never waited for %d", waiter, blocker)
	}

	for i, commandWins := range []bool{true, false} {
		t.Run(map[bool]string{true: "command first", false: "label first"}[commandWins], func(t *testing.T) {
			number := i + 1
			req, err := NewQueuedRun("o/r", number, "release", "r", s.Identity)
			require.NoError(t, err)
			label := launcherClaim(t, labelDB, number)
			label.ReadyEvent = "57"

			// Both attempts start from the same absence, then the inserts
			// reach PostgreSQL in the selected order.
			_, err = s.GetLauncherRun(ctx, req.Repo, number)
			require.ErrorIs(t, err, pgx.ErrNoRows)
			_, err = labelDB.GetLauncherRun(ctx, req.Repo, number)
			require.ErrorIs(t, err, pgx.ErrNoRows)
			type attempt struct {
				run LauncherRun
				err error
			}
			results := make(chan attempt, 1)
			loser := make(chan error, 1)
			var winner LauncherRun
			if commandWins {
				// Hold the enqueue event insert until the label insert is
				// waiting on the command's uncommitted unique row.
				gate, err := control.Begin(ctx)
				require.NoError(t, err)
				defer gate.Rollback(ctx)
				_, err = gate.Exec(ctx, "LOCK TABLE run_events IN SHARE MODE")
				require.NoError(t, err)
				go func() {
					run, err := s.EnqueueRun(ctx, req)
					results <- attempt{run, err}
				}()
				waitForBlock(t, commandPID, control.PgConn().PID())
				go func() {
					_, err := labelDB.AcquireClaim(ctx, label)
					loser <- err
				}()
				waitForBlock(t, labelPID, commandPID)
				require.NoError(t, gate.Commit(ctx))
				command := <-results
				require.NoError(t, command.err)
				winner = command.run
				require.Equal(t, "ready", winner.Status)
				require.Equal(t, "release", winner.Parent)
				require.Nil(t, winner.LockedBy)
				require.Nil(t, winner.Lease)
				require.Equal(t, req.Generation(), winner.Generation())
			} else {
				// Hold the label insert open until the command has tried
				// to insert and is waiting on the same unique key.
				gate, err := conn.Begin(ctx)
				require.NoError(t, err)
				defer gate.Rollback(ctx)
				winner, err = labelDB.AcquireClaim(ctx, label)
				require.NoError(t, err)
				go func() {
					_, err := s.EnqueueRun(ctx, req)
					loser <- err
				}()
				waitForBlock(t, commandPID, labelPID)
				require.NoError(t, gate.Commit(ctx))
				require.Equal(t, "claimed", winner.Status)
				require.Equal(t, "main", winner.Parent)
				require.NotNil(t, winner.LockedBy)
				require.NotNil(t, winner.Lease)
				require.Equal(t, "57", winner.Metadata["ready_label_event"])
			}
			require.ErrorIs(t, <-loser, pgx.ErrNoRows)
			_, err = s.EnqueueRun(ctx, req)
			require.ErrorIs(t, err, pgx.ErrNoRows)
			got, err := s.GetLauncherRun(ctx, req.Repo, number)
			require.NoError(t, err)
			require.Equal(t, winner, got)
			require.NotEmpty(t, got.ID)
			require.Equal(t, "finite_steps", got.Mode())
			require.Equal(t, "noninteractive", got.Metadata["review_backend"])
			require.Equal(t, "herdr", got.Metadata["engineer_terminal_backend"])
			require.Equal(t, req.Branch, got.Branch)
			require.Equal(t, req.Worktree, got.Worktree)
			require.Equal(t, req.Window, got.Window)

			var status, kind string
			var previous *string
			require.NoError(t, s.conn.QueryRow(ctx, `SELECT new_status,event_kind,previous_status
FROM run_status_history WHERE agent_run_id=$1`, got.ID).Scan(&status, &kind, &previous))
			require.Equal(t, winner.Status, status)
			require.Equal(t, "initial", kind)
			require.Nil(t, previous)
			events, err := reviewAll(s.conn, `SELECT kind,actor,generation FROM run_events WHERE agent_run_id=$1`, got.ID)
			require.NoError(t, err)
			if commandWins {
				require.Len(t, events, 1)
				require.Equal(t, RunEventEnqueued, events[0].Get("kind"))
				require.Equal(t, "run", events[0].Get("actor"))
				require.Equal(t, got.Generation(), events[0].Get("generation"))
			} else {
				require.Empty(t, events)
			}
			require.NoError(t, s.RegisterRunTransitionAlerts(ctx, []string{"o/r"}))
			pending, err := s.PendingMonitor(ctx, []string{"o/r"})
			require.NoError(t, err)
			require.Empty(t, pending)
		})
	}
}

func TestEnqueueRollsBackWhenEventFails(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	launcherExec(t, s, `ALTER TABLE run_events ADD CONSTRAINT refuse_enqueue CHECK (kind <> 'run_enqueued')`)
	req, err := NewQueuedRun("o/r", 1, "main", "r", s.Identity)
	require.NoError(t, err)
	_, err = s.EnqueueRun(ctx, req)
	require.ErrorContains(t, err, "refuse_enqueue")
	_, err = s.GetLauncherRun(ctx, req.Repo, req.Issue)
	require.ErrorIs(t, err, pgx.ErrNoRows)
	require.Zero(t, engineerCount(t, s, "run_status_history"))
	_, err = s.AcquireClaim(ctx, launcherClaim(t, s, req.Issue))
	require.NoError(t, err)
}

func TestQueuedFirstClaimTimeAndReclaim(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	req, err := NewQueuedRun("o/r", 1, "release", "r", s.Identity)
	require.NoError(t, err)
	queued, err := s.EnqueueRun(ctx, req)
	require.NoError(t, err)
	var queuedAt time.Time
	require.NoError(t, s.conn.QueryRow(ctx, "SELECT created_at FROM agent_runs WHERE run_id=$1", queued.ID).Scan(&queuedAt))

	listed, err := s.ListClaimCandidates(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.True(t, listed[0].FirstQueuedStart)
	require.True(t, listed[0].QueuedWorkspacePending)
	cutoff, err := s.QueuedFirstClaimTime(queued.ID)
	require.NoError(t, err)
	require.Nil(t, cutoff, "an enqueue with no recorded claim has no cutoff override")
	first, err := s.ClaimReady(ctx, listed[0], "", s.Identity, time.Now())
	require.NoError(t, err)
	require.Equal(t, queued.ID, first.ID)
	require.Equal(t, queued.Parent, first.Parent)
	require.Equal(t, queued.Branch, first.Branch)
	require.Equal(t, queued.Worktree, first.Worktree)
	require.NotNil(t, first.Lease)
	require.NotContains(t, first.Metadata, "reclaimed")
	var firstAt time.Time
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT recorded_at FROM run_status_history
WHERE agent_run_id=$1 AND new_status='claimed' AND new_orchestration_generation=$2`, first.ID, first.Generation()).Scan(&firstAt))
	require.True(t, queuedAt.Before(firstAt))
	require.NoError(t, s.CancelClaim(ctx, first, "finite_planning_enqueue_failed"))
	_, err = s.CommandResume("o/r", 1, false, "owner", "investigated")
	require.NoError(t, err)

	// A stale selection sees ready again, but its generation lost ownership.
	_, err = s.ClaimReady(ctx, listed[0], "", s.Identity, time.Now())
	require.ErrorIs(t, err, pgx.ErrNoRows)
	listed, err = s.ListClaimCandidates(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.False(t, listed[0].FirstQueuedStart)
	require.False(t, listed[0].QueuedWorkspacePending, "planning enqueue failure occurred after workspace preparation")
	require.Equal(t, "ready", listed[0].Status)
	require.Equal(t, first.Generation(), listed[0].Generation())
	reclaimed, err := s.ClaimReady(ctx, listed[0], "", s.Identity, time.Now())
	require.NoError(t, err)
	require.NotEqual(t, first.Generation(), reclaimed.Generation())
	require.Equal(t, true, reclaimed.Metadata["reclaimed"])
	var reclaimedAt time.Time
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT recorded_at FROM run_status_history
WHERE agent_run_id=$1 AND new_status='claimed' AND new_orchestration_generation=$2`, reclaimed.ID, reclaimed.Generation()).Scan(&reclaimedAt))
	require.True(t, firstAt.Before(reclaimedAt))

	cutoff, err = s.QueuedFirstClaimTime(queued.ID)
	require.NoError(t, err)
	require.NotNil(t, cutoff)
	require.True(t, cutoff.Equal(firstAt), "first claim %v, got %v", firstAt, cutoff)

	// Simulate a historical cancelled row with no records of its first claim.
	legacy := launcherClaim(t, s, 2)
	legacy.Status = "cancelled"
	legacy, err = insertLauncherRun(ctx, s.conn, legacy)
	require.NoError(t, err)
	_, err = s.CommandResume("o/r", 2, false, "owner", "investigated")
	require.NoError(t, err)
	_, err = reclaimLauncher(t, s, 2)
	require.NoError(t, err)
	cutoff, err = s.QueuedFirstClaimTime(legacy.ID)
	require.NoError(t, err)
	require.Nil(t, cutoff, "a historical row keeps created_at even after a recorded reclaim")
}

func TestQueuedWorkspaceGuardSurvivesResumeUntilPrepared(t *testing.T) {
	for _, prepare := range []bool{false, true} {
		t.Run(map[bool]string{false: "issue read failed before preparation", true: "planning recorded after preparation"}[prepare], func(t *testing.T) {
			s, _ := testStore(t)
			ctx := t.Context()
			req, err := NewQueuedRun("o/r", 1, "release", "r", s.Identity)
			require.NoError(t, err)
			queued, err := s.EnqueueRun(ctx, req)
			require.NoError(t, err)
			rows, err := s.ListClaimCandidates(ctx, []string{"o/r"})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.True(t, rows[0].QueuedWorkspacePending)
			first, err := s.ClaimReady(ctx, rows[0], "", s.Identity, time.Now())
			require.NoError(t, err)
			if prepare {
				require.NoError(t, s.EnqueuePlanning(ctx, first, map[string]any{"issue": 1}))
			}
			// After a successful preparation, a later pre-preparation failure
			// must not erase the earlier evidence.
			require.NoError(t, s.CancelClaim(ctx, first, "issue_snapshot_read_failed"))
			_, err = s.CommandResume("o/r", 1, false, "owner", "retry after inspection")
			require.NoError(t, err)
			rows, err = s.ListClaimCandidates(ctx, []string{"o/r"})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, queued.ID, rows[0].ID)
			require.False(t, rows[0].FirstQueuedStart)
			require.Equal(t, !prepare, rows[0].QueuedWorkspacePending)
			require.Equal(t, queued.Parent, rows[0].Parent)
		})
	}
}
