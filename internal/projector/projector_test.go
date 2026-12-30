package projector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
			fields := "labels"
			if tc.status == "done" {
				fields = "labels,state"
				tc.body = `{"state":"CLOSED",` + tc.body[1:]
			}
			g.EXPECT().Run([]string{"issue", "view", "1", "--repo", "o/r", "--json", fields}).Return(gh.Result{Out: tc.body, Code: tc.readCode, Err: "offline"}).Once()
			if len(tc.edit) > 0 {
				g.EXPECT().Run(append([]string{"issue", "edit", "1", "--repo", "o/r"}, tc.edit...)).Return(gh.Result{Code: tc.editCode, Err: "offline"}).Once()
			}
			r := store.Run{Repo: "o/r", Issue: 1, Status: tc.status, PR: tc.pr, Metadata: map[string]any{store.ProjectionKey: tc.p}}
			before, _ := json.Marshal(r)
			var b bytes.Buffer
			ok := reconcile(r, []store.Run{r}, &b, g.Run)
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
	for _, name := range []string{"success", "read-failure", "list-error", "lock-error", "get-error", "unlock-error", "fence-status-during-gh", "fence-generation-during-gh", "retry-write-error", "locked-reread-runner_id", "locked-reread-machine_id", "locked-reread-terminal-cleanup", "locked-reread-manual-cancellation", "locked-reread-repair-not-due", "repair-thirty-minute-window-29", "repair-thirty-minute-window-30", "config-scope"} {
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
			case "locked-reread-manual-cancellation":
				current.ProjectionMode = store.ProjectionHeld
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
				get := s.EXPECT().ProjectionRuns(ctx, candidate).Return([]store.Run{current}, getErr).Once()
				get.NotBefore(lock)
				unlock := s.EXPECT().Unlock(ctx, candidate).Return(unlockErr).Once()
				unlock.NotBefore(get)
				if getErr == nil && !skip {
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
		s.EXPECT().ProjectionRuns(ctx, r).Return([]store.Run{fresh}, nil).Once()
		if i == 2 {
			continue
		}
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

func TestMergedRunProjectsUnfinishedSibling(t *testing.T) {
	for _, tc := range []struct {
		status, label, attention string
	}{
		{"ready", "status:ready", ""},
		{"reviewing", "status:in-progress", ""},
		{"blocked", "status:blocked", "attention:review"},
		{"pr_watching", "status:pr-open", "attention:ci-failed"},
		{"cancelled", "", ""},
	} {
		t.Run(tc.status, func(t *testing.T) {
			done := store.Run{RunID: "merged", Repo: "o/r", Issue: 1, Status: "done"}
			sibling := store.Run{RunID: "sibling", Repo: "o/r", Issue: 1, Status: tc.status}
			if tc.attention != "" {
				sibling.PR = new(8)
				sibling.Metadata = map[string]any{store.ProjectionKey: map[string]any{"attention": map[string]any{tc.attention: true}}}
			}
			github := NewMockGitHub(t)
			labels := "labels"
			if tc.status == "cancelled" {
				labels = "labels,state"
			}
			view := github.EXPECT().Run([]string{"issue", "view", "1", "--repo", "o/r", "--json", labels}).Return(gh.Result{Out: `{"state":"OPEN","labels":[{"name":"status:ready-to-merge"}]}`}).Once()
			args := []string{"issue", "edit", "1", "--repo", "o/r"}
			if tc.attention != "" {
				args = append(args, "--add-label", tc.attention)
			}
			if tc.label != "" {
				args = append(args, "--add-label", tc.label)
			}
			args = append(args, "--remove-label", "status:ready-to-merge")
			if tc.status == "cancelled" {
				view = github.EXPECT().Run([]string{"issue", "close", "1", "--repo", "o/r"}).Return(gh.Result{}).Once().NotBefore(view)
			}
			github.EXPECT().Run(args).Return(gh.Result{}).Once().NotBefore(view)
			var logs bytes.Buffer
			siblings := []store.Run{done, sibling}
			if tc.status == "blocked" {
				siblings = append(siblings, store.Run{RunID: "queued", Repo: "o/r", Issue: 1, Status: "ready"})
			}
			require.True(t, reconcile(done, siblings, &logs, github.Run), logs.String())
		})
	}
}

func TestPendingSiblingAttentionPreservesCancellationLabels(t *testing.T) {
	g := NewMockGitHub(t)
	sibling := store.Run{RunID: "active", Repo: "o/r", Issue: 1, Status: "pr_watching", PR: new(3),
		ProjectionMode: store.ProjectionPendingAttention, Metadata: map[string]any{store.ProjectionKey: map[string]any{
			"last_reconciled_attention": map[string]any{"attention:ci-failed": false},
			"attention":                 map[string]any{"attention:ci-failed": true},
		}}}
	cancelled := store.Run{RunID: "cancelled", Repo: "o/r", Issue: 1, Status: "cancelled", PR: new(4),
		ProjectionMode: store.ProjectionCancelled}
	g.EXPECT().Run([]string{"issue", "view", "1", "--repo", "o/r", "--json", "labels"}).
		Return(gh.Result{Out: `{"labels":[{"name":"status:blocked"},{"name":"attention:review"}]}`}).Once()
	g.EXPECT().Run([]string{"issue", "edit", "1", "--repo", "o/r", "--add-label", "attention:ci-failed"}).
		Return(gh.Result{}).Once()
	var out bytes.Buffer
	require.True(t, reconcile(sibling, []store.Run{sibling, cancelled}, &out, g.Run))
	require.Empty(t, out.String())
}
