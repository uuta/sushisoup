package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

// Review statements deliberately use a context independent of model deadlines
// and service signals. Cancelling an in-flight pgx query can close the session
// that owns the advisory lock, preventing the required failure transitions.
var reviewContext = context.Background()

type reviewDB interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func reviewJSONQuery(sql string) string {
	if strings.HasPrefix(strings.TrimSpace(sql), "SELECT") {
		return "SELECT row_to_json(q) FROM (" + sql + ") q"
	}
	return "WITH q AS (" + sql + ") SELECT row_to_json(q) FROM q"
}
func reviewOne(db reviewDB, sql string, args ...any) (*pyjson.Object, error) {
	return reviewOneRaw(db, reviewJSONQuery(sql), args...)
}
func reviewOneRaw(db reviewDB, sql string, args ...any) (*pyjson.Object, error) {
	raw, err := reviewRow(db, sql, args...)
	if raw == nil || err != nil {
		return nil, err
	}
	v, err := pyjson.Decode(raw)
	if err != nil {
		return nil, err
	}
	return v.(*pyjson.Object), nil
}

func reviewRow(db reviewDB, sql string, args ...any) ([]byte, error) {
	var raw []byte
	err := db.QueryRow(reviewContext, sql, args...).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return raw, err
}

func reviewTyped[T any](db reviewDB, sql string, args ...any) (*T, error) {
	return reviewTypedRaw[T](db, reviewJSONQuery(sql), args...)
}

func reviewTypedRaw[T any](db reviewDB, sql string, args ...any) (*T, error) {
	raw, err := reviewRow(db, sql, args...)
	if err != nil || raw == nil {
		return nil, err
	}
	var result T
	if err = json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func reviewAllTyped[T any](ctx context.Context, db reviewDB, sql string, args ...any) ([]*T, error) {
	rows, err := db.Query(ctx, reviewJSONQuery(sql), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]*T, 0)
	for rows.Next() {
		var row T
		if err := rows.Scan(&row); err != nil {
			return nil, err
		}
		result = append(result, &row)
	}
	return result, rows.Err()
}

func reviewAll(db reviewDB, sql string, args ...any) ([]*pyjson.Object, error) {
	return reviewAllWithContext(reviewContext, db, sql, args...)
}
func reviewAllWithContext(ctx context.Context, db reviewDB, sql string, args ...any) ([]*pyjson.Object, error) {
	rows, err := db.Query(ctx, reviewJSONQuery(sql), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []*pyjson.Object{}
	for rows.Next() {
		var raw []byte
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		v, err := pyjson.Decode(raw)
		if err != nil {
			return nil, err
		}
		result = append(result, v.(*pyjson.Object))
	}
	return result, rows.Err()
}
func reviewObject(value any) *pyjson.Object {
	object, _ := value.(*pyjson.Object)
	if object == nil {
		return pyjson.O()
	}
	return object
}
func reviewJSON(value any) (any, error) {
	if value == nil {
		return nil, nil
	}
	raw, err := pyjson.Encode(value, pyjson.Unicode)
	return string(raw), err
}
func reviewInt(value any) int64 {
	var result int64
	fmt.Sscan(pyjson.Str(value), &result)
	return result
}
func ReviewGeneration(metadata *pyjson.Object) any {
	if value, ok := metadata.Get("local_review_generation").(*big.Int); ok && value.Sign() >= 0 {
		return value
	}
	return 0
}

const reviewRunQuery = "SELECT * FROM agent_runs WHERE repository_full_name=$1 AND github_issue_number=$2"

func (s *Store) ReviewRunSnapshot(repo string, issue int) (*ReviewRunSnapshot, error) {
	return readReviewRun(reviewTyped[ReviewRunSnapshot], s.conn, repo, issue)
}

func readReviewRun[T any](read func(reviewDB, string, ...any) (*T, error), db reviewDB, repo string, issue int) (*T, error) {
	parts := strings.Split(repo, "/")
	valid := len(parts) == 2 && parts[0] != "" && parts[1] != ""
	for _, r := range repo {
		if pytext.Space(r) {
			valid = false
		}
	}
	if !valid {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "repository_full_name must be owner/name with no whitespace")
	}
	if issue <= 0 {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "github_issue_number must be a positive integer")
	}
	run, err := read(db, reviewRunQuery, repo, issue)
	if err == nil && run == nil {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassAgentRunNotFound, "agent_runs row was not found")
	}
	return run, err
}

