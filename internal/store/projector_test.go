package store

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func projectionSeed(t *testing.T, s *Store, issue int, status string, p any) Run {
	t.Helper()
	m := map[string]any{"orchestration_mode": "finite_steps", "orchestration_generation": "d81cb84c-803b-4e70-835a-99702c108cac", "unmanaged": "preserve"}
	if p != nil {
		m[ProjectionKey] = p
	}
	raw, err := json.Marshal(m)
	require.NoError(t, err)
	_, err = s.conn.Exec(context.Background(), `INSERT INTO agent_runs(repository_full_name,github_issue_number,parent_branch,branch_name,status,runner_id,machine_id,worktree_basename,tmux_window,metadata) VALUES ('o/r',$1,'main',$2,$3,$4,$5,$2,'test',$6)`, issue, fmt.Sprint(issue), status, s.Identity.Runner, s.Identity.Machine, raw)
	require.NoError(t, err)
	return projectionGet(t, s, Run{Repo: "o/r", Issue: issue})
}
func projectionGet(t *testing.T, s *Store, r Run) Run {
	t.Helper()
	if r.RunID == "" {
		r.RunID = testRunID(t, s, r.Repo, r.Issue)
	}
	got, err := s.Get(context.Background(), r)
	require.NoError(t, err)
	return got
}
func projectionData(r Run) map[string]any {
	p, _ := r.Metadata[ProjectionKey].(map[string]any)
	return p
}

func TestProjectionSelection(t *testing.T) {
	ctx := context.Background()
	// AgentRunsClient.list_issue_label_repair_runs: fixed distant dates avoid clock boundaries.
	for _, tc := range []struct {
		name     string
		p        map[string]any
		selected bool
	}{
		{"repair-recent", map[string]any{"last_reconciled_at": "2099-01-01T00:00:00+00:00"}, false},
		{"repair-expired", map[string]any{"last_reconciled_at": "2000-01-01T00:00:00+00:00"}, true},
		{"repair-malformed-time", map[string]any{"last_reconciled_at": "invalid"}, true},
		{"repair-naive-old-time", map[string]any{"last_reconciled_at": "2000-01-01"}, true},
		{"repair-changed-status", map[string]any{"last_reconciled_at": "2099-01-01T00:00:00+00:00", "last_reconciled_status": "engineering"}, true},
		{"repair-changed-generation", map[string]any{"last_reconciled_at": "2099-01-01T00:00:00+00:00", "last_reconciled_generation": "bfce1df2-54dd-4657-a426-f67bdf5f820b"}, true},
		{"repair-changed-attention", map[string]any{"last_reconciled_at": "2099-01-01T00:00:00+00:00", "attention": map[string]any{"attention:review": true}}, true},
		{"repair-retry-not-due", map[string]any{"next_attempt_at": "2099-01-01T00:00:00+00:00"}, false},
		{"repair-retry-malformed", map[string]any{"next_attempt_at": "invalid"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testStore(t)
			p := map[string]any{"last_reconciled_status": "claimed", "last_reconciled_generation": "d81cb84c-803b-4e70-835a-99702c108cac"}
			for k, v := range tc.p {
				p[k] = v
			}
			r := projectionSeed(t, s, 1, "claimed", p)
			got, err := s.List(ctx, []string{"o/r"}, nil, 100)
			require.NoError(t, err)
			require.Equal(t, tc.selected, len(got) == 1)
			require.Equal(t, r, projectionGet(t, s, r))
		})
	}
	for _, status := range []string{"done", "cancelled"} {
		t.Run("terminal-already-clean-"+status, func(t *testing.T) {
			s, _ := testStore(t)
			r := projectionSeed(t, s, 1, status, map[string]any{"terminal_cleanup": map[string]any{"status": status, "generation": "d81cb84c-803b-4e70-835a-99702c108cac"}})
			got, err := s.List(ctx, []string{"o/r"}, nil, 100)
			require.NoError(t, err)
			require.Empty(t, got)
			_, err = s.conn.Exec(ctx, `UPDATE agent_runs SET metadata=jsonb_set(metadata,'{orchestration_generation}','"bfce1df2-54dd-4657-a426-f67bdf5f820b"')`)
			require.NoError(t, err)
			got, err = s.List(ctx, []string{"o/r"}, nil, 100)
			require.NoError(t, err)
			require.Len(t, got, 1)
			require.NoError(t, s.Reconciled(ctx, projectionGet(t, s, r)))
			require.Equal(t, map[string]any{"status": status, "generation": "bfce1df2-54dd-4657-a426-f67bdf5f820b"}, projectionData(projectionGet(t, s, r))["terminal_cleanup"])
		})
	}
}

