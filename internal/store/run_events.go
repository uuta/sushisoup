package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func appendRunEvent(ctx context.Context, db reviewDB, runID, kind, actor, generation string, payload any) error {
	var raw []byte
	if payload != nil {
		var err error
		raw, err = pyjson.Encode(payload, pyjson.Unicode)
		if err != nil {
			return err
		}
	}
	return insertRunEvent(ctx, db, runID, kind, actor, generation, raw)
}

func appendTypedRunEvent[T any](ctx context.Context, db reviewDB, runID, kind, actor, generation string, payload T) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return insertRunEvent(ctx, db, runID, kind, actor, generation, raw)
}

// insertRunEvent owns the INSERT so events can share their caller's transaction.
func insertRunEvent(ctx context.Context, db reviewDB, runID, kind, actor, generation string, payload []byte) error {
	if _, ok := runEventKinds[kind]; !ok {
		return fmt.Errorf("unknown run event kind %q", kind)
	}
	if strings.TrimSpace(actor) == "" {
		return fmt.Errorf("run event actor is required")
	}
	_, err := db.Exec(ctx, `INSERT INTO run_events (agent_run_id,kind,actor,generation,payload)
        VALUES ($1,$2,$3,$4,$5::jsonb)`, runID, kind, actor, generation, payload)
	return err
}

type WatcherEvent interface{ watcherEventKind() string }

func (*ReadyNotification) watcherEventKind() string        { return RunEventSlackReadyToMerge }
func (*ForeignCommitObservation) watcherEventKind() string { return RunEventForeignCommitCheck }

// RunEventRecorded also reads legacy notification markers without rewriting them.
// PR numbers and ready-entry counts retain Python equality for historical JSON.
func (s *Store) RunEventRecorded(repo string, issue int, kind string, payload WatcherEvent) (bool, error) {
	run, err := s.WatcherRun(repo, issue)
	if err != nil {
		return false, err
	}
	return runEventRecorded(s.conn, run, kind, payload)
}

func runEventRecorded(db reviewDB, run *WatcherRun, kind string, payload WatcherEvent) (bool, error) {
	if _, ok := runEventKinds[kind]; !ok {
		return false, fmt.Errorf("unknown run event kind %q", kind)
	}
	if kind != payload.watcherEventKind() {
		return false, fmt.Errorf("unexpected watcher event payload for %q", kind)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}
	expected, err := pyjson.Decode(raw)
	if err != nil {
		return false, err
	}

	// Decode at the JSONB boundary to keep historical Python numeric equality,
	// including exact integer precision and the complete payload comparison.
	events, err := db.Query(reviewContext, `SELECT metadata->$2::text FROM agent_runs WHERE run_id=$1
  UNION ALL SELECT payload FROM run_events WHERE agent_run_id=$1 AND kind=$2`, run.RunID, kind)
	if err != nil {
		return false, err
	}
	defer events.Close()
	for events.Next() {
		var raw []byte
		if err := events.Scan(&raw); err != nil {
			return false, err
		}
		if raw == nil {
			continue
		}
		value, err := pyjson.Decode(raw)
		if err != nil {
			return false, err
		}
		if pyjson.Equal(value, expected) {
			return true, nil
		}
	}
	return false, events.Err()
}

// RecordRunNotification serializes records for the same run. Ready-to-merge
// records only after a successful send.
func (s *Store) RecordRunNotification(repo string, issue int, kind string, payload WatcherEvent) (recorded bool, err error) {
	err = lockReviewRun(s, repo, issue, reviewTyped[WatcherRun], func(tx *ReviewTx, run *WatcherRun) error {
		exists, err := runEventRecorded(tx.tx, run, kind, payload)
		if err != nil || exists {
			return err
		}
		err = appendTypedRunEvent(reviewContext, tx.tx, run.RunID, kind, runEventKinds[kind], run.Metadata.Generation, payload)
		recorded = err == nil
		return err
	})
	return recorded && err == nil, err
}

