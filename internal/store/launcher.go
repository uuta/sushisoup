package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/pyuuid"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

type ApprovedTask struct {
	Title        string  `json:"title"`
	Body         string  `json:"body"`
	OriginalBody *string `json:"original_body,omitempty"`
}

type LauncherRun struct {
	ApprovedTask *ApprovedTask
	Run
	Parent, Branch, Worktree, Window, ID string
	LockedBy                             *string
	Lease                                *time.Time
	// ReadyEvent identifies the status:ready label-add event authorizing this claim.
	ReadyEvent                       string
	CommandQueued, PreviouslyClaimed bool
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
func (r *LauncherRun) scan(row pgx.Row, extra ...any) error {
	fields := []any{&r.Repo, &r.Issue, &r.Status, &r.Runner, &r.Machine, &r.PR, &r.Metadata, &r.Parent, &r.Branch, &r.LockedBy, &r.Lease, &r.Worktree, &r.Window, &r.ID, &r.SourceRepository, &r.ApprovedTask}
	return row.Scan(append(fields, extra...)...)
}

func scanLauncher(row pgx.Row) (r LauncherRun, e error) {
	e = r.scan(row)
	return
}
func validRepository(repo string) error {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsFunc(repo, pytext.Space) {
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
	rows, e := s.conn.Query(ctx, launcherCandidateSQL, repos)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []LauncherRun{}
	for rows.Next() {
		var r LauncherRun
		if e := r.scan(rows, &r.CommandQueued, &r.PreviouslyClaimed); e != nil {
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

// RunSelection accepts one explicit run or an issue reference.
func RunSelection(id, repo string, issue int) error {
	if id != "" {
		if repo != "" || issue != 0 {
			return fmt.Errorf("use --run or --repo with --issue")
		}
		if _, err := pyuuid.Parse(id); err != nil {
			return fmt.Errorf("--run must be a UUID")
		}
		return nil
	}
	if repo == "" {
		return fmt.Errorf("--repo is required without --run")
	}
	if issue <= 0 {
		return fmt.Errorf("--issue is required without --run and must be positive")
	}
	if err := validRepository(repo); err != nil {
		return err
	}
	return nil
}

func (s *Store) ResolveRun(ctx context.Context, id, repo string, issue int) (LauncherRun, error) {
	if err := RunSelection(id, repo, issue); err != nil {
		return LauncherRun{}, reviewprotocol.NewError(reviewprotocol.ClassValueError, err.Error())
	}
	if id != "" {
		normal, _ := pyuuid.Parse(id)
		run, err := scanLauncher(s.conn.QueryRow(ctx, "SELECT "+launcherColumns+" FROM agent_runs WHERE run_id=$1", normal))
		if errors.Is(err, pgx.ErrNoRows) {
			err = reviewprotocol.NewError(reviewprotocol.ClassAgentRunNotFound, "agent_runs row was not found")
		}
		return run, err
	}
	runs, err := issueRuns(ctx, s.conn, repo, issue, "")
	if err != nil {
		return LauncherRun{}, err
	}
	switch len(runs) {
	case 0:
		return LauncherRun{}, reviewprotocol.NewError(reviewprotocol.ClassAgentRunNotFound, "agent_runs row was not found")
	case 1:
		return runs[0], nil
	default:
		return LauncherRun{}, AmbiguousRuns(repo, issue, runs)
	}
}

func AmbiguousRuns(repo string, issue int, runs []LauncherRun) error {
	choices := make([]string, 0, len(runs))
	for _, run := range runs {
		choices = append(choices, fmt.Sprintf("  %s  %s  (%s)", run.ID, run.Parent, run.Status))
	}
	return reviewprotocol.NewError(reviewprotocol.ClassValueError, fmt.Sprintf("%s#%d has several runs. Select one with --run <id>:\n%s", repo, issue, strings.Join(choices, "\n")))
}

func issueRuns(ctx context.Context, db reviewDB, repo string, issue int, source string) ([]LauncherRun, error) {
	rows, err := db.Query(ctx, "SELECT "+launcherColumns+" FROM agent_runs WHERE repository_full_name=$1 AND github_issue_number=$2 AND source_repository=$3 ORDER BY parent_branch", repo, issue, source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []LauncherRun
	for rows.Next() {
		run, err := scanLauncher(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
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
	r := LauncherRun{Run: Run{Repo: repo, Issue: issue, Status: "claimed", Runner: id.Runner, Machine: id.Machine}, Parent: parent, Branch: fmt.Sprintf("feat/%d", issue), Worktree: fmt.Sprint(issue), Window: fmt.Sprintf("%s-%d", short, issue)}
	if e := validRepository(repo); e != nil {
		return r, e
	}
	if issue <= 0 {
		return r, errors.New("github_issue_number must be a positive integer")
	}
	owner := id.Runner + "@" + id.Machine
	r.LockedBy = &owner
	lease := now.Add(900 * time.Second)
	r.Lease = &lease
	for _, field := range []struct{ name, value string }{{"parent_branch", parent}, {"branch_name", r.Branch}, {"runner_id", id.Runner}, {"machine_id", id.Machine}, {"locked_by", owner}, {"tmux_window", r.Window}} {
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

type ExistingRunError struct{ Run LauncherRun }

func (e *ExistingRunError) Error() string {
	repo := e.Run.Repo
	if !e.Run.HasWritableIssue() {
		repo = e.Run.SourceRepository
	}
	return fmt.Sprintf("run %s already exists for %s#%d (status %s)", e.Run.ID, repo, e.Run.Issue, e.Run.Status)
}

func (s *Store) AcquireClaim(ctx context.Context, r LauncherRun) (LauncherRun, error) {
	r.Status = "claimed"
	return s.createLauncherRun(ctx, r, nil)
}

func (s *Store) EnqueueRun(ctx context.Context, r LauncherRun, validate ...func(LauncherRun, []LauncherRun) error) (LauncherRun, error) {
	r.Status, r.LockedBy, r.Lease = "ready", nil, nil
	return s.createLauncherRun(ctx, r, validate)
}

func (s *Store) createLauncherRun(ctx context.Context, r LauncherRun, validate []func(LauncherRun, []LauncherRun) error) (LauncherRun, error) {
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return LauncherRun{}, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", fmt.Sprintf("%s#%d", r.Repo, r.Issue)); err != nil {
		return LauncherRun{}, err
	}
	runs, err := issueRuns(ctx, tx, r.Repo, r.Issue, r.SourceRepository)
	if err != nil {
		return LauncherRun{}, err
	}
	for _, existing := range runs {
		// A label can only create the issue's initial run.
		if r.Status == "claimed" || existing.Parent == r.Parent {
			return LauncherRun{}, &ExistingRunError{Run: existing}
		}
		if existing.Branch == r.Parent {
			return LauncherRun{}, fmt.Errorf("branch %q is a feature branch of this issue", r.Parent)
		}
	}
	r.ID, err = UUID()
	if err != nil {
		return LauncherRun{}, err
	}
	if !r.HasWritableIssue() {
		r.Branch = "feat/run-" + r.ID
		r.Worktree = "run-" + r.ID
		r.Window += "-" + r.ID
	}
	taken := func(branch, worktree string) bool {
		return slices.ContainsFunc(runs, func(other LauncherRun) bool {
			return other.Branch == branch || other.Worktree == worktree
		})
	}
	if taken(r.Branch, r.Worktree) {
		suffix := "-" + r.ID[:8]
		if taken(r.Branch+suffix, r.Worktree+suffix) {
			suffix = "-" + r.ID
		}
		r.Branch += suffix
		r.Worktree += suffix
		r.Window += suffix
	}
	for _, check := range validate {
		if err = check(r, runs); err != nil {
			return LauncherRun{}, err
		}
	}
	metadata := maps.Clone(r.Metadata)
	metadata["ready_label_event"] = r.ReadyEvent
	run, err := scanLauncher(tx.QueryRow(ctx, insertLauncherSQL, pgx.NamedArgs{
		"id": r.ID, "repo": r.Repo, "source": r.SourceRepository, "task": r.ApprovedTask, "issue": r.Issue, "parent": r.Parent, "branch": r.Branch,
		"status": r.Status, "runner": r.Runner, "machine": r.Machine, "locked_by": r.LockedBy,
		"lease_until": r.Lease, "worktree": r.Worktree, "window": r.Window, "metadata": metadata,
	}))
	if err != nil {
		return LauncherRun{}, err
	}
	if r.Status == "ready" {
		if err = appendTypedRunEvent(ctx, tx, run.ID, RunEventEnqueued, runEventKinds[RunEventEnqueued], run.Generation(), struct{}{}); err != nil {
			return LauncherRun{}, err
		}
	}
	return run, tx.Commit(ctx)
}

func (s *Store) ClaimReady(ctx context.Context, r LauncherRun, now time.Time) (LauncherRun, error) {
	reclaim := !r.CommandQueued || r.PreviouslyClaimed
	generation := r.Generation()
	if reclaim {
		var err error
		generation, err = UUID()
		if err != nil {
			return LauncherRun{}, err
		}
	}
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return LauncherRun{}, err
	}
	defer tx.Rollback(ctx)

	var path string
	if reclaim {
		// Take the old assignment under the row lock. An earlier generation's
		// path remains evidence only when the owner machine stays the same.
		err := tx.QueryRow(ctx, `SELECT `+recordedRunWorktreeSQL+` FROM agent_runs
			WHERE run_id=$1 AND metadata->>'orchestration_generation'=$2::uuid::text
			AND machine_id=$3 AND status='ready' FOR UPDATE`, r.ID, r.Generation(), s.Identity.Machine).Scan(&path)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return LauncherRun{}, err
		}
	}
	run, err := scanLauncher(tx.QueryRow(ctx, claimReadySQL, pgx.NamedArgs{
		"id": r.ID, "runner": s.Identity.Runner, "machine": s.Identity.Machine,
		"locked_by": s.Identity.Runner + "@" + s.Identity.Machine, "lease_until": now.Add(900 * time.Second),
		"generation": generation, "expected_generation": r.Generation(), "reclaim": reclaim, "ready_event": r.ReadyEvent,
	}))
	if err != nil {
		return LauncherRun{}, err
	}
	if path != "" {
		if err := appendWorktreeAssignment(ctx, tx, run, path); err != nil {
			return LauncherRun{}, err
		}
	}
	return run, tx.Commit(ctx)
}

// RecordRunWorktree commits the owned generation's intended path before the
// launcher can create or reuse the checkout.
func (s *Store) RecordRunWorktree(ctx context.Context, r LauncherRun, path string) error {
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var owned bool
	err = tx.QueryRow(ctx, `SELECT true FROM agent_runs WHERE run_id=$1 AND status=$2
		AND runner_id=$3 AND machine_id=$4 AND metadata->>'orchestration_generation'=$5 FOR UPDATE`,
		r.ID, r.Status, s.Identity.Runner, s.Identity.Machine, r.Generation()).Scan(&owned)
	if err != nil {
		return err
	}
	if err := appendWorktreeAssignment(ctx, tx, r, path); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func appendWorktreeAssignment(ctx context.Context, db reviewDB, run LauncherRun, path string) error {
	payload := struct {
		Path string `json:"path"`
	}{Path: path}
	return appendTypedRunEvent(ctx, db, run.ID, RunEventWorktreeAssigned, runEventKinds[RunEventWorktreeAssigned], run.Generation(), payload)
}

// CancelClaim releases only the acquired pre-dispatch state. A resumed PR may
// already have progressed in the watcher under the same generation.
func (s *Store) CancelClaim(ctx context.Context, r LauncherRun, reason string) error {
	_, e := scanLauncher(s.conn.QueryRow(ctx, "UPDATE agent_runs SET "+transitionAssignment("agent_runs.status", "'cancelled'")+",block_reason=NULL,locked_by=NULL,lease_until=NULL,metadata=metadata||$1::jsonb WHERE run_id=$2 AND metadata->>'orchestration_generation'=$3 AND status=$4 AND status IN ('claimed','pr_open') RETURNING "+launcherColumns, map[string]any{"cancel_reason": reason}, r.ID, r.Generation(), r.Status))
	if errors.Is(e, pgx.ErrNoRows) {
		_, e = scanLauncher(s.conn.QueryRow(ctx, "SELECT "+launcherColumns+" FROM agent_runs WHERE run_id=$1", r.ID))
	}
	return e
}

// RecordTmpIgnoreWarning reserves the notice before either external delivery.
func (s *Store) RecordTmpIgnoreWarning(ctx context.Context, r LauncherRun, at time.Time) (bool, error) {
	tag, err := s.conn.Exec(ctx, `UPDATE agent_runs SET metadata=metadata||$1::jsonb WHERE run_id=$2 AND metadata->>'orchestration_generation'=$3 AND NOT (metadata ? 'tmp_ignore_warning')`, map[string]any{"tmp_ignore_warning": map[string]any{"at": PythonTimestamp(at)}}, r.ID, r.Generation())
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
	r, e := scanLauncher(tx.QueryRow(ctx, "SELECT "+launcherColumns+" FROM agent_runs WHERE run_id=$1 FOR UPDATE", expected.ID))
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
