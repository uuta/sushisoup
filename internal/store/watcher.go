package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// PRFields contains the watcher's optional updates. A nil status/PR preserves
// that column; a nil BlockReason clears it, following update_pr_fields.
type PRFields struct {
	PRNumber            *int
	Status              *string
	IncrementFixRounds  bool
	BlockReason         *string
	Metadata            *WatcherMetadata
	AllowedFromStatuses []string
	ClearLease          bool
}

var watcherStatuses = []string{"ready", "claimed", "pm_started", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge", "blocked", "done", "cancelled"}
var watcherFixingSources = []string{"pr_open", "pr_watching", "ready_to_merge"}

// Python _REPOSITORY_RE uses $, which also matches before a final newline.
// Validate the match without stripping or changing the value used by SQL.

func watcherMetadata(metadata *WatcherMetadata) ([]byte, error) {
	if metadata == nil {
		return []byte("{}"), nil
	}
	patch := *metadata
	if patch.Delivery != nil {
		receipt := *patch.Delivery
		receipt.SessionID = ""
		patch.Delivery = &receipt
	}
	return json.Marshal(patch)
}

// watcherCurrent uses the already validated coordinates verbatim, including a final newline.
func (s *Store) watcherCurrent(runID string) (*WatcherRun, error) {
	return requireCommandRow(reviewTyped[WatcherRun](s.conn, "SELECT * FROM agent_runs WHERE run_id=$1", runID))
}

func (s *Store) UpdatePRFields(runID string, fields PRFields) (*WatcherRun, error) {
	if fields.PRNumber != nil && *fields.PRNumber <= 0 {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "pr_number must be positive when set")
	}
	var status any
	if fields.Status != nil {
		status = *fields.Status
		if !reviewMember(status, watcherStatuses...) {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "status must be one of: "+strings.Join(watcherStatuses, ", "))
		}
	}
	if status == "fixing" {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "update_pr_fields cannot enter fixing; use the dedicated local-review or PR-watcher transition")
	}
	metadata, err := watcherMetadata(fields.Metadata)
	if err != nil {
		return nil, err
	}
	if status == "blocked" && (fields.BlockReason == nil || pytext.Strip(*fields.BlockReason) == "") {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "block_reason is required when status is blocked")
	}
	ctx := context.Background()
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	current, err := requireCommandRow(reviewTyped[WatcherRun](tx, "SELECT * FROM agent_runs WHERE run_id=$1 FOR UPDATE", runID))
	if err != nil {
		return nil, err
	}
	if err = s.recordWatcherSession(tx, current, fields.Metadata); err != nil {
		return nil, err
	}
	guard := "AND (status <> 'blocked' OR COALESCE($2, status) IN ('blocked', 'done', 'cancelled'))"
	if len(fields.AllowedFromStatuses) > 0 {
		guard += " AND status = ANY($9)"
	}
	args := []any{fields.PRNumber, status, fields.IncrementFixRounds, fields.BlockReason, fields.ClearLease, metadata, runID, nil}
	if len(fields.AllowedFromStatuses) > 0 {
		args = append(args, fields.AllowedFromStatuses)
	}
	row, err := reviewTyped[WatcherRun](tx, fmt.Sprintf(watcherUpdateSQL, guard), args...)
	if err != nil {
		return nil, err
	}
	if row != nil {
		if err = tx.Commit(ctx); err != nil {
			return nil, err
		}
		return row, nil
	}
	return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("refusing to move %s#%d to %s: its status is %s, which is not one of %s", current.Repository, current.Issue, pyjson.Repr(status), pyjson.Repr(current.Status), strings.Join(fields.AllowedFromStatuses, ", ")))
}

