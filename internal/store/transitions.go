package store

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
)

// runTransitions is the sole policy for run status changes. Empty means insertion.
// Phase one observes only: an unlisted transition must never be refused here.
var runTransitions = map[string][]string{
	"":               {"ready", "claimed"},                                                        // Command queues a new issue or launcher claims it directly.
	"ready":          {"claimed", "pr_open", "done"},                                              // Reclaim; a run with a PR returns to its PR stage. A merged PR completes any unfinished run.
	"claimed":        {"engineering", "blocked", "done", "cancelled"},                             // Planning finished; human attention; merge; cancellation.
	"engineering":    {"reviewing", "blocked", "done", "cancelled"},                               // Engineer submitted; human attention; merge; cancellation.
	"reviewing":      {"pr_open", "fixing", "engineering", "blocked", "done", "cancelled"},        // Clean, fixes required, or stale review; human attention; merge; cancellation.
	"fixing":         {"reviewing", "pr_open", "blocked", "done", "cancelled"},                    // Fix submitted; human attention; merge; cancellation.
	"pr_open":        {"pr_watching", "ready_to_merge", "fixing", "blocked", "done", "cancelled"}, // Watch PR; human attention; merge; cancellation.
	"pr_watching":    {"ready_to_merge", "fixing", "blocked", "done", "cancelled"},                // CI/review result; human attention; merge; cancellation.
	"ready_to_merge": {"done", "fixing", "pr_watching", "blocked", "cancelled"},                   // Merged, new feedback, CI pending again, human attention, cancellation.
	"blocked":        {"ready", "reviewing", "done", "cancelled"},                                 // Only owner resume restarts a stopped run; merge/cancellation still finish it.
	"cancelled":      {"ready"},                                                                   // Explicit owner resume only.
	"pm_started":     {"done"},                                                                    // Historical state: a merged PR completes every unfinished state.
}

func allowedRunTransition(previous, next string) bool {
	return slices.Contains(runTransitions[previous], next)
}

// transitionAssignment is the single SQL assignment builder for agent_runs.status.
// Keep each caller's exact target expression and WHERE fences. PostgreSQL observes
// the actual locked row, so concurrent updates cannot produce a stale source status.
// Slack delivery is asynchronous through workflow monitor, deduplicated by history ID.
func transitionAssignment(previous, next string) string {
	return "status = " + transitionValue(previous, next)
}
func transitionValue(previous, next string) string {
	policy, _ := json.Marshal(runTransitions)
	return "observe_run_transition(" + previous + ", " + next + ", '" + string(policy) + "'::jsonb)"
}

// RegisterRunTransitionAlerts also sees manual SQL and finished runs. The migration
// records activation time; predeployment history is audited separately, not paged.
func (s *Store) RegisterRunTransitionAlerts(ctx context.Context, repos []string) error {
	rows, err := s.conn.Query(ctx, `SELECT r.run_id::text,r.repository_full_name,r.github_issue_number,
 r.runner_id,r.machine_id,h.new_orchestration_generation::text,h.history_id,
 COALESCE(h.previous_status,''),h.new_status,COALESCE(r.source_repository,''),r.parent_branch,COALESCE(h.block_reason,'')
 FROM run_status_history h JOIN agent_runs r ON r.run_id=h.agent_run_id
 WHERE r.repository_full_name=ANY($1) AND r.runner_id=$2 AND r.machine_id=$3
 AND h.recorded_at >= (SELECT activated_at FROM run_transition_monitor)
 AND h.event_kind <> 'baseline' AND h.previous_status IS DISTINCT FROM h.new_status
 AND NOT EXISTS (SELECT 1 FROM monitor_notifications n
 WHERE n.deduplication_key=r.run_id::text || ':transition:' || h.history_id::text)
 ORDER BY h.history_id`, repos, s.Identity.Runner, s.Identity.Machine)
	if err != nil {
		return err
	}
	var alerts []MonitorNotification
	for rows.Next() {
		var n MonitorNotification
		var repo, previous, next, source, base, reason string
		var issue int
		if err := rows.Scan(&n.RunID, &repo, &issue, &n.Runner, &n.Machine, &n.Generation, &n.EpisodeID, &previous, &next, &source, &base, &reason); err != nil {
			rows.Close()
			return err
		}
		if allowedRunTransition(previous, next) {
			continue
		}
		n.Key = fmt.Sprintf("%s:transition:%d", n.RunID, n.EpisodeID)
		n.Rule = "unlisted_run_transition"
		n.Level = "warning"
		n.Threshold = 1
		task := TaskIssueURL(repo, issue)
		if !HasWritableTaskIssue(source) {
			task = fmt.Sprintf("run: %s\nsource: %s\nbase: %s\nstatus: %s\nreason: %s", n.RunID, TaskIssueURL(source, issue), base, next, reason)
		}
		n.Message = fmt.Sprintf("sushisoup unlisted run transition\n%s\n%s -> %s\nhistory_id: %d\ngeneration: %s\nObservation only; transition was allowed.", task, previous, next, n.EpisodeID, n.Generation)
		alerts = append(alerts, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, n := range alerts {
		inserted, err := s.RegisterMonitor(ctx, n)
		if err != nil {
			return err
		}
		if inserted {
			slog.Warn("unlisted run transition", "message", n.Message)
		}
	}
	return nil
}
