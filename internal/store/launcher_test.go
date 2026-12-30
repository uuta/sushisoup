package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
func TestLauncherClaims(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"launcher-first-claim", "launcher-ready-other-owner", "launcher-missing-backend", "launcher-legacy-normal", "launcher-reclaim-pr", "launcher-claim-race"} {
		t.Run(name, func(t *testing.T) {
			s, raw := testStore(t)
			if name == "launcher-legacy-normal" {
				launcherExec(t, s, `INSERT INTO agent_runs(repository_full_name,github_issue_number,parent_branch,branch_name,status,runner_id,machine_id,worktree_basename,tmux_window,metadata) VALUES('o/r',1,'main','feat/1','ready',$1,$2,'1','r-1','{"review_backend":"noninteractive","orchestration_mode":"legacy_pm","orchestration_generation":"d81cb84c-803b-4e70-835a-99702c108cac"}')`, s.Identity.Runner, s.Identity.Machine)
				_, e := s.AcquireClaim(ctx, launcherClaim(t, s, 1))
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
					payload := r
					wg.Add(1)
					go func(c *Store) { defer wg.Done(); <-start; _, e := c.ClaimReady(ctx, payload, time.Now()); results <- e }(conn)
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
			got, e := s.ClaimReady(ctx, r, time.Now())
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
			require.NoError(t, s.CancelClaim(ctx, r, "stale-process", nil))
			current, e := s.ResolveRun(ctx, "", "o/r", 1)
			require.NoError(t, e)
			require.Equal(t, got, current)
			require.NoError(t, s.CancelClaim(ctx, got, "github_reverification_failed", nil))
			current, e = s.ResolveRun(ctx, "", "o/r", 1)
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
				r, e = s.ClaimReady(ctx, r, time.Now())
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
				require.NoError(t, s.CancelClaim(ctx, r, "finite_planning_enqueue_failed", nil))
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
			before, err := s.ResolveRun(ctx, "", run.Repo, run.Issue)
			require.NoError(t, err)
			if name == "stale-generation" {
				run.Metadata["orchestration_generation"] = "00000000-0000-4000-8000-000000000000"
			}
			at := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
			recorded, err := s.RecordTmpIgnoreWarning(ctx, run, at)
			require.NoError(t, err)
			require.Equal(t, name == "record", recorded)
			after, err := s.ResolveRun(ctx, "", run.Repo, run.Issue)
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
			require.NoError(t, s.CancelClaim(ctx, run, "test", nil))
			launcherExec(t, s, `UPDATE agent_runs SET status='ready'`)
			reclaimed, err := s.ClaimReady(ctx, run, time.Now())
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
	require.NoError(t, s.CancelClaim(ctx, first, "finite_planning_enqueue_failed", nil))
	_, err = s.CommandResume(testRunID(s, "o/r", 1), false, "test-owner", "retry preparation", nil)
	require.NoError(t, err)
	known, err := s.ListClaimCandidates(ctx, []string{"o/r"})
	require.NoError(t, err)
	require.Len(t, known, 1)
	require.Equal(t, "ready", known[0].Status)
	require.Equal(t, "release", known[0].Parent)
	reclaimed, err := s.ClaimReady(ctx, known[0], time.Now())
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
			require.NoError(t, s.CancelClaim(ctx, original, reason, nil))
			for _, event := range []string{"", "100", "101"} {
				payload := launcherClaim(t, s, 1)
				payload.ReadyEvent = event
				_, err = s.AcquireClaim(ctx, payload)
				require.Error(t, err, "labels cannot resume cancelled runs")
			}
			_, err = s.CommandResume(testRunID(s, "o/r", 1), false, "owner", "setup investigated", nil)
			require.NoError(t, err)
			reclaimed, err := s.ClaimReady(ctx, original, time.Now())
			require.NoError(t, err)
			require.Equal(t, original.ID, reclaimed.ID)
			require.NotEqual(t, original.Generation(), reclaimed.Generation())
			require.Equal(t, "claimed", reclaimed.Status)
			require.NoError(t, s.EnqueuePlanning(ctx, reclaimed, map[string]any{"issue": 1}))
		})
	}
}