func TestProjectionFilters(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		projectionSeed(t, s, i, "claimed", nil)
	}
	_, err := s.conn.Exec(ctx, `UPDATE agent_runs SET runner_id='foreign' WHERE github_issue_number=2; UPDATE agent_runs SET machine_id='foreign' WHERE github_issue_number=3; UPDATE agent_runs SET repository_full_name='o/disabled' WHERE github_issue_number=4; UPDATE agent_runs SET repository_full_name='o/outside' WHERE github_issue_number=5`)
	require.NoError(t, err)
	t.Run("runtime-and-config-scope", func(t *testing.T) {
		got, err := s.List(ctx, []string{"o/r"}, nil, 100)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, 1, got[0].Issue)
	})
	projectionSeed(t, s, 6, "claimed", nil)
	for _, tc := range []struct {
		name  string
		repos []string
		issue *int
		limit int
		want  []int
	}{
		{"cli-repo-filter", []string{"o/disabled"}, nil, 100, []int{4}},
		{"cli-issue-filter", []string{"o/r"}, new(6), 100, []int{6}},
		{"cli-limit", []string{"o/r"}, nil, 1, []int{1}},
		{"cli-repo-no-matching-rows", []string{"o/empty"}, nil, 100, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.List(ctx, tc.repos, tc.issue, tc.limit)
			require.NoError(t, err)
			var issues []int
			for _, r := range got {
				issues = append(issues, r.Issue)
			}
			require.Equal(t, tc.want, issues)
		})
	}
	t.Run("repair-cursor-order", func(t *testing.T) {
		_, err := s.conn.Exec(ctx, `UPDATE agent_runs SET metadata=metadata || '{"github_issue_label_projection":{"last_attempted_at":"2002-01-01T00:00:00.000001+00:00"}}' WHERE github_issue_number=1; UPDATE agent_runs SET metadata=metadata || '{"github_issue_label_projection":{"last_attempted_at":"2001-01-01T00:00:00+00:00"}}' WHERE github_issue_number=6`)
		require.NoError(t, err)
		got, err := s.List(ctx, []string{"o/r"}, nil, 100)
		require.NoError(t, err)
		require.Equal(t, []int{6, 1}, []int{got[0].Issue, got[1].Issue})
	})
	for _, tc := range []struct {
		name  string
		issue *int
		limit int
	}{{"cli-limit-zero", nil, 0}, {"cli-issue-zero", new(0), 100}} {
		t.Run(tc.name, func(t *testing.T) { _, err := s.List(ctx, []string{"o/r"}, tc.issue, tc.limit); require.Error(t, err) })
	}
}

