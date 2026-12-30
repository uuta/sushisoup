package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/slack"
)

type MonitorRun struct {
	gh.TaskSource
	Base                                string
	ID, Repo                            string
	Issue                               int
	Status, Runner, Machine, Generation string
}
type HistoryEvent struct {
	ID               int64
	At               time.Time
	Previous         *string
	Status           string
	OldGeneration    *string
	Generation, Kind string
}
type MonitorNotification struct {
	Key, RunID, Generation   string
	EpisodeID                int64
	Rule, Level              string
	Threshold                int64
	Observed                 int64
	Partial                  bool
	Message, Runner, Machine string
}

// The callback calculates each observation within the same read-only snapshot,
// including the Python behavior of aborting the pass on malformed history.
func (s *Store) MonitorObservations(ctx context.Context, repos []string, visit func(MonitorRun, []HistoryEvent, time.Time) error) error {
	if len(repos) == 0 {
		return nil
	}
	tx, err := s.conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var observed time.Time
	if err = tx.QueryRow(ctx, "SELECT clock_timestamp() AS observed_at").Scan(&observed); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT run_id::text, repository_full_name, github_issue_number, status, source_repository, parent_branch,
 runner_id, machine_id, metadata->>'orchestration_generation' AS orchestration_generation
 FROM agent_runs WHERE repository_full_name = ANY($1) AND runner_id=$2 AND machine_id=$3
 AND status NOT IN ('done', 'cancelled') ORDER BY repository_full_name, github_issue_number`, repos, s.Identity.Runner, s.Identity.Machine)
	if err != nil {
		return err
	}
	var runs []MonitorRun
	var ids []string
	for rows.Next() {
		var r MonitorRun
		var gen *string
		if err = rows.Scan(&r.ID, &r.Repo, &r.Issue, &r.Status, &r.SourceRepository, &r.Base, &r.Runner, &r.Machine, &gen); err != nil {
			rows.Close()
			return err
		}
		r.Generation = "None"
		if gen != nil {
			r.Generation = *gen
		}
		runs = append(runs, r)
		ids = append(ids, r.ID)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	history := map[string][]HistoryEvent{}
	if len(ids) > 0 {
		rows, err = tx.Query(ctx, `SELECT agent_run_id::text, history_id, recorded_at, previous_status, new_status,
 previous_orchestration_generation::text, new_orchestration_generation::text, event_kind
 FROM run_status_history WHERE agent_run_id = ANY($1::uuid[])
 ORDER BY agent_run_id, recorded_at, history_id`, ids)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			var h HistoryEvent
			if err = rows.Scan(&id, &h.ID, &h.At, &h.Previous, &h.Status, &h.OldGeneration, &h.Generation, &h.Kind); err != nil {
				rows.Close()
				return err
			}
			history[id] = append(history[id], h)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
	}
	for _, r := range runs {
		if err = visit(r, history[r.ID], observed); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Store) RegisterMonitor(ctx context.Context, n MonitorNotification) (bool, error) {
	if n.Runner != s.Identity.Runner || n.Machine != s.Identity.Machine {
		return false, errors.New("notification candidate belongs to another runner/machine")
	}
	// A single statement in autocommit has the same commit boundary as Python's
	// cursor.execute followed by conn.commit.
	var id int64
	err := s.conn.QueryRow(ctx, `INSERT INTO monitor_notifications (
 deduplication_key, agent_run_id, orchestration_generation, status_episode_id,
 rule, threshold_level, threshold_seconds, observed_seconds, partial, message, runner_id, machine_id
 ) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
 ON CONFLICT (deduplication_key) DO NOTHING RETURNING notification_id`, n.Key, n.RunID, n.Generation, n.EpisodeID, n.Rule, n.Level, n.Threshold, n.Observed, n.Partial, n.Message, n.Runner, n.Machine).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
func (s *Store) PendingMonitor(ctx context.Context, repos []string) ([]string, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `UPDATE monitor_notifications SET delivery_state='uncertain', last_error='interrupted'
 WHERE delivery_state='sending' AND last_attempted_at < now() - interval '1 minute'
 AND runner_id=$1 AND machine_id=$2`, s.Identity.Runner, s.Identity.Machine)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT n.deduplication_key, n.message FROM monitor_notifications n
 JOIN agent_runs r ON r.run_id=n.agent_run_id
 WHERE n.delivery_state = 'pending' AND n.runner_id=$1 AND n.machine_id=$2
 AND r.repository_full_name = ANY($3) ORDER BY n.created_at, n.notification_id`, s.Identity.Runner, s.Identity.Machine, repos)
	if err != nil {
		return nil, err
	}
	var keys []string
	for rows.Next() {
		var key, message string
		if err = rows.Scan(&key, &message); err != nil {
			rows.Close()
			return nil, err
		}
		keys = append(keys, key)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	err = tx.Commit(ctx)
	return keys, err
}
func (s *Store) DeliverMonitor(ctx context.Context, key, url string, post func(string, string) *slack.DeliveryError) (string, error) {
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	var message, state string
	err = tx.QueryRow(ctx, `SELECT message, delivery_state FROM monitor_notifications
 WHERE deduplication_key=$1 AND runner_id=$2 AND machine_id=$3 FOR UPDATE`, key, s.Identity.Runner, s.Identity.Machine).Scan(&message, &state)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && state != "pending") {
		return "deduplicated", tx.Commit(ctx)
	}
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `UPDATE monitor_notifications SET delivery_state='sending', attempt_count=attempt_count + 1,
 first_attempted_at=COALESCE(first_attempted_at, now()), last_attempted_at=now(), last_error=NULL
 WHERE deduplication_key=$1`, key)
	if err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	if delivery := post(url, message); delivery != nil {
		state, result := "uncertain", "uncertain"
		if delivery.Definite {
			state, result = "pending", "failed"
		}
		_, err = s.conn.Exec(ctx, `UPDATE monitor_notifications SET delivery_state=$1, last_error=$2
 WHERE deduplication_key=$3 AND delivery_state='sending' AND runner_id=$4 AND machine_id=$5`, state, delivery.Name, key, s.Identity.Runner, s.Identity.Machine)
		return result, err
	}
	tx, err = s.conn.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `UPDATE monitor_notifications SET delivery_state='delivered', delivered_at=now(), last_error=NULL
 WHERE deduplication_key=$1 AND delivery_state='sending' AND runner_id=$2 AND machine_id=$3`, key, s.Identity.Runner, s.Identity.Machine)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", errors.New("notification delivery fence was lost")
	}
	// Blocked delivery already has an episode fence; preserve it and append
	// the event in the same acknowledgment transaction (never replay sending).
	notification, err := reviewOne(tx, `SELECT agent_run_id::text, orchestration_generation::text,
        status_episode_id, rule FROM monitor_notifications WHERE deduplication_key=$1`, key)
	if err != nil {
		return "", err
	}
	if notification.Get("rule") == "blocked_transition" {
		err = appendRunEvent(ctx, tx, pyjson.Str(notification.Get("agent_run_id")), RunEventSlackBlocked,
			"workflow-monitor", pyjson.Str(notification.Get("orchestration_generation")),
			pyjson.O("history_id", notification.Get("status_episode_id")))
		if err != nil {
			return "", err
		}
	}
	return "delivered", tx.Commit(ctx)
}

