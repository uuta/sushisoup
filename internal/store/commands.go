package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func OpenOwner(get func(string) string) (*Store, error) {
	return openOwner(context.Background(), get)
}

func openOwner(ctx context.Context, get func(string) string) (*Store, error) {
	u := get("SUSHISOUP_DATABASE_URL")
	parsed, e := url.Parse(u)
	if pytext.Strip(u) == "" || e != nil || parsed.Scheme != "postgresql" && parsed.Scheme != "postgres" {
		return nil, &IdentityError{"SUSHISOUP_DATABASE_URL must use postgresql:// or postgres://"}
	}
	c, e := pgx.Connect(ctx, u)
	if e != nil {
		return nil, e
	}
	return &Store{conn: c}, nil
}
func validateCommandCoordinates(repo string, issue int) error {
	p := strings.Split(repo, "/")
	if len(p) != 2 || p[0] == "" || p[1] == "" || strings.ContainsFunc(repo, pytext.Space) {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "repository_full_name must be owner/name with no whitespace")
	}
	if issue <= 0 {
		return reviewprotocol.NewError(reviewprotocol.ClassValueError, "github_issue_number must be a positive integer")
	}
	return nil
}
func requireCommandRow[T any](row *T, err error) (*T, error) {
	if err == nil && row == nil {
		err = reviewprotocol.NewError(reviewprotocol.ClassAgentRunNotFound, "agent_runs row was not found")
	}
	return row, err
}
func (s *Store) CommandMergeMetadata(repo string, issue int, metadata *pyjson.Object) error {
	if err := validateCommandCoordinates(repo, issue); err != nil {
		return err
	}
	raw, err := reviewJSON(metadata)
	if err != nil {
		return err
	}
	_, err = requireCommandRow(reviewOne(s.conn, `UPDATE agent_runs SET metadata=metadata || $1::jsonb WHERE repository_full_name=$2 AND github_issue_number=$3 RETURNING *`, raw, repo, issue))
	return err
}
func (s *Store) commandMarkBlocked(repo string, issue int, reason string) (*pyjson.Object, error) {
	if err := validateCommandCoordinates(repo, issue); err != nil {
		return nil, err
	}
	if pytext.Strip(reason) == "" {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "block_reason is required when status is blocked")
	}
	allowed := []string{"claimed", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge", "blocked"}
	row, err := reviewOne(s.conn, "UPDATE agent_runs SET "+transitionAssignment("agent_runs.status", "'blocked'")+",block_reason=$1,locked_by=NULL,lease_until=NULL WHERE repository_full_name=$2 AND github_issue_number=$3 AND status=ANY($4) RETURNING *", reason, repo, issue, allowed)
	if err != nil || row != nil {
		return row, err
	}
	current, err := requireCommandRow(readReviewRun(reviewOne, s.conn, repo, issue))
	if err != nil {
		return nil, err
	}
	return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("refusing to move %s#%d to 'blocked': its status is %s, which is not one of %s", repo, issue, pytext.Repr(pyjson.Str(current.Get("status"))), strings.Join(allowed, ", ")))
}

var commandActive = []string{"claimed", "pm_started", "engineering", "reviewing", "fixing", "pr_open", "pr_watching", "ready_to_merge"}