func (s *Store) ReviewActive() ([]*ReviewRunSnapshot, error) {
	rows, err := s.conn.Query(reviewContext, reviewJSONQuery(`SELECT * FROM agent_runs WHERE status=ANY($1)
	AND metadata->>'orchestration_mode'='finite_steps' AND metadata->>'review_backend'='noninteractive' ORDER BY updated_at`),
		[]string{"claimed", "pm_started", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge"})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []*ReviewRunSnapshot
	for rows.Next() {
		var run ReviewRunSnapshot
		if err := rows.Scan(&run); err != nil {
			return nil, err
		}
		result = append(result, &run)
	}
	return result, rows.Err()
}

func (s *Store) ReviewCurrent(repo string, issue int) (*ReviewExecution, error) {
	return reviewTyped[ReviewExecution](s.conn, `SELECT e.*,r.local_review_budget_cycle,r.local_review_fix_rounds_used
	FROM review_executions e JOIN agent_runs r ON r.run_id=e.agent_run_id
	WHERE r.repository_full_name=$1 AND r.github_issue_number=$2
	AND e.generation=(r.metadata->>'local_review_generation')::bigint`, repo, issue)
}

func (s *Store) ReviewSelected(executionID string, submissionID *string) (*ReviewSelection, error) {
	return reviewTyped[ReviewSelection](s.conn, `SELECT * FROM review_workflow_selections
	WHERE review_execution_id=$1 AND candidate_submission_id=$2
	AND selected_at IS NOT NULL AND dispatched_at IS NOT NULL`, executionID, submissionID)
}
func (s *Store) ReviewAdvisoryLock() (bool, error) {
	var held bool
	err := s.conn.QueryRow(reviewContext, "SELECT pg_try_advisory_lock(hashtextextended($1,0))", "review-service:"+s.Identity.Runner+"@"+s.Identity.Machine).Scan(&held)
	return held, err
}
func (s *Store) ReviewRecover(owner string) error {
	_, err := s.conn.Exec(reviewContext, `UPDATE review_executions e
	SET state='uncertain',error_code='service_interrupted_inspect_processes',
	outcome='uncertain_writer',next_action='inspect_writer',completed_at=now()
	FROM agent_runs r WHERE r.run_id=e.agent_run_id AND r.runner_id=$1 AND r.machine_id=$2
	AND r.metadata->>'orchestration_mode'='finite_steps' AND r.metadata->>'review_backend'='noninteractive'
	AND e.state='running' AND e.owner_token<>$3`, s.Identity.Runner, s.Identity.Machine, owner)
	return err
}

type ReviewTx struct{ tx pgx.Tx }

func (s *Store) ReviewLockedSnapshot(repo string, issue int, fn func(*ReviewTx, *ReviewRunSnapshot) error) error {
	return lockReviewRun(s, repo, issue, reviewTyped[ReviewRunSnapshot], fn)
}

func lockReviewRun[T any](s *Store, repo string, issue int, read func(reviewDB, string, ...any) (*T, error), fn func(*ReviewTx, *T) error) error {
	tx, err := s.conn.Begin(reviewContext)
	if err != nil {
		return err
	}
	defer tx.Rollback(reviewContext)
	run, err := read(tx, reviewRunQuery+" FOR UPDATE", repo, issue)
	if err != nil {
		return err
	}
	if run == nil {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "agent run must already be claimed by the launcher")
	}
	if err = fn(&ReviewTx{tx}, run); err != nil {
		return err
	}
	return tx.Commit(reviewContext)
}
func (s *Store) ReviewClaim(repo string, issue int, owner string) (job *ReviewExecution, err error) {
	err = s.ReviewLockedSnapshot(repo, issue, func(tx *ReviewTx, run *ReviewRunSnapshot) error {
		if !run.Dispatchable() || run.MachineID != s.Identity.Machine || run.RunnerID != s.Identity.Runner || run.Status != "reviewing" || run.PRNumber != nil {
			return nil
		}
		var err error
		job, err = reviewTyped[ReviewExecution](tx.tx, `UPDATE review_executions SET state='running',owner_token=$1,
		started_at=COALESCE(started_at,now()),attempt_count=attempt_count+1,
		outcome=NULL,next_action=NULL,retry_not_before=NULL WHERE execution_id=$2 AND state='queued'
		AND deadline_at>now() AND (retry_not_before IS NULL OR retry_not_before<=now()) RETURNING *`, owner, run.Metadata.ExecutionID)
		return err
	})
	return
}
func (s *Store) ReviewQueueExpired(id string) error {
	_, err := s.conn.Exec(reviewContext, `UPDATE review_executions SET state='failed',error_code='`+string(reviewprotocol.CodeQueueDeadlineExceeded)+`',
	outcome='human_attention',next_action='human',completed_at=now() WHERE execution_id=$1 AND state='queued'`, id)
	return err
}

type ReviewTransition struct {
	SHA, Code, Outcome, Next, Details *string
	Artifacts                         *ReviewArtifactHashes
}

func (s *Store) ReviewTransition(id, owner, expected, state string, fields ReviewTransition) (*ReviewExecution, error) {
	if fields.Artifacts != nil && !fields.Artifacts.valid() {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "invalid review artifact hash anchor")
	}
	return reviewTyped[ReviewExecution](s.conn, `UPDATE review_executions SET state=$1,
	result_sha256=COALESCE($2,result_sha256),error_code=$3,outcome=$4,next_action=$5,
	events=events || CASE WHEN $6::jsonb IS NULL THEN '{}'::jsonb ELSE jsonb_build_object('review_artifacts',$6::jsonb) END
	|| CASE WHEN $7::text IS NULL THEN '{}'::jsonb ELSE jsonb_build_object('invalid_final_result_must_fix',$7::text) END,
	completed_at=CASE WHEN $1 IN ('completed','failed','uncertain','obsolete') THEN now() ELSE completed_at END
	WHERE execution_id=$8 AND owner_token=$9 AND state=$10 RETURNING *`, state, fields.SHA, fields.Code, fields.Outcome, fields.Next, fields.Artifacts, fields.Details, id, owner, expected)
}
func (s *Store) ReviewEvent(id, owner, key string) error {
	_, err := s.conn.Exec(reviewContext, `UPDATE review_executions SET events=events || jsonb_build_object($1::text,to_jsonb(now()))
	WHERE execution_id=$2 AND owner_token=$3`, key, id, owner)
	return err
}
func (s *Store) ReviewCallEvent(id, owner, key string, value ReviewCall) error {
	tag, err := s.conn.Exec(reviewContext, `UPDATE review_executions SET events=events || jsonb_build_object($1::text,$2::jsonb)
	WHERE execution_id=$3 AND owner_token=$4 AND state='running'`, key, value, id, owner)
	if err == nil && tag.RowsAffected() == 0 {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "review model event ownership changed")
	}
	return err
}