func (s *Store) MarkBlocked(runID string, reason string, metadata *WatcherMetadata, allowed []string) (*WatcherRun, error) {
	status := "blocked"
	return s.UpdatePRFields(runID, PRFields{Status: &status, BlockReason: &reason, Metadata: metadata, AllowedFromStatuses: allowed, ClearLease: true})
}
func (s *Store) MarkDone(runID string, metadata *WatcherMetadata, allowed []string) (*WatcherRun, error) {
	ctx := context.Background()
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	row, err := reviewTyped[WatcherRun](tx, "SELECT * FROM agent_runs WHERE run_id=$1 FOR UPDATE", runID)
	if err != nil {
		return nil, err
	}
	if row == nil || reviewMember(row.Status, "done", "cancelled") || (len(allowed) > 0 && !reviewMember(row.Status, allowed...)) {
		if row == nil {
			return requireCommandRow(row, nil)
		}
		return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("refusing to move %s#%d to 'done': its status is %s, which is not one of %s", row.Repository, row.Issue, pyjson.Repr(row.Status), strings.Join(allowed, ", ")))
	}
	if err = recordMerge(tx, row.RunID, mergeRecord(metadata)); err != nil {
		return nil, err
	}
	raw, err := watcherMetadata(metadata)
	if err != nil {
		return nil, err
	}
	row, err = reviewTyped[WatcherRun](tx, fmt.Sprintf(watcherUpdateSQL, "AND status = ANY($9)"), nil, "done", false, nil, true, raw, runID, nil, []string{pyjson.Str(row.Status)})
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return row, nil
}

// observed is dynamic to preserve the explicit Python bool/non-integer refusal.
func watcherPositiveInteger(observed any) bool {
	switch n := observed.(type) {
	case int:
		return n > 0
	case int64:
		return n > 0
	case *big.Int:
		return n != nil && n.Sign() > 0
	}
	return false
}
func (s *Store) MarkPRWatcherFixing(runID string, observed *big.Int, fields PRFields) (*WatcherRun, error) {
	if observed == nil || observed.Sign() <= 0 {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "observed_pr_number must be a positive integer")
	}
	// Decoded Python integers use big.Int; pgx accepts native int64 binds.
	var bind any = observed.String()
	if observed.IsInt64() {
		bind = observed.Int64()
	}
	metadata, err := watcherMetadata(fields.Metadata)
	if err != nil {
		return nil, err
	}
	row, err := reviewTyped[WatcherRun](s.conn, watcherFixingSQL, fields.IncrementFixRounds, fields.BlockReason, fields.ClearLease, metadata, runID, bind, watcherFixingSources)
	if err != nil || row != nil {
		return row, err
	}
	current, err := s.watcherCurrent(runID)
	if err != nil {
		return nil, err
	}
	return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("refusing PR-watcher fixing transition for %s#%d: expected recorded PR #%s in %s, found status %s and pr_number %s", current.Repository, current.Issue, observed.String(), strings.Join(watcherFixingSources, ", "), pyjson.Repr(current.Status), watcherPRDisplay(current.PRNumber)))
}