func (s *Store) commandMarkPROpen(repo string, issue, pr int, expected any, verify ...func(gh.ResidualPR) error) (*pyjson.Object, error) {
	if err := validateCommandCoordinates(repo, issue); err != nil {
		return nil, err
	}
	if pr <= 0 {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "pr_number must be positive when set")
	}
	if expected != nil {
		// Residual issues are filed inside PR preparation. Finish an applying
		// effect through the same transaction as the PM worker so the run's
		// lifecycle fence remains in force until the preparation is complete.
		step, err := reviewOne(s.conn, `SELECT s.step_execution_id FROM pm_step_executions s
  JOIN agent_runs r ON r.run_id=s.agent_run_id JOIN review_results rr ON rr.execution_id=s.source_review_execution_id
  WHERE r.repository_full_name=$1 AND r.github_issue_number=$2
    AND r.runner_id=$3 AND r.machine_id=$4 AND s.source_review_execution_id=$5
    AND s.run_generation::text=r.metadata->>'orchestration_generation'
    AND s.step_kind='pr_preparation' AND s.effect_state='applying' AND rr.status='fix_required'`,
			repo, issue, s.Identity.Runner, s.Identity.Machine, expected)
		if err != nil {
			return nil, err
		}
		if step != nil {
			id := pyjson.Str(step.Get("step_execution_id"))
			proof, err := residualPRProof(s.conn, id)
			if err != nil {
				return nil, err
			}
			if proof == nil || proof.Number != pr || len(verify) != 1 || verify[0] == nil {
				return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "residual PR requires current GitHub verification of the recorded PR")
			}
			if err := verify[0](*proof); err != nil {
				return nil, err
			}
			if err := s.PMFinishPR(id, pr); err != nil {
				return nil, err
			}
			return readReviewRun(reviewOne, s.conn, repo, issue)
		}
	}
	allowed := []string{"reviewing", "fixing"}
	metadata := pyjson.O("pr_open", pyjson.O("pr_number", pr))
	if expected != nil {
		metadata.Set("review_execution_consumed", expected)
	}
	raw, err := reviewJSON(metadata)
	if err != nil {
		return nil, err
	}
	sql := "UPDATE agent_runs SET pr_number=COALESCE($1,pr_number)," + transitionAssignment("agent_runs.status", "'pr_open'") + ",pr_review_fix_rounds=pr_review_fix_rounds+0,block_reason=NULL,locked_by=locked_by,lease_until=lease_until,metadata=metadata || $2::jsonb WHERE repository_full_name=$3 AND github_issue_number=$4 AND status=ANY($5) AND ($6::text IS NULL OR metadata->>'review_execution_id'=$6)"
	if expected != nil {
		sql += ` AND EXISTS(SELECT 1 FROM review_executions e JOIN review_results rr USING(execution_id) JOIN agent_runs r ON r.run_id=e.agent_run_id WHERE e.execution_id=$6::uuid AND e.agent_run_id=agent_runs.run_id AND e.state='completed' AND e.generation=(agent_runs.metadata->>'local_review_generation')::bigint AND rr.status='clean' AND rr.next_step='open_pr' AND rr.applied_at IS NOT NULL)`
	} else {
		sql += ` AND pr_number IS NOT NULL`
	}
	sql += ` RETURNING *`
	if expected != nil {
		sql = `WITH advanced AS (` + sql + `), consumed AS (UPDATE review_executions SET consumed_at=COALESCE(consumed_at,now()) WHERE execution_id=$6::uuid AND EXISTS(SELECT 1 FROM advanced) RETURNING execution_id) SELECT * FROM advanced`
	}
	var row *pyjson.Object
	if expected != nil {
		row, err = reviewOneRaw(s.conn, strings.Replace(sql, ") SELECT * FROM advanced", ") SELECT row_to_json(advanced) FROM advanced", 1), pr, raw, repo, issue, allowed, expected)
	} else {
		row, err = reviewOne(s.conn, sql, pr, raw, repo, issue, allowed, expected)
	}
	if err != nil || row != nil {
		return row, err
	}
	current, err := readReviewRun(reviewOne, s.conn, repo, issue)
	if err != nil {
		return nil, err
	}
	return nil, reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("refusing to move %s#%d to 'pr_open': its status is %s, which is not one of %s", repo, issue, pytext.Repr(pyjson.Str(current.Get("status"))), strings.Join(allowed, ", ")))
}
func (s *Store) ReadCIFailures(repo string, issue int) ([]*CIFailure, error) {
	if err := validateCommandCoordinates(repo, issue); err != nil {
		return nil, err
	}
	return reviewAllTyped[CIFailure](reviewContext, s.conn, `SELECT cf.* FROM required_check_failures cf JOIN agent_runs ar ON ar.run_id=cf.agent_run_id WHERE ar.repository_full_name=$1 AND ar.github_issue_number=$2 ORDER BY cf.first_seen_at ASC,cf.failure_key ASC`, repo, issue)
}
func (s *Store) CommandClassifyCI(repo string, issue int, key, classification, summary string, refs []string, user string) (*CIFailure, error) {
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(key) {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "failure_key must be 16 lowercase hexadecimal characters")
	}
	if pytext.Strip(summary) == "" || len(refs) == 0 {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "classification requires a summary and non-empty decision refs")
	}
	for _, r := range refs {
		if pytext.Strip(r) == "" {
			return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "classification requires a summary and non-empty decision refs")
		}
	}
	if classification == "needs_user_judgment" && pytext.Strip(user) == "" {
		return nil, reviewprotocol.NewError(reviewprotocol.ClassValueError, "needs_user_judgment requires an exact user_action")
	}
	resolution := "classified"
	if classification == "obsolete" {
		resolution = "obsolete"
	} else if classification == "needs_user_judgment" {
		resolution = "blocked"
	}
	raw, err := json.Marshal(refs)
	if err != nil {
		return nil, err
	}
	var action *string
	if value := pytext.Strip(user); value != "" {
		action = &value
	}
	row, err := reviewTyped[CIFailure](s.conn, `UPDATE required_check_failures AS cf SET classification=$1,decision_summary=$2,decision_refs=$3::jsonb,user_action=$4,resolution_status=$5,resolved_at=CASE WHEN $5 IN ('obsolete','blocked') THEN now() ELSE NULL END FROM agent_runs AS ar WHERE cf.agent_run_id=ar.run_id AND ar.repository_full_name=$6 AND ar.github_issue_number=$7 AND cf.failure_key=$8 AND (cf.classification IS NULL OR cf.classification=$1) RETURNING cf.*`, classification, pytext.Strip(summary), raw, action, resolution, repo, issue, key)
	if err == nil && row == nil {
		err = reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, fmt.Sprintf("required-check failure %s was not found or already has a different classification", pytext.Repr(key)))
	}
	return row, err
}