func ReviewTime(value any) (time.Time, error) { return time.Parse(time.RFC3339Nano, pyjson.Str(value)) }

const (
	ReviewRetryAssignmentChanged = "assignment_changed"
	ReviewRetryInputChanged      = "input_changed"
	ReviewRetryAttemptExhausted  = "attempt_exhausted"
)

func (s *Store) ReviewRetry(repo string, issue int, id, owner, code, head, sha string) (job *ReviewExecution, reason string, err error) {
	err = s.ReviewLockedSnapshot(repo, issue, func(tx *ReviewTx, run *ReviewRunSnapshot) error {
		e, err := reviewTyped[struct {
			ReviewExecution
			Now time.Time `json:"database_now"`
		}](tx.tx, "SELECT *,now() AS database_now FROM review_executions WHERE execution_id=$1 FOR UPDATE", id)
		if err != nil {
			return err
		}
		switch {
		case run.Status != "reviewing" || run.Metadata.ExecutionID == nil || *run.Metadata.ExecutionID != id || e == nil || e.Generation != run.Metadata.Generation:
			reason = ReviewRetryAssignmentChanged
		case e.HeadSHA != head || e.RequestSHA256 != sha:
			reason = ReviewRetryInputChanged
		case e.State != "running" || e.OwnerToken == nil || *e.OwnerToken != owner:
			reason = "execution_changed"
		case e.AttemptCount >= reviewprotocol.MaxExecutionAttempts:
			reason = ReviewRetryAttemptExhausted
		default:
			deadline, err := e.DeadlineAt.Time()
			if err != nil {
				return err
			}
			if !deadline.After(e.Now.Add(2 * time.Second)) {
				reason = "deadline_too_close"
			}
		}
		if reason != "" {
			if e != nil && e.State == "running" && e.OwnerToken != nil && *e.OwnerToken == owner {
				_, err = tx.tx.Exec(reviewContext, `UPDATE review_executions SET events=events || jsonb_build_object('retry_rejected',jsonb_build_object('reason',$1::text,'at',to_jsonb(now()))) WHERE execution_id=$2 AND owner_token=$3 AND state='running'`, reason, id, owner)
			}
			return err
		}
		job, err = reviewTyped[ReviewExecution](tx.tx, `UPDATE review_executions SET state='queued',owner_token=NULL,error_code=$1,
		outcome='retryable',next_action='retry',retry_not_before=now()+(2 * interval '1 second')
		WHERE execution_id=$2 AND owner_token=$3 AND state='running' RETURNING *`, code, id, owner)
		if err == nil && job == nil {
			reason = "execution_changed"
		}
		return err
	})
	return
}

