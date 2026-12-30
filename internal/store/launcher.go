package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/uuta/sushisoup/internal/pyjson"
)

type LauncherRun struct {
	Run
	Parent, Branch, Worktree, Window, ID string
	LockedBy                             *string
	Lease                                *time.Time
	// ReadyEvent identifies the status:ready label-add event authorizing this claim.
	ReadyEvent string
	// FirstQueuedStart identifies a command-queued ready row with no prior claim.
	FirstQueuedStart bool
}

func (r LauncherRun) Generation() string {
	v, _ := r.Metadata["orchestration_generation"].(string)
	return v
}
func (r LauncherRun) Mode() string {
	v, _ := r.Metadata["orchestration_mode"].(string)
	if v == "" {
		return "legacy_pm"
	}
	return v
}
func scanLauncher(row pgx.Row) (r LauncherRun, e error) {
	e = row.Scan(launcherFields(&r)...)
	return
}

func launcherFields(r *LauncherRun) []any {
	return []any{&r.Repo, &r.Issue, &r.Status, &r.Runner, &r.Machine, &r.PR, &r.Metadata, &r.Parent, &r.Branch, &r.LockedBy, &r.Lease, &r.Worktree, &r.Window, &r.ID}
}

func validRepository(repo string) error {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsFunc(repo, unicode.IsSpace) {
		return errors.New("repository_full_name must be owner/name with no whitespace")
	}
	return nil
}
func (s *Store) ListClaimCandidates(ctx context.Context, repos []string) ([]LauncherRun, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	for _, r := range repos {
		if e := validRepository(r); e != nil {
			return nil, e
		}
	}
	rows, e := s.conn.Query(ctx, "SELECT "+launcherColumns+", (status='ready' AND "+runEnqueuedSQL+" AND "+firstClaimTimeSQL+" IS NULL) FROM agent_runs WHERE repository_full_name=ANY($1) ORDER BY updated_at ASC", repos)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []LauncherRun{}
	for rows.Next() {
		var r LauncherRun
		e := rows.Scan(append(launcherFields(&r), &r.FirstQueuedStart)...)
		if e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Store) ListActive(ctx context.Context) ([]LauncherRun, error) {
	rows, e := s.conn.Query(ctx, "SELECT "+launcherColumns+" FROM agent_runs WHERE status=ANY($1) ORDER BY updated_at ASC", []string{"claimed", "pm_started", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge"})
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []LauncherRun{}
	for rows.Next() {
		r, e := scanLauncher(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Store) GetLauncherRun(ctx context.Context, repo string, issue int) (LauncherRun, error) {
	if e := validRepository(repo); e != nil {
		return LauncherRun{}, e
	}
	if issue <= 0 {
		return LauncherRun{}, errors.New("github_issue_number must be a positive integer")
	}
	return scanLauncher(s.conn.QueryRow(ctx, "SELECT "+launcherColumns+" FROM agent_runs WHERE repository_full_name=$1 AND github_issue_number=$2", repo, issue))
}
func UUID() (string, error) {
	var b [16]byte
	if _, e := rand.Read(b[:]); e != nil {
		return "", e
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}
func NewClaim(repo string, issue int, parent, short string, id Identity, now time.Time) (LauncherRun, error) {
	r, err := NewQueuedRun(repo, issue, parent, short, id)
	r.Status = "claimed"
	r.LockedBy, r.Lease = claimLease(id, now)
	return r, err
}

func claimLease(id Identity, now time.Time) (*string, *time.Time) {
	owner := id.Runner + "@" + id.Machine
	lease := now.Add(900 * time.Second)
	return &owner, &lease
}

func NewQueuedRun(repo string, issue int, parent, short string, id Identity) (LauncherRun, error) {
	r := LauncherRun{Run: Run{Repo: repo, Issue: issue, Status: "ready", Runner: id.Runner, Machine: id.Machine}, Parent: parent, Branch: fmt.Sprintf("feat/%d", issue), Worktree: fmt.Sprint(issue), Window: fmt.Sprintf("%s-%d", short, issue)}
	if e := validRepository(repo); e != nil {
		return r, e
	}
	if issue <= 0 {
		return r, errors.New("github_issue_number must be a positive integer")
	}

	for _, field := range []struct{ name, value string }{{"parent_branch", parent}, {"branch_name", r.Branch}, {"runner_id", id.Runner}, {"machine_id", id.Machine}, {"tmux_window", r.Window}} {
		if strings.TrimSpace(field.value) == "" {
			return r, fmt.Errorf("%s must be non-empty", field.name)
		}
		if strings.ContainsFunc(field.value, unicode.IsSpace) {
			return r, fmt.Errorf("%s must not contain whitespace", field.name)
		}
	}
	generation, e := UUID()
	if e != nil {
		return r, e
	}
	r.Metadata = map[string]any{"engineer_terminal_backend": "herdr", "review_backend": "noninteractive", "orchestration_mode": "finite_steps", "orchestration_generation": generation}
	return r, nil
}

// AcquireClaim inserts the direct label claim. ErrNoRows means another launch won.
func (s *Store) AcquireClaim(ctx context.Context, r LauncherRun) (LauncherRun, error) {
	r.Status = "claimed"
	return insertLauncherRun(ctx, s.conn, r)
}

// EnqueueRun commits the command trigger alongside the ready row.
func (s *Store) EnqueueRun(ctx context.Context, r LauncherRun) (LauncherRun, error) {
	r.Status, r.LockedBy, r.Lease = "ready", nil, nil
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return LauncherRun{}, err
	}
	defer tx.Rollback(ctx)
	run, err := insertLauncherRun(ctx, tx, r)
	if err != nil {
		return LauncherRun{}, err
	}
	if err := appendRunEvent(ctx, tx, run.ID, RunEventEnqueued, runEventKinds[RunEventEnqueued], run.Generation(), map[string]any{}); err != nil {
		return LauncherRun{}, err
	}
	return run, tx.Commit(ctx)
}

func insertLauncherRun(ctx context.Context, db reviewDB, r LauncherRun) (LauncherRun, error) {
	return scanLauncher(db.QueryRow(ctx, insertLauncherRunSQL, pgx.NamedArgs{
		"repository_full_name": r.Repo,
		"github_issue_number":  r.Issue,
		"parent_branch":        r.Parent,
		"branch_name":          r.Branch,
		"status":               r.Status,
		"runner_id":            r.Runner,
		"machine_id":           r.Machine,
		"locked_by":            r.LockedBy,
		"lease_until":          r.Lease,
		"worktree_basename":    r.Worktree,
		"tmux_window":          r.Window,
		"ready_event":          r.ReadyEvent,
		"metadata":             r.Metadata,
	}))
}

// ClaimReady takes an observed ready row by ID. ErrNoRows means the selection
// no longer matches or the row does not have the supported execution policy.
func (s *Store) ClaimReady(ctx context.Context, observed LauncherRun, event string, id Identity, now time.Time) (LauncherRun, error) {
	generation, err := UUID()
	if err != nil {
		return LauncherRun{}, err
	}
	owner, lease := claimLease(id, now)
	return scanLauncher(s.conn.QueryRow(ctx, claimReadySQL, pgx.NamedArgs{
		"run_id": observed.ID, "observed_generation": observed.Generation(),
		"runner_id": id.Runner, "machine_id": id.Machine, "locked_by": owner, "lease_until": lease,
		"orchestration_generation": generation, "ready_event": event, "first_start": observed.FirstQueuedStart,
	}))
}

func (s *Store) QueuedFirstClaimTime(runID string) (*time.Time, error) {
	var at *time.Time
	err := s.conn.QueryRow(reviewContext, "SELECT CASE WHEN "+runEnqueuedSQL+" THEN "+firstClaimTimeSQL+" END FROM agent_runs WHERE run_id=$1", runID).Scan(&at)
	return at, err
}

// CancelClaim releases only the acquired pre-dispatch state. A resumed PR may
// already have progressed in the watcher under the same generation.
func (s *Store) CancelClaim(ctx context.Context, r LauncherRun, reason string) error {
	_, e := scanLauncher(s.conn.QueryRow(ctx, "UPDATE agent_runs SET "+transitionAssignment("agent_runs.status", "'cancelled'")+",block_reason=NULL,locked_by=NULL,lease_until=NULL,metadata=metadata||$1::jsonb WHERE repository_full_name=$2 AND github_issue_number=$3 AND metadata->>'orchestration_generation'=$4 AND status=$5 AND status IN ('claimed','pr_open') RETURNING "+launcherColumns, map[string]any{"cancel_reason": reason}, r.Repo, r.Issue, r.Generation(), r.Status))
	if errors.Is(e, pgx.ErrNoRows) {
		_, e = s.GetLauncherRun(ctx, r.Repo, r.Issue)
	}
	return e
}

// RecordTmpIgnoreWarning reserves the notice before either external delivery.
func (s *Store) RecordTmpIgnoreWarning(ctx context.Context, r LauncherRun, at time.Time) (bool, error) {
	tag, err := s.conn.Exec(ctx, `UPDATE agent_runs SET metadata=metadata||$1::jsonb WHERE repository_full_name=$2 AND github_issue_number=$3 AND metadata->>'orchestration_generation'=$4 AND NOT (metadata ? 'tmp_ignore_warning')`, map[string]any{"tmp_ignore_warning": map[string]any{"at": PythonTimestamp(at)}}, r.Repo, r.Issue, r.Generation())
	return tag.RowsAffected() == 1, err
}

// CanonicalBytes keeps the launcher's seam on the shared Python-compatible
// encoder, preserving arbitrary-precision integers and floating-point type.
func CanonicalBytes(input map[string]any) ([]byte, error) {
	return pyjson.Encode(input, pyjson.Canonical)
}

const DefaultPMEngine = "codex"
const DefaultPMModel = "gpt-6.1-sol"
const DefaultPMEffort = "low"
const DefaultPMChallengerEngine = "claude"
const DefaultPMChallengerModel = "claude-opus-5-5"
const DefaultPMChallengerEffort = "medium"

func (s *Store) EnqueuePlanning(ctx context.Context, expected LauncherRun, input map[string]any) error {
	input = maps.Clone(input)
	if input == nil {
		input = make(map[string]any)
	}
	delete(input, "challenger_policy")
	tx, e := s.conn.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	r, e := scanLauncher(tx.QueryRow(ctx, "SELECT "+launcherColumns+" FROM agent_runs WHERE repository_full_name=$1 AND github_issue_number=$2 FOR UPDATE", expected.Repo, expected.Issue))
	if e != nil {
		return e
	}
	if r.Mode() != "finite_steps" {
		return errors.New("refusing to mix legacy and finite orchestration")
	}
	if r.Runner != s.Identity.Runner || r.Machine != s.Identity.Machine {
		return errors.New("finite orchestration run belongs to another runner")
	}
	generation := r.Generation()
	if generation != expected.Generation() {
		return errors.New("superseded launcher orchestration generation cannot enqueue planning")
	}
	old, e := tx.Query(ctx, "SELECT * FROM pm_step_executions WHERE agent_run_id=$1 AND step_kind='planning' AND run_generation<>$2::uuid AND process_pid IS NOT NULL AND (state IN ('running','uncertain') OR (state='failed' AND error_code='"+supersededGeneration+"')) FOR UPDATE", r.ID, generation)
	if e != nil {
		return e
	}
	blocked := old.Next()
	e = old.Err()
	old.Close()
	if e != nil {
		return e
	}
	if blocked {
		return &PlanningError{"recorded_process_ownership_unproven"}
	}
	key := "claim:" + generation
	var previousHash, previousGeneration string
	var previousPolicy []byte
	e = tx.QueryRow(ctx, `SELECT input_sha256,run_generation::text,input->'challenger_policy'
		FROM pm_step_executions WHERE agent_run_id=$1 AND step_kind='planning' AND dedupe_key=$2`,
		r.ID, key).Scan(&previousHash, &previousGeneration, &previousPolicy)
	if e == nil {
		if previousGeneration != generation {
			return errors.New("PM step belongs to a superseded run generation")
		}
		if previousPolicy != nil {
			policy, err := pyjson.Decode(previousPolicy)
			if err != nil {
				return err
			}
			input["challenger_policy"] = policy
		}
		raw, err := CanonicalBytes(input)
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", sha256.Sum256(raw)) != previousHash {
			return errors.New("PM step identity already has different input")
		}
		return tx.Commit(ctx)
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return e
	}
	if r.Status != "claimed" {
		return errors.New("planning requires the current claimed generation")
	}
	overrides, e := modelOverridesWithContext(ctx, tx)
	if e != nil {
		return e
	}
	primary := []any{DefaultPMEngine, DefaultPMModel, DefaultPMEffort}
	if configured, ok := overrides.Get("pm").([]any); ok {
		primary = configured
	}
	challenger := []any{DefaultPMChallengerEngine, DefaultPMChallengerModel, DefaultPMChallengerEffort}
	if configured, ok := overrides.Get("pm.challenger").([]any); ok {
		challenger = configured
	}
	if challenger[0] != primary[0] || challenger[1] != primary[1] {
		input["challenger_policy"] = challenger
	}
	raw, e := CanonicalBytes(input)
	if e != nil {
		return e
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(raw))
	stepID, e := UUID()
	if e != nil {
		return e
	}
	_, e = tx.Exec(ctx, `INSERT INTO pm_step_executions
		(step_execution_id,agent_run_id,run_generation,step_kind,dedupe_key,input_sha256,input,state,deadline_at,engine,model,effort)
		VALUES ($1,$2,$3,'planning',$4,$5,$6::jsonb,'queued',$7,$8,$9,$10)`,
		stepID, r.ID, generation, key, hash, string(raw), time.Now().Add(900*time.Second), primary[0], primary[1], primary[2])
	if e != nil {
		return e
	}
	return tx.Commit(ctx)
}

type PlanningError struct{ Code string }

func (e *PlanningError) Error() string { return e.Code }