func TestProjectionRetry(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	for i, name := range []string{"read-failure", "edit-failure-then-recovery", "failure-retains-success", "backoff-through-cap", "backoff-invalid-prior-true", "backoff-invalid-prior--1", "backoff-invalid-prior-\"bad\"", "backoff-invalid-prior-null"} {
		t.Run(name, func(t *testing.T) {
			p := map[string]any{}
			if i == 2 {
				p = map[string]any{"last_reconciled_at": "2000-01-01T00:00:00+00:00", "last_reconciled_status": "claimed", "last_reconciled_generation": "d81cb84c-803b-4e70-835a-99702c108cac"}
			}
			if i >= 4 {
				p["consecutive_failures"] = []any{true, -1, "bad", nil}[i-4]
			}
			r := projectionSeed(t, s, i+1, "claimed", p)
			seconds := []int{1}
			if i == 3 {
				seconds = []int{1, 2, 4, 8, 16, 32, 60, 60}
			}
			for n, delay := range seconds {
				runs, err := s.ProjectionRuns(ctx, r)
				require.NoError(t, err)
				require.Len(t, runs, 1)
				require.Equal(t, r.RunID, runs[0].RunID)
				require.NoError(t, s.Attempted(ctx, runs[0]))
				r = projectionGet(t, s, r)
				p2 := projectionData(r)
				// AgentRunsClient.mark_issue_label_projection_attempted: compare stored timestamps, never wait for backoff.
				a, e := time.Parse(time.RFC3339Nano, p2["last_attempted_at"].(string))
				require.NoError(t, e)
				b, e := time.Parse(time.RFC3339Nano, p2["next_attempt_at"].(string))
				require.NoError(t, e)
				require.Equal(t, time.Duration(delay)*time.Second, b.Sub(a))
				require.Equal(t, json.Number(fmt.Sprint(min(n+1, 7))), p2["consecutive_failures"])
				require.Equal(t, "claimed", r.Status)
				require.Equal(t, "preserve", r.Metadata["unmanaged"])
				for _, k := range []string{"last_reconciled_at", "last_reconciled_status", "last_reconciled_generation"} {
					require.Equal(t, p[k], p2[k])
				}
				got, e := s.List(ctx, []string{"o/r"}, new(r.Issue), 100)
				require.NoError(t, e)
				require.Empty(t, got)
			}
			if i == 1 {
				require.NoError(t, s.Reconciled(ctx, r))
				p2 := projectionData(projectionGet(t, s, r))
				require.Equal(t, json.Number("0"), p2["consecutive_failures"])
				require.Nil(t, p2["next_attempt_at"])
				require.Equal(t, p2["last_attempted_at"], p2["last_reconciled_at"])
				require.Equal(t, "claimed", p2["last_reconciled_status"])
				require.Equal(t, "d81cb84c-803b-4e70-835a-99702c108cac", p2["last_reconciled_generation"])
			}
		})
	}
}

func TestProjectionFence(t *testing.T) {
	for _, change := range []string{"status", "generation"} {
		t.Run("fence-"+change+"-during-gh", func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			r := projectionSeed(t, s, 1, "claimed", nil)
			sql := `UPDATE agent_runs SET status='engineering'`
			if change == "generation" {
				sql = `UPDATE agent_runs SET metadata=jsonb_set(metadata,'{orchestration_generation}','"bfce1df2-54dd-4657-a426-f67bdf5f820b"')`
			}
			_, err := s.conn.Exec(ctx, sql)
			require.NoError(t, err)
			require.ErrorIs(t, s.Reconciled(ctx, r), pgx.ErrNoRows)
			require.NoError(t, s.Attempted(ctx, r))
			got := projectionGet(t, s, r)
			require.Nil(t, projectionData(got)["last_reconciled_at"])
			require.Equal(t, json.Number("1"), projectionData(got)["consecutive_failures"])
			if change == "status" {
				require.Equal(t, "engineering", got.Status)
			} else {
				require.Equal(t, "bfce1df2-54dd-4657-a426-f67bdf5f820b", got.Metadata["orchestration_generation"])
			}
		})
	}
}

