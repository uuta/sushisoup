package projector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/store"
)

func TestReconcile(t *testing.T) {
	pr := 45
	type vector struct {
		name, status       string
		pr                 *int
		p                  any
		body               string
		edit               []string
		readCode, editCode int
		warning            string
	}
	vectors := []vector{}
	// app.issue_labels.reconcile_issue_labels: literal lifecycle targets and sorted mutations.
	for i, status := range []string{"ready", "claimed", "pm_started", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge", "blocked", "done", "cancelled"} {
		target := []string{"status:ready", "status:in-progress", "status:in-progress", "status:in-progress", "status:in-progress", "status:in-progress", "status:pr-open", "status:pr-open", "status:ready-to-merge", "status:blocked", "", ""}[i]
		edit := []string{}
		if i < 6 || i > 8 {
			edit = append(edit, "--remove-label", "attention:ci-failed", "--remove-label", "attention:conflict", "--remove-label", "attention:review")
		}
		// All lifecycle labels start present; keep only the literal target.
		for _, label := range []string{"status:blocked", "status:in-progress", "status:pr-open", "status:ready", "status:ready-to-merge"} {
			if label != target {
				edit = append(edit, "--remove-label", label)
			}
		}
		var ptr *int
		if i >= 6 && i <= 8 {
			ptr = &pr
		}
		vectors = append(vectors, vector{name: "lifecycle-all-statuses/" + status, status: status, pr: ptr, body: `{"labels":[{"name":"status:ready"},{"name":"status:in-progress"},{"name":"status:pr-open"},{"name":"status:ready-to-merge"},{"name":"status:blocked"},{"name":"attention:ci-failed"},{"name":"attention:conflict"},{"name":"attention:review"},{"name":"type:bug"}]}`, edit: edit})
	}
	for _, status := range []string{"pr_open", "pr_watching", "ready_to_merge", "fixing", "blocked"} {
		label := map[string]string{"pr_open": "status:pr-open", "pr_watching": "status:pr-open", "ready_to_merge": "status:ready-to-merge", "fixing": "status:in-progress", "blocked": "status:blocked"}[status]
		vectors = append(vectors, vector{name: "attention-verified-" + status, status: status, pr: &pr, p: map[string]any{"attention": map[string]any{"attention:ci-failed": true, "attention:conflict": false, "attention:review": nil}}, body: fmt.Sprintf(`{"labels":[{"name":%q},{"name":"attention:conflict"},{"name":"attention:review"},{"name":"type:bug"}]}`, label), edit: []string{"--add-label", "attention:ci-failed", "--remove-label", "attention:conflict"}})
	}
	for i, p := range []any{nil, true, map[string]any{}, map[string]any{"attention": "invalid"}, map[string]any{"attention": map[string]any{"attention:review": "yes"}}} {
		vectors = append(vectors, vector{name: "attention-unverified-" + []string{"absent", "non-object", "missing-attention", "invalid-attention", "invalid-flag"}[i], status: "pr_open", pr: &pr, p: p, body: `{"labels":[{"name":"status:pr-open"},{"name":"attention:review"}]}`})
	}
	for i, flags := range []map[string]any{{"attention:ci-failed": false, "attention:conflict": nil, "attention:review": true}, {"attention:ci-failed": nil, "attention:conflict": true, "attention:review": false}} {
		vectors = append(vectors, vector{name: fmt.Sprint("attention-rotated-", i+1), status: "pr_open", pr: &pr, p: map[string]any{"attention": flags}, body: `{"labels":[{"name":"status:pr-open"},{"name":"attention:ci-failed"},{"name":"attention:conflict"},{"name":"attention:review"}]}`, edit: []string{"--remove-label", []string{"attention:ci-failed", "attention:review"}[i]}})
	}
	vectors = append(vectors,
		vector{name: "attention-ignored-outside-watch-status", status: "engineering", pr: &pr, p: map[string]any{"attention": map[string]any{"attention:conflict": false}}, body: `{"labels":[{"name":"status:in-progress"},{"name":"attention:conflict"}]}`},
		vector{name: "read-failure", readCode: 1, warning: "could not read"},
		vector{name: "read-malformed-json", body: "{", warning: "got malformed JSON for"},
		vector{name: "read-invalid-payload", body: `{"labels":{}}`, warning: "got an invalid label payload for"},
		vector{name: "read-null", body: "null", warning: "got an invalid label payload for"},
		vector{name: "read-invalid-label-items-ignored", status: "claimed", body: `{"labels":[null,{},"ignored",{"name":""},{"name":"type:bug"}]}`, edit: []string{"--add-label", "status:in-progress"}},
		vector{name: "edit-failure-then-recovery", status: "claimed", body: `{"labels":[]}`, edit: []string{"--add-label", "status:in-progress"}, editCode: 1, warning: "failed for"},
	)
	for _, tc := range vectors {
		t.Run(tc.name, func(t *testing.T) {
			g := NewMockGitHub(t)
			g.EXPECT().Run([]string{"issue", "view", "1", "--repo", "o/r", "--json", "labels"}).Return(gh.Result{Out: tc.body, Code: tc.readCode, Err: "offline"}).Once()
			if len(tc.edit) > 0 {
				g.EXPECT().Run(append([]string{"issue", "edit", "1", "--repo", "o/r"}, tc.edit...)).Return(gh.Result{Code: tc.editCode, Err: "offline"}).Once()
			}
			r := store.Run{Repo: "o/r", Issue: 1, Status: tc.status, PR: tc.pr, Metadata: map[string]any{store.ProjectionKey: tc.p}}
			before, _ := json.Marshal(r)
			var b bytes.Buffer
			ok := reconcile(r, &b, g.Run)
			require.Equal(t, tc.warning == "", ok)
			if tc.warning != "" {
				require.Contains(t, b.String(), "WARN: issue-label reconciliation "+tc.warning+" o/r#1")
			} else {
				require.Empty(t, b.String())
			}
			after, _ := json.Marshal(r)
			require.Equal(t, before, after)
		})
	}
}