func (s *Store) RecordIssueLabelProjectionObservation(runID string, status string, pr int, branch, at string, observation IssueLabelProjection) (*WatcherRun, bool, error) {
	if !reviewMember(status, watcherStatuses...) {
		return nil, false, reviewprotocol.NewError(reviewprotocol.ClassValueError, "invalid expected_status: "+pyjson.Repr(status))
	}
	if pr <= 0 {
		return nil, false, reviewprotocol.NewError(reviewprotocol.ClassValueError, "expected_pr_number must be positive")
	}
	if branch == "" || strings.ContainsFunc(branch, pytext.Space) {
		return nil, false, reviewprotocol.NewError(reviewprotocol.ClassValueError, "expected_head_branch must be non-empty without whitespace")
	}
	raw, err := json.Marshal(observation)
	if err != nil {
		return nil, false, err
	}
	row, err := reviewTypedRaw[WatcherRun](s.conn, watcherProjectionSQL, ProjectionKey, raw, runID, status, pr, branch, at)
	if err != nil {
		return nil, false, err
	}
	if row != nil {
		return row, true, nil
	}
	row, err = s.watcherCurrent(runID)
	return row, false, err
}
func (s *Store) ListPRWatchRuns() ([]*WatcherRun, error) {
	return reviewAllTyped[WatcherRun](reviewContext, s.conn, watcherListSQL)
}
func (s *Store) ListMergeReconciliationRuns() ([]*WatcherRun, error) {
	statuses := []string{}
	for _, status := range append(append([]string{}, commandActive...), "blocked") {
		if !reviewMember(status, watcherFixingSources...) {
			statuses = append(statuses, status)
		}
	}
	return reviewAllTyped[WatcherRun](reviewContext, s.conn, watcherMergeListSQL, statuses, s.Identity.Runner, s.Identity.Machine)
}
func (s *Store) CompleteObservedMerge(observed *WatcherRun, pr int, evidence *MergeObservation) (*WatcherRun, error) {
	if pr <= 0 {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "github_issue_number must be a positive integer")
	}
	generation := observed.Metadata.Generation
	if generation == "" {
		return nil, nil
	}
	raw, err := watcherMetadata(&WatcherMetadata{ExternalMerge: evidence})
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	// Lock and verify the exact completion predicate before recording evidence.
	args := []any{observed.RunID, s.Identity.Runner, s.Identity.Machine, generation, observed.Status, observed.Branch, observed.ParentBranch, observed.PRNumber}
	lockSQL := "SELECT * FROM agent_runs " + watcherCompletePredicate + " FOR UPDATE"
	row, err := reviewTyped[WatcherRun](tx, lockSQL, args...)
	if err != nil || row == nil {
		return row, err
	}
	if err = recordMerge(tx, row.RunID, evidence); err != nil {
		return nil, err
	}
	row, err = reviewTyped[WatcherRun](tx, watcherCompleteSQL, append(args, pr, raw)...)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return row, nil
}

var watcherUpdateSQL = `
            UPDATE agent_runs
            SET pr_number = COALESCE($1, pr_number),
                ` + transitionAssignment("agent_runs.status", "COALESCE($2, status)") + `,
                pr_review_fix_rounds = pr_review_fix_rounds
                    + CASE WHEN $3 THEN 1 ELSE 0 END,
                block_reason = $4,
                locked_by = CASE WHEN $5 THEN NULL ELSE locked_by END,
                lease_until = CASE WHEN $5 THEN NULL ELSE lease_until END,
                metadata = metadata || $6::jsonb
            WHERE run_id=$7
              %s
              AND ($8::text IS NULL
                   OR metadata->>'review_execution_id' = $8)
            RETURNING *
        `

var watcherFixingSQL = `
            UPDATE agent_runs
            SET ` + transitionAssignment("agent_runs.status", "'fixing'") + `,
                pr_review_fix_rounds = pr_review_fix_rounds
                    + CASE WHEN $1 THEN 1 ELSE 0 END,
                block_reason = $2,
                locked_by = CASE WHEN $3 THEN NULL ELSE locked_by END,
                lease_until = CASE WHEN $3 THEN NULL ELSE lease_until END,
                metadata = metadata || $4::jsonb
            WHERE run_id=$5
              AND pr_number IS NOT NULL
              AND pr_number = $6
              AND status = ANY($7)
              -- Re-check the durable receipt in this atomic claim, not just
              -- the watcher's snapshot: an operator may have re-armed a run
              -- while a stale observer was waiting on GitHub.
              AND COALESCE(metadata->'pr_watcher_delivery'->>'state', '')
                    NOT IN ('pending', 'uncertain')
            RETURNING *
        `

const watcherProjectionSQL = `
            WITH projection_lock AS MATERIALIZED (
              SELECT pg_advisory_xact_lock(
                hashtextextended(repository_full_name || '#' || github_issue_number, 0)
              ) FROM agent_runs WHERE run_id=$3
            ), updated AS (
            UPDATE agent_runs
            SET metadata = jsonb_set(
              metadata,
              ARRAY[$1],
              (
                CASE
                  WHEN jsonb_typeof(metadata -> $1) = 'object'
                  THEN metadata -> $1
                  ELSE '{}'::jsonb
                END
              ) || $2::jsonb,
              true
            )
            FROM projection_lock
            WHERE run_id=$3
              AND status = $4
              AND pr_number = $5
              AND branch_name = $6
              AND COALESCE(
                    metadata #>> ARRAY[
                      $1, 'observed_at'
                    ]::text[],
                    ''
                  ) <= $7
            RETURNING agent_runs.*, EXISTS(SELECT 1 FROM work_records w WHERE w.agent_run_id=agent_runs.run_id) AS has_work_record
            )
            SELECT row_to_json(updated) FROM updated
        `