func TestCommandAndLabelCompeteForInitialInsert(t *testing.T) {
	for _, commandFirst := range []bool{false, true} {
		t.Run(fmt.Sprint("command first=", commandFirst), func(t *testing.T) {
			first, url := testStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			other, err := OpenWithLookup(ctx, func(key string) string {
				return map[string]string{"SUSHISOUP_DATABASE_URL": url, "SUSHISOUP_RUNNER_ID": first.Identity.Runner, "SUSHISOUP_MACHINE_ID": first.Identity.Machine}[key]
			})
			require.NoError(t, err)
			defer other.Close()
			gate, err := pgx.Connect(ctx, url)
			require.NoError(t, err)
			defer gate.Close(t.Context())
			// Pause the first writer after its INSERT, while the unique key is
			// held along with the issue lock but its row is not yet committed.
			launcherExec(t, first, `
				CREATE FUNCTION pause_initial_run_insert() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					PERFORM pg_advisory_xact_lock(76);
					RETURN NEW;
				END $$;
				CREATE TRIGGER pause_initial_run_insert AFTER INSERT ON agent_runs
				FOR EACH ROW EXECUTE FUNCTION pause_initial_run_insert()`)
			lock, err := gate.Begin(ctx)
			require.NoError(t, err)
			var writers sync.WaitGroup
			defer func() {
				cancel()
				_ = lock.Rollback(t.Context())
				writers.Wait()
			}()
			_, err = lock.Exec(ctx, `SELECT pg_advisory_xact_lock(76)`)
			require.NoError(t, err)

			command := launcherClaim(t, first, 1)
			label := launcherClaim(t, first, 1)
			label.ReadyEvent = "101"
			insertCommand := func(s *Store) (LauncherRun, error) { return s.EnqueueRun(ctx, command, nil) }
			insertLabel := func(s *Store) (LauncherRun, error) { return s.AcquireClaim(ctx, label) }
			insertFirst, insertSecond := insertLabel, insertCommand
			if commandFirst {
				insertFirst, insertSecond = insertCommand, insertLabel
			}

			type result struct {
				run LauncherRun
				err error
			}
			start := func(s *Store, insert func(*Store) (LauncherRun, error)) <-chan result {
				results := make(chan result, 1)
				writers.Go(func() {
					run, err := insert(s)
					results <- result{run, err}
				})
				return results
			}
			waitForBlock := func(waiting, blocking uint32) {
				t.Helper()
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					var blocked bool
					err := lock.QueryRow(ctx, `SELECT $2::int = ANY(pg_blocking_pids($1))`, int32(waiting), int32(blocking)).Scan(&blocked)
					require.NoError(t, err, "waiting backend %d must block on backend %d", waiting, blocking)
					if blocked {
						return
					}
					select {
					case <-ctx.Done():
						t.Fatalf("backend %d did not wait for backend %d", waiting, blocking)
					case <-ticker.C:
					}
				}
			}
			firstPID, otherPID := first.conn.PgConn().PID(), other.conn.PgConn().PID()
			firstResult := start(first, insertFirst)
			waitForBlock(firstPID, gate.PgConn().PID())
			secondResult := start(other, insertSecond)
			waitForBlock(otherPID, firstPID)
			t.Log("PostgreSQL confirmed the second admission waited for the first writer to release the issue lock")
			require.NoError(t, lock.Rollback(ctx))

			won, lost := <-firstResult, <-secondResult
			require.NoError(t, won.err)
			winner := won.run
			var conflict *ExistingRunError
			require.ErrorAs(t, lost.err, &conflict)
			require.Equal(t, winner, conflict.Run)
			current, err := first.ResolveRun(ctx, "", winner.Repo, winner.Issue)
			require.NoError(t, err)
			require.Equal(t, winner, current)
			candidates, err := first.ListClaimCandidates(ctx, []string{winner.Repo})
			require.NoError(t, err)
			require.Len(t, candidates, 1)
			var count int
			var payload string
			require.NoError(t, first.conn.QueryRow(ctx, `SELECT count(*),COALESCE(max(payload::text),'') FROM run_events WHERE kind=$1 AND agent_run_id=$2`, RunEventEnqueued, winner.ID).Scan(&count, &payload))
			if commandFirst {
				require.Equal(t, "ready", winner.Status)
				require.Nil(t, winner.Lease)
				require.Nil(t, winner.LockedBy)
				require.Equal(t, "finite_steps", winner.Mode())
				require.Equal(t, "herdr", winner.Metadata["engineer_terminal_backend"])
				require.Equal(t, "noninteractive", winner.Metadata["review_backend"])
				require.Equal(t, 1, count)
				require.Equal(t, "{}", payload)
				// Dispatch claims the durable row without label evidence.
				require.True(t, candidates[0].CommandQueued)
				require.Empty(t, candidates[0].ReadyEvent)
				claimed, err := first.ClaimReady(ctx, candidates[0], time.Now())
				require.NoError(t, err)
				require.Equal(t, winner.ID, claimed.ID)
				require.Equal(t, command.Parent, claimed.Parent)
				require.Equal(t, "claimed", claimed.Status)
			} else {
				require.Equal(t, "claimed", winner.Status)
				require.NotNil(t, winner.Lease)
				require.Equal(t, "101", winner.Metadata["ready_label_event"])
				require.Zero(t, count)
			}
		})
	}
}