func RoleDefaults() *pyjson.Object {
	roles := pyjson.O("engineer", []any{"codex", "gpt-6.1-sol", "medium"}, "pm", []any{DefaultPMEngine, DefaultPMModel, DefaultPMEffort},
		"pm.challenger", []any{DefaultPMChallengerEngine, DefaultPMChallengerModel, DefaultPMChallengerEffort})
	standard, _ := reviewprotocol.Specification(reviewprotocol.Standard)
	for _, f := range reviewObject(standard.Get("lenses")).Fields {
		roles.Set("review.standard."+f.Key, f.Value)
	}
	roles.Set("review.standard.manager", standard.Get("manager"))
	light, _ := reviewprotocol.Specification(reviewprotocol.Lightweight)
	roles.Set("review.lightweight.combined", reviewObject(light.Get("lenses")).Get("combined"))
	roles.Set("review.lightweight.manager", light.Get("manager"))
	return roles
}
func modelOverrides(db reviewDB) (*pyjson.Object, error) {
	return modelOverridesWithContext(reviewContext, db)
}

func modelOverridesWithContext(ctx context.Context, db reviewDB) (*pyjson.Object, error) {
	rows, err := reviewAllWithContext(ctx, db, "SELECT role,engine,model,effort FROM model_role_settings")
	if err != nil {
		return nil, err
	}
	result := pyjson.O()
	for _, r := range rows {
		result.Set(r.Get("role").(string), []any{r.Get("engine"), r.Get("model"), r.Get("effort")})
	}
	return result, nil
}
func (tx *ReviewTx) reviewOptions() (*pyjson.Object, error) {
	selected, err := modelOverrides(tx.tx)
	if err != nil {
		return nil, err
	}
	options := pyjson.O()
	for _, profile := range []string{reviewprotocol.Standard, reviewprotocol.Lightweight} {
		v, _ := reviewprotocol.Specification(profile)
		prefix := "review." + strings.Split(profile, "/")[0] + "."
		lenses := reviewObject(v.Get("lenses"))
		for _, lens := range lenses.Keys() {
			if override, ok := selected.Lookup(prefix + lens); ok {
				lenses.Set(lens, override)
			}
		}
		if override, ok := selected.Lookup(prefix + "manager"); ok {
			v.Set("manager", override)
		}
		options.Set(profile, v)
	}
	return options, nil
}
func (s *Store) ModelSettings(ctx context.Context, command string, args []string, present ...func(*ModelSettingsSnapshot) error) (result *ModelSettingsSnapshot, err error) {
	return s.modelSettings(ctx, command, args, false, present...)
}

// SetVerifiedModel registers the verified selection and sets the role atomically.
// The caller must verify model and effort against the engine's current model list.
func (s *Store) SetVerifiedModel(ctx context.Context, role, engine, model, effort string) error {
	_, err := s.modelSettings(ctx, "set", []string{role, engine, model, effort}, true)
	return err
}