const watcherListSQL = `
            SELECT agent_runs.*, CASE WHEN EXISTS (` + enqueueEventSQL + `) THEN (` + firstClaimSQL + `) END AS first_claim_at, EXISTS(SELECT 1 FROM work_records w WHERE w.agent_run_id=agent_runs.run_id) AS has_work_record
            FROM agent_runs
            WHERE (status IN ('pr_open', 'pr_watching', 'ready_to_merge')
                   OR (status='blocked' AND block_reason=metadata->>'pr_review_fix_limit_reason'))
              AND pr_number IS NOT NULL
              AND metadata->>'orchestration_mode' = 'finite_steps'
            ORDER BY updated_at ASC
        `

const watcherMergeListSQL = `
            SELECT agent_runs.*, EXISTS(SELECT 1 FROM work_records w WHERE w.agent_run_id=agent_runs.run_id) AS has_work_record FROM agent_runs
            WHERE status = ANY($1)
              AND runner_id = $2 AND machine_id = $3
              AND metadata->>'orchestration_mode' = 'finite_steps'
              AND metadata->>'review_backend' = 'noninteractive'
            ORDER BY updated_at ASC
        `

const watcherCompletePredicate = `
 WHERE run_id=$1
 AND runner_id = $2 AND machine_id = $3
 AND metadata->>'orchestration_mode' = 'finite_steps'
 AND metadata->>'review_backend' = 'noninteractive'
 AND metadata->>'orchestration_generation' = $4
 AND status = $5 AND status NOT IN ('done', 'cancelled')
 AND branch_name = $6 AND parent_branch = $7
 AND pr_number IS NOT DISTINCT FROM $8::integer
`

var watcherCompleteSQL = `UPDATE agent_runs
 SET ` + transitionAssignment("agent_runs.status", "'done'") + `, pr_number = $9, block_reason = NULL,
 locked_by = NULL, lease_until = NULL, metadata = metadata || $10::jsonb
` + watcherCompletePredicate + ` RETURNING *`

func (s *Store) ListFinishedWorkspaceRuns() ([]*WatcherRun, error) {
	return reviewAllTyped[WatcherRun](reviewContext, s.conn, `SELECT * FROM agent_runs WHERE status IN ('done','cancelled')
 AND runner_id=$1 AND machine_id=$2 AND metadata->>'orchestration_mode'='finite_steps'
 AND herdr_workspace_id IS NOT NULL AND (NOT (metadata ? 'herdr_workspace_close') OR metadata->'herdr_workspace_close'->>'state'='mismatch') ORDER BY updated_at`, s.Identity.Runner, s.Identity.Machine)
}
func (s *Store) RecordWorkspaceClose(run *WatcherRun, marker WorkspaceClose) (*WatcherRun, error) {
	raw, err := watcherMetadata(&WatcherMetadata{WorkspaceClose: &marker})
	if err != nil {
		return nil, err
	}
	return reviewTyped[WatcherRun](s.conn, `UPDATE agent_runs SET metadata=metadata || $1::jsonb
 WHERE run_id=$2 AND runner_id=$3 AND machine_id=$4
 AND status IN ('done','cancelled') AND herdr_workspace_id=$5
 AND metadata->>'orchestration_mode'='finite_steps' AND (NOT (metadata ? 'herdr_workspace_close') OR metadata->'herdr_workspace_close'->>'state'='mismatch') RETURNING *`,
		raw, run.RunID, s.Identity.Runner, s.Identity.Machine, run.WorkspaceID)
}
func (s *Store) CancelClosedIssue(run *WatcherRun) (*WatcherRun, error) {
	generation := run.Metadata.Generation
	if generation == "" {
		return nil, nil
	}
	return reviewTyped[WatcherRun](s.conn, "UPDATE agent_runs SET "+transitionAssignment("agent_runs.status", "'cancelled'")+`, block_reason=NULL,
 locked_by=NULL, lease_until=NULL, metadata=metadata || '{"cancel_reason":"issue closed while blocked"}'::jsonb
 WHERE run_id=$1 AND runner_id=$2 AND machine_id=$3
 AND status='blocked' AND metadata->>'orchestration_generation'=$4
 AND metadata->>'orchestration_mode'='finite_steps' AND metadata->>'review_backend'='noninteractive'
 AND branch_name=$5 AND pr_number IS NOT DISTINCT FROM $6::integer RETURNING *`,
		run.RunID, s.Identity.Runner, s.Identity.Machine,
		generation, run.Branch, run.PRNumber)
}