func TestOnce(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	id := store.Identity{Runner: "runner-test", Machine: "machine-test"}
	for _, name := range []string{"success", "read-failure", "list-error", "lock-error", "get-error", "unlock-error", "fence-status-during-gh", "fence-generation-during-gh", "retry-write-error", "locked-reread-runner_id", "locked-reread-machine_id", "locked-reread-terminal-cleanup", "locked-reread-repair-not-due", "repair-thirty-minute-window-29", "repair-thirty-minute-window-30", "config-scope"} {
		t.Run(name, func(t *testing.T) {
			s := NewMockStore(t)
			g := NewMockGitHub(t)
			var b bytes.Buffer
			candidate := store.Run{Repo: "o/r", Issue: 1, Status: "claimed", Runner: id.Runner, Machine: id.Machine, Metadata: map[string]any{"orchestration_generation": "g"}}
			current := candidate
			current.Metadata = map[string]any{"orchestration_generation": "g"}
			failure := errors.New("test failure")
			wantSuccess, wantFailed := 0, 0
			if name == "list-error" {
				s.EXPECT().List(ctx, []string{"o/r"}, (*int)(nil), 100).Return(nil, failure).Once()
				a, f, err := Once(ctx, s, id, g, func() time.Time { return now }, []string{"o/r"}, nil, 100, &b)
				require.ErrorIs(t, err, failure)
				require.Zero(t, a)
				require.Zero(t, f)
				return
			}
			s.EXPECT().List(ctx, []string{"o/r"}, (*int)(nil), 100).Return([]store.Run{candidate}, nil).Once()
			skip := false
			switch name {
			case "locked-reread-runner_id":
				current.Runner = "foreign"
				skip = true
			case "locked-reread-machine_id":
				current.Machine = "foreign"
				skip = true
			case "config-scope":
				current.Repo = "o/outside"
				skip = true
			case "locked-reread-terminal-cleanup":
				current.Status = "done"
				current.Metadata[store.ProjectionKey] = map[string]any{"terminal_cleanup": map[string]any{"status": "done", "generation": "g"}}
				skip = true
			case "locked-reread-repair-not-due", "repair-thirty-minute-window-29", "repair-thirty-minute-window-30":
				age := 29 * time.Minute
				if name == "repair-thirty-minute-window-30" {
					age = 30 * time.Minute
				} else {
					skip = true
				}
				current.Metadata[store.ProjectionKey] = map[string]any{"last_reconciled_status": "claimed", "last_reconciled_generation": "g", "last_reconciled_at": store.Timestamp(now.Add(-age))}
			}
			// Candidate and fresh snapshots are independent, as with store.List/Get.
			candidate.Metadata = map[string]any{"orchestration_generation": "g"}
			lockErr, getErr, unlockErr := error(nil), error(nil), error(nil)
			if name == "lock-error" {
				lockErr = failure
			}
			if name == "get-error" {
				getErr = failure
			}
			if name == "unlock-error" {
				unlockErr = failure
			}
			lock := s.EXPECT().Lock(ctx, candidate).Return(lockErr).Once()
			if lockErr == nil {
				get := s.EXPECT().Get(ctx, candidate).Return(current, getErr).Once()
				get.NotBefore(lock)
				unlock := s.EXPECT().Unlock(ctx, candidate).Return(unlockErr).Once()
				unlock.NotBefore(get)
				if getErr == nil && !skip {
					s.EXPECT().ProjectorIssueRuns(ctx, current).Return([]store.Run{current}, nil).Once().NotBefore(get)
					readCode := 0
					if name == "read-failure" {
						readCode = 1
					}
					read := g.EXPECT().Run([]string{"issue", "view", "1", "--repo", "o/r", "--json", "labels"}).Return(gh.Result{Out: `{"labels":[{"name":"status:in-progress"}]}`, Code: readCode, Err: "offline"}).Once()
					read.NotBefore(get)
					unlock.NotBefore(read)
					if readCode == 0 {
						reconcileErr := error(nil)
						if name == "fence-status-during-gh" || name == "fence-generation-during-gh" || name == "retry-write-error" {
							reconcileErr = failure
						}
						saved := s.EXPECT().Reconciled(ctx, current).Return(reconcileErr).Once()
						saved.NotBefore(read)
						unlock.NotBefore(saved)
						if reconcileErr == nil && unlockErr == nil {
							wantSuccess = 1
						}
					}
				}
			}
			if !skip && wantSuccess == 0 {
				wantFailed = 1
				retryErr := error(nil)
				if name == "retry-write-error" {
					retryErr = failure
				}
				attempted := current
				s.EXPECT().Attempted(ctx, attempted).Return(retryErr).Once()
			}
			a, f, err := Once(ctx, s, id, g, func() time.Time { return now }, []string{"o/r"}, nil, 100, &b)
			require.NoError(t, err)
			require.Equal(t, wantSuccess, a)
			require.Equal(t, wantFailed, f)
			if wantFailed > 0 {
				if name == "read-failure" {
					require.Contains(t, b.String(), "WARN: issue-label reconciliation could not read o/r#1")
				} else {
					require.Contains(t, b.String(), "WARN: issue-label projector failed for o/r#1:")
				}
			}
			if name == "retry-write-error" {
				require.Contains(t, b.String(), "WARN: issue-label projector could not record retry for o/r#1:")
			}
		})
	}
}