func TestProjectionLock(t *testing.T) {
	for _, name := range []string{"shared-watcher-lock", "locked-reread-runner_id", "locked-reread-machine_id", "locked-reread-terminal-cleanup", "locked-reread-repair-not-due"} {
		t.Run(name, func(t *testing.T) {
			s, raw := testStore(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			r := projectionSeed(t, s, 1, "claimed", nil)
			other, err := OpenWithLookup(ctx, func(k string) string {
				return map[string]string{"SUSHISOUP_DATABASE_URL": raw, "SUSHISOUP_RUNNER_ID": s.Identity.Runner, "SUSHISOUP_MACHINE_ID": s.Identity.Machine}[k]
			})
			require.NoError(t, err)
			defer other.Close()
			tx, err := s.conn.Begin(ctx)
			require.NoError(t, err)
			defer tx.Rollback(context.Background())
			_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('o/r#1',0))`)
			require.NoError(t, err)
			result := make(chan error, 1)
			go func() { result <- other.Lock(ctx, r) }()
			// Observe the actual waiter, scoped to this disposable database.
			for {
				var waiting bool
				err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database()))`).Scan(&waiting)
				require.NoError(t, err)
				if waiting {
					break
				}
				select {
				case err := <-result:
					t.Fatalf("lock did not wait: %v", err)
				default:
				}
				require.NoError(t, ctx.Err())
				time.Sleep(time.Millisecond)
			}
			switch name {
			case "locked-reread-runner_id":
				_, err = tx.Exec(ctx, `UPDATE agent_runs SET runner_id='changed'`)
			case "locked-reread-machine_id":
				_, err = tx.Exec(ctx, `UPDATE agent_runs SET machine_id='changed'`)
			case "locked-reread-terminal-cleanup":
				_, err = tx.Exec(ctx, `UPDATE agent_runs SET status='done',metadata=metadata || '{"github_issue_label_projection":{"terminal_cleanup":{"status":"done","generation":"d81cb84c-803b-4e70-835a-99702c108cac"}}}'`)
			case "locked-reread-repair-not-due":
				_, err = tx.Exec(ctx, `UPDATE agent_runs SET metadata=metadata || '{"github_issue_label_projection":{"last_reconciled_status":"claimed","last_reconciled_generation":"d81cb84c-803b-4e70-835a-99702c108cac","last_reconciled_at":"2099-01-01T00:00:00+00:00"}}'`)
			}
			require.NoError(t, err)
			require.NoError(t, tx.Commit(ctx))
			require.NoError(t, <-result)
			got := projectionGet(t, other, r)
			switch name {
			case "locked-reread-runner_id":
				require.Equal(t, "changed", got.Runner)
			case "locked-reread-machine_id":
				require.Equal(t, "changed", got.Machine)
			case "locked-reread-terminal-cleanup":
				require.Equal(t, "done", got.Status)
				require.Equal(t, map[string]any{"status": "done", "generation": "d81cb84c-803b-4e70-835a-99702c108cac"}, projectionData(got)["terminal_cleanup"])
			case "locked-reread-repair-not-due":
				require.Equal(t, "2099-01-01T00:00:00+00:00", projectionData(got)["last_reconciled_at"])
			default:
				require.Equal(t, r, got)
			}
			require.NoError(t, other.Unlock(ctx, r))
			require.NoError(t, s.Lock(ctx, r))
			require.NoError(t, s.Unlock(ctx, r))
		})
	}
}

func TestProjectionSnapshot(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	for i, raw := range []any{nil, true, map[string]any{"attention": "invalid"}, map[string]any{"attention": map[string]any{"attention:review": true, "attention:conflict": false, "attention:ci-failed": nil}, "head_sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "observed_at": "2026-10-01T00:00:00+00:00", "consecutive_failures": 5, "next_attempt_at": "2099-01-01T00:00:00+00:00"}} {
		r := projectionSeed(t, s, i+1, "claimed", raw)
		require.NoError(t, s.Reconciled(ctx, r))
		got := projectionGet(t, s, r)
		p := projectionData(got)
		require.Equal(t, p["last_attempted_at"], p["last_reconciled_at"])
		_, err := time.Parse(time.RFC3339Nano, p["last_reconciled_at"].(string))
		require.NoError(t, err)
		require.Equal(t, json.Number("0"), p["consecutive_failures"])
		require.Nil(t, p["next_attempt_at"])
		require.Nil(t, p["terminal_cleanup"])
		require.Equal(t, r.Status, p["last_reconciled_status"])
		require.Equal(t, r.Metadata["orchestration_generation"], p["last_reconciled_generation"])
		old := projectionData(r)
		for _, k := range []string{"attention", "head_sha", "observed_at"} {
			require.Equal(t, old[k], p[k])
		}
		require.Equal(t, old["attention"], p["last_reconciled_attention"])
		require.Equal(t, "preserve", got.Metadata["unmanaged"])
	}
}