func TestQueuedClaimHistory(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	initial := launcherClaim(t, s, 1)
	initial.Parent, initial.Branch, initial.Worktree = "release", "feature/recorded", "recorded"
	queued, err := s.EnqueueRun(ctx, initial, nil)
	require.NoError(t, err)
	require.NoError(t, s.RegisterRunTransitionAlerts(ctx, []string{queued.Repo}))
	var notices int
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT count(*) FROM monitor_notifications`).Scan(&notices))
	require.Zero(t, notices)
	launcherExec(t, s, `UPDATE agent_runs SET created_at='2026-11-15 07:00:00+00' WHERE run_id=$1`, queued.ID)

	candidates, err := s.ListClaimCandidates(ctx, []string{queued.Repo})
	require.NoError(t, err)
	first := candidates[0]
	require.True(t, first.CommandQueued)
	require.False(t, first.PreviouslyClaimed)
	claimed, err := s.ClaimReady(ctx, first, time.Now())
	require.NoError(t, err)
	require.Equal(t, queued.ID, claimed.ID)
	require.Equal(t, queued.Generation(), claimed.Generation())
	require.Equal(t, "claimed", claimed.Status)
	require.NotNil(t, claimed.Lease)
	require.NotContains(t, claimed.Metadata, "reclaimed")
	require.NoError(t, s.CancelClaim(ctx, claimed, "issue_snapshot_read_failed", nil))
	_, err = s.CommandResume(testRunID(s, queued.Repo, queued.Issue), false, "operator", "read recovered", nil)
	require.NoError(t, err)
	_, err = s.ClaimReady(ctx, first, time.Now())
	require.Error(t, err, "a stale first-claim candidate cannot reclaim a resumed run")
	candidates, err = s.ListClaimCandidates(ctx, []string{queued.Repo})
	require.NoError(t, err)
	ready := candidates[0]
	require.True(t, ready.PreviouslyClaimed)
	reclaimed, err := s.ClaimReady(ctx, ready, time.Now())
	require.NoError(t, err)
	require.NotEqual(t, queued.Generation(), reclaimed.Generation())
	require.Equal(t, true, reclaimed.Metadata["reclaimed"])
	require.Equal(t, queued.Parent, reclaimed.Parent)
	require.Equal(t, queued.Branch, reclaimed.Branch)
	require.Equal(t, queued.Worktree, reclaimed.Worktree)

	launcherExec(t, s, `UPDATE agent_runs SET status='pr_open',pr_number=45 WHERE run_id=$1`, queued.ID)

	// A historical label run only has a baseline and a newer reclaim record.
	label, err := s.AcquireClaim(ctx, launcherClaim(t, s, 2))
	require.NoError(t, err)
	launcherExec(t, s, `UPDATE agent_runs SET status='ready',created_at='2026-11-15 07:00:00+00' WHERE run_id=$1`, label.ID)
	launcherExec(t, s, `ALTER TABLE run_status_history DISABLE TRIGGER run_status_history_append_only`)
	launcherExec(t, s, `UPDATE run_status_history SET event_kind='baseline' WHERE agent_run_id=$1 AND new_status='claimed'`, label.ID)
	_, err = s.ClaimReady(ctx, label, time.Now())
	require.NoError(t, err)
	launcherExec(t, s, `UPDATE agent_runs SET status='pr_open',pr_number=46 WHERE run_id=$1`, label.ID)

	runs, err := s.ListPRWatchRuns()
	require.NoError(t, err)
	require.Len(t, runs, 2)
	require.Equal(t, queued.ID, runs[0].RunID)
	var firstAt, laterAt time.Time
	require.NoError(t, s.conn.QueryRow(ctx, `SELECT min(recorded_at),max(recorded_at) FROM run_status_history WHERE agent_run_id=$1 AND new_status='claimed'`, queued.ID).Scan(&firstAt, &laterAt))
	require.True(t, firstAt.Before(laterAt))
	got, err := time.Parse(time.RFC3339Nano, runs[0].FirstClaimAt)
	require.NoError(t, err)
	require.True(t, firstAt.Equal(got))
	require.Equal(t, label.ID, runs[1].RunID)
	require.Empty(t, runs[1].FirstClaimAt)
	require.Equal(t, "2026-11-15T07:00:00+00:00", runs[1].CreatedAt)
}