func TestOnceCounts(t *testing.T) {
	s := NewMockStore(t)
	g := NewMockGitHub(t)
	ctx := context.Background()
	id := store.Identity{Runner: "r", Machine: "m"}
	runs := []store.Run{}
	for i := 1; i <= 3; i++ {
		runs = append(runs, store.Run{Repo: "o/r", Issue: i, Status: "claimed", Runner: "r", Machine: "m"})
	}
	s.EXPECT().List(ctx, []string{"o/r"}, (*int)(nil), 100).Return(runs, nil).Once()
	for i, r := range runs {
		s.EXPECT().Lock(ctx, r).Return(nil).Once()
		s.EXPECT().Unlock(ctx, r).Return(nil).Once()
		fresh := r
		if i == 2 {
			fresh.Runner = "foreign"
		}
		s.EXPECT().Get(ctx, r).Return(fresh, nil).Once()
		if i == 2 {
			continue
		}
		s.EXPECT().ProjectorIssueRuns(ctx, fresh).Return([]store.Run{fresh}, nil).Once()
		g.EXPECT().Run([]string{"issue", "view", fmt.Sprint(r.Issue), "--repo", "o/r", "--json", "labels"}).Return(gh.Result{Out: `{"labels":[{"name":"status:in-progress"}]}`, Code: i}).Once()
		if i == 0 {
			s.EXPECT().Reconciled(ctx, r).Return(nil).Once()
		} else {
			s.EXPECT().Attempted(ctx, r).Return(nil).Once()
		}
	}
	a, f, err := Once(ctx, s, id, g, time.Now, []string{"o/r"}, nil, 100, &bytes.Buffer{})
	require.NoError(t, err)
	require.Equal(t, 1, a)
	require.Equal(t, 1, f)
}