// BlockedMonitorEvent is an immutable snapshot of one entry into blocked.
type BlockedMonitorEvent struct {
	Run       MonitorRun
	HistoryID int64
	Reason    string
	Source    string
	PR        *int
}

func (s *Store) BlockedMonitorEvents(ctx context.Context, repos []string) ([]BlockedMonitorEvent, error) {
	rows, err := s.conn.Query(ctx, `SELECT r.run_id::text, r.repository_full_name,
 r.github_issue_number, r.source_repository, r.parent_branch, r.runner_id, r.machine_id,
 h.new_orchestration_generation::text, h.history_id, h.block_reason, h.pr_number, COALESCE(h.block_source, '')
 FROM run_status_history h JOIN agent_runs r ON r.run_id=h.agent_run_id
 WHERE h.block_reason IS NOT NULL AND r.repository_full_name=ANY($1)
 AND r.runner_id=$2 AND r.machine_id=$3
 AND NOT EXISTS (SELECT 1 FROM monitor_notifications n
 WHERE n.deduplication_key=r.run_id::text || ':blocked:' || h.history_id::text)
 ORDER BY h.history_id`, repos, s.Identity.Runner, s.Identity.Machine)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []BlockedMonitorEvent
	for rows.Next() {
		var e BlockedMonitorEvent
		if err := rows.Scan(&e.Run.ID, &e.Run.Repo, &e.Run.Issue, &e.Run.SourceRepository, &e.Run.Base, &e.Run.Runner,
			&e.Run.Machine, &e.Run.Generation, &e.HistoryID, &e.Reason, &e.PR, &e.Source); err != nil {
			return nil, err
		}
		e.Run.Status = "blocked"
		events = append(events, e)
	}
	return events, rows.Err()
}