func (s *Store) modelSettings(ctx context.Context, command string, args []string, register bool, present ...func(*ModelSettingsSnapshot) error) (result *ModelSettingsSnapshot, err error) {
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	switch command {
	case "show":
		selected, e := modelOverridesWithContext(ctx, tx)
		if e != nil {
			return nil, e
		}
		catalog, e := reviewAllTyped[CatalogModel](ctx, tx, "SELECT engine,model,effort FROM model_catalog ORDER BY engine,model,effort")
		if e != nil {
			return nil, e
		}
		result = &ModelSettingsSnapshot{Catalog: catalog}
		for _, f := range RoleDefaults().Fields {
			defaultModel := modelPolicy(f.Value)
			role := ModelRoleSetting{Role: f.Key, Default: defaultModel, Effective: defaultModel}
			if override := selected.Get(f.Key); override != nil {
				role.Effective = modelPolicy(override)
				role.Override = new(role.Effective)
			}
			result.Roles = append(result.Roles, role)
		}
	case "set":
		if register {
			if _, err = tx.Exec(ctx, "INSERT INTO model_catalog VALUES ($1,$2,$3) ON CONFLICT DO NOTHING", args[1], args[2], args[3]); err != nil {
				return nil, err
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO model_role_settings(role,engine,model,effort) VALUES ($1,$2,$3,$4) ON CONFLICT(role) DO UPDATE SET engine=EXCLUDED.engine,model=EXCLUDED.model,effort=EXCLUDED.effort,updated_at=now()`, args[0], args[1], args[2], args[3])
	case "reset":
		_, err = tx.Exec(ctx, "DELETE FROM model_role_settings WHERE role=$1", args[0])
	case "catalog-add":
		for _, effort := range args[2:] {
			_, err = tx.Exec(ctx, "INSERT INTO model_catalog VALUES ($1,$2,$3) ON CONFLICT DO NOTHING", args[0], args[1], effort)
			if err != nil {
				break
			}
		}
	case "catalog-remove":
		if len(args) > 2 {
			_, err = tx.Exec(ctx, "DELETE FROM model_catalog WHERE engine=$1 AND model=$2 AND effort=ANY($3)", args[0], args[1], args[2:])
		} else {
			_, err = tx.Exec(ctx, "DELETE FROM model_catalog WHERE engine=$1 AND model=$2", args[0], args[1])
		}
	}
	// Python prints show's snapshot inside the connection context, before
	// its commit (including when that commit subsequently fails).
	if err == nil && result != nil && len(present) > 0 {
		err = present[0](result)
	}

	if err != nil {
		return nil, err
	}
	return result, tx.Commit(ctx)
}

func (s *Store) CommandMarkBlocked(repo string, issue int, reason string) (*PMRun, error) {
	return convertRow[PMRun](s.commandMarkBlocked(repo, issue, reason))
}

func (s *Store) CommandMarkPROpen(repo string, issue, pr int, expected *string, verify ...func(gh.ResidualPR) error) (*PMRun, error) {
	var execution any
	if expected != nil {
		execution = *expected
	}
	return convertRow[PMRun](s.commandMarkPROpen(repo, issue, pr, execution, verify...))
}

func (tx *ReviewTx) ReviewOptions() (json.RawMessage, error) {
	options, err := tx.reviewOptions()
	if err != nil {
		return nil, err
	}
	return pyjson.Encode(options, pyjson.Unicode)
}

// ReadPMModel resolves the planner policy without a runner identity or workflow writes.
func ReadPMModel(ctx context.Context, databaseURL string) (ReviewModelPolicy, error) {
	policy := ReviewModelPolicy{Engine: DefaultPMEngine, Model: DefaultPMModel, Effort: DefaultPMEffort}
	if databaseURL == "" {
		return policy, nil
	}
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		return policy, errors.New("connect to PostgreSQL to read the PM model setting")
	}
	defer conn.Close(context.WithoutCancel(ctx))
	err = conn.QueryRow(ctx, "SELECT engine, model, effort FROM model_role_settings WHERE role = 'pm'").
		Scan(&policy.Engine, &policy.Model, &policy.Effort)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return policy, fmt.Errorf("read the PM model setting: %w", err)
	}
	return policy, nil
}