// ForeignCommitCheck returns the newest foreign-commit check for one PR
// number/head/base, and the latest resume after it when no other coordinate
// was checked since that resume. The first coordinate checked after a resume
// is the one the owner resumed; the watcher records that confirmation on the
// coordinate's own check, so other coordinates never inherit it.
func (s *Store) ForeignCommitCheck(repo string, issue, pr int, head, base string) (*ForeignCommitObservation, string, error) {
	if err := validateWatcherCoordinates(repo, issue); err != nil {
		return nil, "", err
	}
	row, err := reviewTyped[struct {
		Payload  ForeignCommitObservation `json:"payload"`
		ResumeID string                   `json:"resume_event_id"`
	}](s.conn, `SELECT c.payload, CASE WHEN l.resume_id > c.event_id AND NOT EXISTS (
   SELECT 1 FROM run_events o WHERE o.agent_run_id=c.agent_run_id AND o.kind=$7 AND o.event_id>l.resume_id
    AND (o.payload->>'pr_number', o.payload->>'head_sha', o.payload->>'base_branch') IS DISTINCT FROM ($3::text, $4::text, $5::text))
  THEN l.resume_id::text END AS resume_event_id
 FROM (SELECT e.agent_run_id, e.event_id, e.payload FROM run_events e JOIN agent_runs a ON a.run_id=e.agent_run_id
  WHERE a.repository_full_name=$1 AND a.github_issue_number=$2 AND e.kind=$7
   AND e.payload->>'pr_number'=$3 AND e.payload->>'head_sha'=$4 AND e.payload->>'base_branch'=$5
  ORDER BY e.event_id DESC LIMIT 1) c
 CROSS JOIN LATERAL (SELECT max(r.event_id) AS resume_id FROM run_events r WHERE r.agent_run_id=c.agent_run_id AND r.kind=$6) l`,
		repo, issue, strconv.Itoa(pr), head, base, RunEventResumed, RunEventForeignCommitCheck)
	if err != nil || row == nil {
		return nil, "", err
	}
	return &row.Payload, row.ResumeID, nil
}

// ReserveObservation consumes the run's single observation slot. It returns the
// earliest submitted Engineer observation with its submission, or nil when the
// run has none, has already used its slot, or moved to another generation. The
// event commits before the one GitHub write, so a failed or uncertain write is
// never replayed and a later observation in the same run is discarded.
func (s *Store) reserveObservation(repo string, issue int, generation string) (reserved *pyjson.Object, err error) {
	err = s.finiteLocked(repo, issue, func(tx *ReviewTx, run *pyjson.Object) error {
		if reviewObject(run.Get("metadata")).Get("orchestration_generation") != generation {
			return nil
		}
		row, err := reviewOne(tx.tx, `SELECT s.submission_id, s.details->'observation' AS observation FROM engineer_submissions s
 WHERE s.agent_run_id=$1 AND jsonb_typeof(s.details->'observation')='object'
  AND NOT EXISTS (SELECT 1 FROM run_events e WHERE e.agent_run_id=s.agent_run_id AND e.kind=$2)
 ORDER BY s.submitted_at, s.submission_id LIMIT 1`, run.Get("run_id"), RunEventObservationFiled)
		if err != nil || row == nil {
			return err
		}
		if err = appendRunEvent(reviewContext, tx.tx, pyjson.Str(run.Get("run_id")), RunEventObservationFiled, runEventKinds[RunEventObservationFiled], generation, row); err != nil {
			return err
		}
		reserved = row
		return nil
	})
	return
}

// recordEngineerSession runs under the caller's run lock and authorization fences.
// Only the latest ID matters: A -> B -> A records all three observations.
func recordEngineerSession(db reviewDB, run *pyjson.Object, engine, stepID, sessionID string) error {
	return recordEngineerSessionEvent(db, pyjson.Str(run.Get("run_id")),
		pyjson.Str(reviewObject(run.Get("metadata")).Get("orchestration_generation")), engine, stepID, sessionID)
}

func recordEngineerSessionEvent(db reviewDB, runID, generation, engine, stepID, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	last, err := reviewTyped[struct {
		SessionID string `json:"session_id"`
	}](db, `SELECT payload->>'session_id' AS session_id FROM run_events
  WHERE agent_run_id=$1 AND kind=$2 ORDER BY recorded_at DESC,event_id DESC LIMIT 1`, runID, RunEventEngineerSessionObserved)
	if err != nil || (last != nil && last.SessionID == sessionID) {
		return err
	}
	return appendTypedRunEvent(reviewContext, db, runID, RunEventEngineerSessionObserved,
		runEventKinds[RunEventEngineerSessionObserved], generation, struct {
			Engine    string `json:"engine"`
			SessionID string `json:"session_id"`
			StepID    string `json:"step_execution_id"`
		}{engine, sessionID, stepID})
}

// EngineerSessionObservation binds an optional CLI session to the identity and
// recorded engine used for the external read.
type EngineerSessionObservation struct {
	Identity          herdr.SessionIdentity
	Engine, SessionID string
}

func (o *EngineerSessionObservation) matches(run *pyjson.Object) bool {
	if o == nil || o.Engine != RecordedPolicy(run, "engineer", "engineer_")[0] {
		return false
	}
	id := o.Identity
	for key, value := range map[string]string{
		"session": id.Session, "workspace_id": id.WorkspaceID, "pane_id": id.PaneID,
		"agent_name": id.AgentName, "terminal_id": id.TerminalID,
	} {
		if value == "" || run.Get("herdr_"+key) != value {
			return false
		}
	}
	return true
}

func (s *Store) ReserveObservation(repo string, issue int, generation string) (*ReservedObservation, error) {
	return convertRow[ReservedObservation](s.reserveObservation(repo, issue, generation))
}
