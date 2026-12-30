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
func validateWatcherCoordinates(repo string, issue int) error {
	match := strings.TrimSuffix(repo, "\n")
	parts := strings.Split(match, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsFunc(match, pytext.Space) {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "repository_full_name must be owner/name with no whitespace")
	}
	if issue <= 0 {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "github_issue_number must be a positive integer")
	}
	return nil
}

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
func (s *Store) watcherCurrent(repo string, issue int) (*WatcherRun, error) {
	return requireCommandRow(reviewTyped[WatcherRun](s.conn, "SELECT * FROM agent_runs WHERE repository_full_name=$1 AND github_issue_number=$2", repo, issue))
}

func (s *Store) UpdatePRFields(repo string, issue int, fields PRFields) (*WatcherRun, error) {
	if err := validateWatcherCoordinates(repo, issue); err != nil {
		return nil, err
	}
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
	current, err := requireCommandRow(reviewTyped[WatcherRun](tx, "SELECT * FROM agent_runs WHERE repository_full_name=$1 AND github_issue_number=$2 FOR UPDATE", repo, issue))
	if err != nil {
		return nil, err
	}
	if err = s.recordWatcherSession(tx, current, fields.Metadata); err != nil {
		return nil, err
	}
	guard := "AND (status <> 'blocked' OR COALESCE($2, status) IN ('blocked', 'done', 'cancelled'))"
	if len(fields.AllowedFromStatuses) > 0 {
		guard += " AND status = ANY($10)"
	}
	args := []any{fields.PRNumber, status, fields.IncrementFixRounds, fields.BlockReason, fields.ClearLease, metadata, repo, issue, nil}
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
	return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("refusing to move %s#%d to %s: its status is %s, which is not one of %s", repo, issue, pyjson.Repr(status), pyjson.Repr(current.Status), strings.Join(fields.AllowedFromStatuses, ", ")))
}

func (s *Store) MarkBlocked(repo string, issue int, reason string, metadata *WatcherMetadata, allowed []string) (*WatcherRun, error) {
	status := "blocked"
	return s.UpdatePRFields(repo, issue, PRFields{Status: &status, BlockReason: &reason, Metadata: metadata, AllowedFromStatuses: allowed, ClearLease: true})
}
func (s *Store) MarkDone(repo string, issue int, metadata *WatcherMetadata, allowed []string) (*WatcherRun, error) {
	if err := validateWatcherCoordinates(repo, issue); err != nil {
		return nil, err
	}
	ctx := context.Background()
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	row, err := reviewTyped[WatcherRun](tx, "SELECT * FROM agent_runs WHERE repository_full_name=$1 AND github_issue_number=$2 FOR UPDATE", repo, issue)
	if err != nil {
		return nil, err
	}
	if row == nil || reviewMember(row.Status, "done", "cancelled") || (len(allowed) > 0 && !reviewMember(row.Status, allowed...)) {
		if row == nil {
			return requireCommandRow(row, nil)
		}
		return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("refusing to move %s#%d to 'done': its status is %s, which is not one of %s", repo, issue, pyjson.Repr(row.Status), strings.Join(allowed, ", ")))
	}
	if err = recordMerge(tx, row.RunID, mergeRecord(metadata)); err != nil {
		return nil, err
	}
	raw, err := watcherMetadata(metadata)
	if err != nil {
		return nil, err
	}
	row, err = reviewTyped[WatcherRun](tx, fmt.Sprintf(watcherUpdateSQL, "AND status = ANY($10)"), nil, "done", false, nil, true, raw, repo, issue, nil, []string{pyjson.Str(row.Status)})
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
func (s *Store) MarkPRWatcherFixing(repo string, issue int, observed *big.Int, fields PRFields) (*WatcherRun, error) {
	if err := validateWatcherCoordinates(repo, issue); err != nil {
		return nil, err
	}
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
	row, err := reviewTyped[WatcherRun](s.conn, watcherFixingSQL, fields.IncrementFixRounds, fields.BlockReason, fields.ClearLease, metadata, repo, issue, bind, watcherFixingSources)
	if err != nil || row != nil {
		return row, err
	}
	current, err := s.watcherCurrent(repo, issue)
	if err != nil {
		return nil, err
	}
	return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("refusing PR-watcher fixing transition for %s#%d: expected recorded PR #%s in %s, found status %s and pr_number %s", repo, issue, observed.String(), strings.Join(watcherFixingSources, ", "), pyjson.Repr(current.Status), watcherPRDisplay(current.PRNumber)))
}