// recordWatcherSession checks the pending delivery under the run lock. The
// receipt and session event share UpdatePRFields' commit, including MarkBlocked.
func (s *Store) recordWatcherSession(db reviewDB, run *WatcherRun, metadata *WatcherMetadata) error {
	if metadata == nil || metadata.Delivery == nil {
		return nil
	}
	receipt, pending := metadata.Delivery, run.Metadata.Delivery
	if receipt.State != "delivered" || sameWatcherReceipt(receipt, pending) {
		return nil
	}
	id, err := run.Binding.Identity()
	if err != nil || run.RunnerID != s.Identity.Runner || run.MachineID != s.Identity.Machine ||
		run.Metadata.Generation == "" || receipt.Generation != run.Metadata.Generation ||
		receipt.Identity == nil || !receipt.Identity.Matches(id) || run.PRNumber == nil ||
		receipt.PRNumber == nil || receipt.PRNumber.Cmp(big.NewInt(int64(*run.PRNumber))) != 0 ||
		pending == nil || (pending.State != "pending" && pending.State != "delivered") {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "PR watcher delivery authorization changed")
	}
	if receipt.Kind != pending.Kind || !slices.Equal(receipt.Keys, pending.Keys) ||
		pending.PRNumber == nil || receipt.PRNumber.Cmp(pending.PRNumber) != 0 ||
		receipt.HeadSHA != pending.HeadSHA || receipt.Generation != pending.Generation {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "PR watcher delivery receipt changed")
	}
	return recordEngineerSessionEvent(db, run.RunID, run.Metadata.Generation, run.EngineerPolicy()[0], "", receipt.SessionID)
}

func mergeRecord(metadata *WatcherMetadata) *MergeObservation {
	if metadata == nil {
		return nil
	}
	return metadata.MergeRecord
}

func watcherPRDisplay(pr *int) string {
	if pr == nil {
		return "None"
	}
	return fmt.Sprint(*pr)
}

func sameWatcherReceipt(receipt, pending *WatcherDelivery) bool {
	if pending == nil || len(receipt.saved) == 0 || len(pending.saved) == 0 {
		return false
	}
	a, aErr := pyjson.Decode(receipt.saved)
	b, bErr := pyjson.Decode(pending.saved)
	return aErr == nil && bErr == nil && pyjson.Equal(a, b)
}

// CloseMergedIssue serializes the last-run check and external close with admission and resume.
func (s *Store) CloseMergedIssue(run *WatcherRun, closeIssue func() (bool, error)) (bool, error) {
	return s.closeMergedIssue(context.Background(), run.Repository, run.Issue, closeIssue)
}

func (s *Store) closeMergedIssue(ctx context.Context, repo string, issue int, closeIssue func() (bool, error)) (bool, error) {
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if err := lockIssue(ctx, tx, repo, issue); err != nil {
		return false, err
	}
	var shouldClose bool
	err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM agent_runs"+issueRunsPredicate+
		" AND status='done') AND NOT EXISTS(SELECT 1 FROM agent_runs"+issueRunsPredicate+
		" AND status NOT IN ('done','cancelled'))", repo, issue).Scan(&shouldClose)
	if err != nil {
		return false, err
	}
	if !shouldClose {
		return true, nil
	}
	return closeIssue()
}