func reviewMember(value any, choices ...string) bool {
	for _, s := range choices {
		if value == s {
			return true
		}
	}
	return false
}
func (s *Store) ReviewBlockFailed(repo string, issue int) (reason string, err error) {
	err = s.ReviewLockedSnapshot(repo, issue, func(tx *ReviewTx, run *ReviewRunSnapshot) error {
		if run.Status != "reviewing" {
			return nil
		}
		job, err := reviewTyped[ReviewExecution](tx.tx, "SELECT * FROM review_executions WHERE execution_id=$1", run.Metadata.ExecutionID)
		if err != nil {
			return err
		}
		if job == nil || !reviewMember(job.State, "failed", "uncertain") || job.Outcome == nil || !reviewMember(*job.Outcome, "human_attention", "uncertain_writer", "verification_required") {
			return nil
		}
		events := job.Events
		exhaustion := ""
		if events.RetryRejected.Reason == ReviewRetryAttemptExhausted {
			exhaustion = " The bounded confirmed-dead retry allowance is exhausted."
		}
		code := ReviewRetryAssignmentChanged
		if job.ErrorCode != nil && *job.ErrorCode != "" {
			code = *job.ErrorCode
		}
		reason = fmt.Sprintf("Review execution %s is %s: %s.%s Inspect its local logs and any surviving processes before human recovery; no automatic retry. See docs/noninteractive-reviews.md.", job.ExecutionID, job.State, code, exhaustion)
		if failed := events.FailedCall; failed != nil {
			reason += fmt.Sprintf(" Failed call: role=%s engine=%s model=%s effort=%s.", failed.Role, failed.Engine, failed.Model, failed.Effort)
		}
		if code == string(reviewprotocol.CodeInvalidFinalResult) && events.InvalidFinalResultMustFix != "" {
			reason += " Accepted must-fix findings: " + events.InvalidFinalResultMustFix + "."
		}
		_, err = tx.tx.Exec(reviewContext, "UPDATE agent_runs SET "+transitionAssignment("agent_runs.status", "'blocked'")+",block_reason=$1,locked_by=NULL,lease_until=NULL WHERE run_id=$2", reason, run.RunID)
		return err
	})
	return
}
func (s *Store) ReviewContinue(repo string, issue int) error {
	return s.ReviewLockedSnapshot(repo, issue, func(tx *ReviewTx, run *ReviewRunSnapshot) error {
		if run.Status != "reviewing" {
			return nil
		}
		job, err := reviewTyped[ReviewExecution](tx.tx, "SELECT * FROM review_executions WHERE execution_id=$1", run.Metadata.ExecutionID)
		if err != nil {
			return err
		}
		if job != nil && reviewMember(job.State, "completed", "failed", "obsolete") && job.Outcome != nil && *job.Outcome == "stale" {
			_, err = tx.tx.Exec(reviewContext, "UPDATE agent_runs SET "+transitionAssignment("agent_runs.status", "'engineering'")+",block_reason=NULL WHERE run_id=$1", run.RunID)
		}
		return err
	})
}

func (tx *ReviewTx) ExecutionForUpdate(id string) (*ReviewExecution, error) {
	return reviewTyped[ReviewExecution](tx.tx, "SELECT * FROM review_executions WHERE execution_id=$1 FOR UPDATE", id)
}
func (tx *ReviewTx) PublishObsolete(id string) error {
	if _, err := tx.tx.Exec(reviewContext, `UPDATE review_executions SET state='obsolete',error_code='`+ReviewRetryAssignmentChanged+`',outcome='stale',next_action='obsolete',completed_at=now() WHERE execution_id=$1`, id); err != nil {
		return err
	}
	_, err := tx.tx.Exec(reviewContext, "UPDATE review_results SET applied_at=now(),next_step='stale' WHERE execution_id=$1", id)
	return err
}
func (tx *ReviewTx) PublishComplete(id string) error {
	_, err := tx.tx.Exec(reviewContext, `UPDATE review_executions SET state='completed',completed_at=now(),events=events || jsonb_build_object('result_published',to_jsonb(now())) WHERE execution_id=$1`, id)
	return err
}

func (s *Store) ReadPMRun(repo string, issue int) (*PMRun, error) {
	return readReviewRun(func(db reviewDB, _ string, args ...any) (*PMRun, error) {
		return reviewTyped[PMRun](db, `SELECT r.*, (SELECT w.payload FROM run_events w WHERE `+rewriteForRun+`
		  ORDER BY w.event_id DESC LIMIT 1) AS local_review_rewrite
		  FROM agent_runs r WHERE r.repository_full_name=$1 AND r.github_issue_number=$2`, args...)
	}, s.conn, repo, issue)
}

func (s *Store) LockPMRun(repo string, issue int, fn func(*ReviewTx, *PMRun) error) error {
	return lockReviewRun(s, repo, issue, reviewTyped[PMRun], fn)
}