func TestDue(t *testing.T) {
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, at string
		want     bool
	}{
		{"recent", store.Timestamp(now.Add(-29 * time.Minute)), false},
		{"expired", store.Timestamp(now.Add(-30 * time.Minute)), true},
		{"naive", "2000-01-01T00:00:00", true}, {"malformed", "invalid", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := map[string]any{"last_reconciled_status": "claimed", "last_reconciled_generation": "g", "last_reconciled_at": tc.at}
			r := store.Run{Status: "claimed", Metadata: map[string]any{"orchestration_generation": "g", store.ProjectionKey: p}}
			require.Equal(t, tc.want, due(r, now))
			r.Status = "engineering"
			require.True(t, due(r, now))
			r.Status = "claimed"
			r.Metadata["orchestration_generation"] = "new"
			require.True(t, due(r, now))
			r.Metadata["orchestration_generation"] = "g"
			p["attention"] = map[string]any{"attention:review": true}
			require.True(t, due(r, now))
		})
	}
}

func TestProjectSiblingRuns(t *testing.T) {
	for _, tc := range []struct {
		first, second string
		add, remove   []string
	}{
		{"blocked", "pr_watching", []string{"attention:ci-failed", "attention:review", "status:blocked"}, []string{"status:ready-to-merge"}},
		{"ready_to_merge", "reviewing", []string{"attention:ci-failed", "status:in-progress"}, []string{"status:ready-to-merge"}},
		{"done", "pr_open", []string{"attention:review", "status:pr-open"}, []string{"status:ready-to-merge"}},
		{"done", "cancelled", nil, []string{"status:ready-to-merge"}},
	} {
		t.Run(tc.first+"/"+tc.second, func(t *testing.T) {
			ctx := t.Context()
			db, github := NewMockStore(t), NewMockGitHub(t)
			id := store.Identity{Runner: "r", Machine: "m"}
			makeRun := func(runID, status, label string) store.Run {
				return store.Run{RunID: runID, Repo: "o/r", Issue: 1, Status: status, Runner: id.Runner, Machine: id.Machine, PR: new(7),
					Metadata: map[string]any{store.ProjectionKey: map[string]any{"attention": map[string]any{label: true}}}}
			}
			a := makeRun("a", tc.first, "attention:ci-failed")
			b := makeRun("b", tc.second, "attention:review")
			db.EXPECT().List(ctx, []string{"o/r"}, (*int)(nil), 1).Return([]store.Run{a}, nil).Once()
			lock := db.EXPECT().Lock(ctx, a).Return(nil).Once()
			read := db.EXPECT().Get(ctx, a).Return(a, nil).Once().NotBefore(lock)
			siblings := db.EXPECT().ProjectorIssueRuns(ctx, a).Return([]store.Run{a, b}, nil).Once().NotBefore(read)
			labels := github.EXPECT().Run([]string{"issue", "view", "1", "--repo", "o/r", "--json", "labels"}).
				Return(gh.Result{Out: `{"labels":[{"name":"status:ready-to-merge"},{"name":"type:bug"}]}`}).Once().NotBefore(siblings)
			args := []string{"issue", "edit", "1", "--repo", "o/r"}
			for _, label := range tc.add {
				args = append(args, "--add-label", label)
			}
			for _, label := range tc.remove {
				args = append(args, "--remove-label", label)
			}
			edited := github.EXPECT().Run(args).Return(gh.Result{}).Once().NotBefore(labels)
			saved := db.EXPECT().Reconciled(ctx, a).Return(nil).Once().NotBefore(edited)
			db.EXPECT().Unlock(ctx, a).Return(nil).Once().NotBefore(saved)
			ok, failed, err := Once(ctx, db, id, github, time.Now, []string{"o/r"}, nil, 1, io.Discard)
			require.NoError(t, err)
			require.Equal(t, 1, ok)
			require.Zero(t, failed)
		})
	}
}