func (s *Store) RecordIssueLabelProjectionObservation(repo string, issue int, status string, pr int, branch, at string, observation IssueLabelProjection) (*WatcherRun, bool, error) {
	if err := validateWatcherCoordinates(repo, issue); err != nil {
		return nil, false, err
	}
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
	row, err := reviewTypedRaw[WatcherRun](s.conn, watcherProjectionSQL, fmt.Sprintf("%s#%d", repo, issue), ProjectionKey, raw, repo, issue, status, pr, branch, at)
	if err != nil {
		return nil, false, err
	}
	if row != nil {
		return row, true, nil
	}
	row, err = s.watcherCurrent(repo, issue)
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
	args := []any{observed.Repository, observed.Issue, s.Identity.Runner, s.Identity.Machine, generation, observed.Status, observed.Branch, observed.ParentBranch, observed.PRNumber}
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
            WHERE repository_full_name = $7
              AND github_issue_number = $8
              %s
              AND ($9::text IS NULL
                   OR metadata->>'review_execution_id' = $9)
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
            WHERE repository_full_name = $5
              AND github_issue_number = $6
              AND pr_number IS NOT NULL
              AND pr_number = $7
              AND status = ANY($8)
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
                hashtextextended($1, 0)
              )
            ), updated AS (
            UPDATE agent_runs
            SET metadata = jsonb_set(
              metadata,
              ARRAY[$2],
              (
                CASE
                  WHEN jsonb_typeof(metadata -> $2) = 'object'
                  THEN metadata -> $2
                  ELSE '{}'::jsonb
                END
              ) || $3::jsonb,
              true
            )
            FROM projection_lock
            WHERE repository_full_name = $4
              AND github_issue_number = $5
              AND status = $6
              AND pr_number = $7
              AND branch_name = $8
              AND COALESCE(
                    metadata #>> ARRAY[
                      $2, 'observed_at'
                    ]::text[],
                    ''
                  ) <= $9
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
 WHERE repository_full_name = $1 AND github_issue_number = $2
 AND runner_id = $3 AND machine_id = $4
 AND metadata->>'orchestration_mode' = 'finite_steps'
 AND metadata->>'review_backend' = 'noninteractive'
 AND metadata->>'orchestration_generation' = $5
 AND status = $6 AND status NOT IN ('done', 'cancelled')
 AND branch_name = $7 AND parent_branch = $8
 AND pr_number IS NOT DISTINCT FROM $9::integer
`

var watcherCompleteSQL = `UPDATE agent_runs
 SET ` + transitionAssignment("agent_runs.status", "'done'") + `, pr_number = $10, block_reason = NULL,
 locked_by = NULL, lease_until = NULL, metadata = metadata || $11::jsonb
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
 WHERE repository_full_name=$2 AND github_issue_number=$3 AND runner_id=$4 AND machine_id=$5
 AND status IN ('done','cancelled') AND herdr_workspace_id=$6
 AND metadata->>'orchestration_mode'='finite_steps' AND (NOT (metadata ? 'herdr_workspace_close') OR metadata->'herdr_workspace_close'->>'state'='mismatch') RETURNING *`,
		raw, run.Repository, run.Issue, s.Identity.Runner, s.Identity.Machine, run.WorkspaceID)
}
func (s *Store) CancelClosedIssue(run *WatcherRun) (*WatcherRun, error) {
	generation := run.Metadata.Generation
	if generation == "" {
		return nil, nil
	}
	return reviewTyped[WatcherRun](s.conn, "UPDATE agent_runs SET "+transitionAssignment("agent_runs.status", "'cancelled'")+`, block_reason=NULL,
 locked_by=NULL, lease_until=NULL, metadata=metadata || '{"cancel_reason":"issue closed while blocked"}'::jsonb
 WHERE repository_full_name=$1 AND github_issue_number=$2 AND runner_id=$3 AND machine_id=$4
 AND status='blocked' AND metadata->>'orchestration_generation'=$5
 AND metadata->>'orchestration_mode'='finite_steps' AND metadata->>'review_backend'='noninteractive'
 AND branch_name=$6 AND pr_number IS NOT DISTINCT FROM $7::integer RETURNING *`,
		run.Repository, run.Issue, s.Identity.Runner, s.Identity.Machine,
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
