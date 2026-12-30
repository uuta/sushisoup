// Package store owns all PostgreSQL access for sushisoup.
package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/uuta/sushisoup/internal/gh"
	"github.com/uuta/sushisoup/internal/pytext"
	"github.com/uuta/sushisoup/internal/runtimeenv"
)

const (
	ProjectionKey              = "github_issue_label_projection"
	ProjectionHeld             = "held"
	ProjectionCancelled        = "manual_cancelled"
	ProjectionPendingAttention = "pending_attention"
)

type Identity struct{ Runner, Machine string }
type IdentityError struct{ Reason string }

func (e *IdentityError) Error() string { return e.Reason }
func Environment(get func(string) string) (string, Identity, error) {
	var id Identity
	database := get("SUSHISOUP_DATABASE_URL")
	if strings.Contains(strings.ToLower(database), "change_me_") {
		return "", id, &IdentityError{"SUSHISOUP_DATABASE_URL still uses placeholder credentials; edit ~/.config/sushisoup/env"}
	}
	for _, key := range []string{"SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID"} {
		if pytext.Strip(get(key)) == "" {
			return "", id, &IdentityError{key + " is required and must be non-empty"}
		}
	}
	u, err := url.Parse(database)
	if err != nil || (u.Scheme != "postgresql" && u.Scheme != "postgres") {
		return "", id, &IdentityError{"SUSHISOUP_DATABASE_URL must use postgresql:// or postgres://"}
	}
	for _, key := range []string{"SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID"} {
		v := get(key)
		switch pytext.Lower(pytext.Strip(v)) {
		case "runner", "runner-id", "runner_id", "machine", "machine-id", "machine_id", "placeholder", "changeme", "change-me", "todo", "example":
			return "", id, &IdentityError{key + " must not be a placeholder identity"}
		}
	}
	return database, Identity{get("SUSHISOUP_RUNNER_ID"), get("SUSHISOUP_MACHINE_ID")}, nil
}

type Run struct {
	gh.TaskSource
	RunID                   string
	Repo                    string
	Issue                   int
	Status, Runner, Machine string
	PR                      *int
	Metadata                map[string]any
	ProjectionMode          string
}
type Store struct {
	conn     *pgx.Conn
	Identity Identity
}

func Open(ctx context.Context) (*Store, error) {
	return OpenWithLookup(ctx, os.Getenv)
}

// OpenWithEnvironment caps statements on supervised worker sessions. A
// PostgreSQL-side timeout does not close the connection or release its advisory
// locks. In particular, shutting down the CLI must not cancel a fenced write.
func OpenWithEnvironment(ctx context.Context, env runtimeenv.Environment) (*Store, error) {
	if env.CommandContext().Done() == nil {
		return OpenWithLookup(ctx, env.Get)
	}
	const timeout = 5 * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	url, id, err := Environment(env.Get)
	if err != nil {
		return nil, err
	}
	config, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	dial := config.DialFunc
	config.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &boundedConn{Conn: conn, timeout: timeout + 2*time.Second}, nil
	}
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	s := &Store{conn, id}
	if _, err := s.conn.Exec(ctx, "SELECT set_config('statement_timeout', $1, false)", strconv.FormatInt(timeout.Milliseconds(), 10)); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

const sqlStateQueryCanceled = "57014"

// StatementTimedOut reports PostgreSQL query cancellation by its statement
// deadline. The caller can still use the same session to record a disposition.
func StatementTimedOut(err error) bool {
	var postgres interface{ SQLState() string }
	return errors.As(err, &postgres) && postgres.SQLState() == sqlStateQueryCanceled
}

func OpenWithLookup(ctx context.Context, get func(string) string) (*Store, error) {
	u, id, e := Environment(get)
	if e != nil {
		return nil, e
	}
	c, e := pgx.Connect(ctx, u)
	if e != nil {
		return nil, e
	}
	return &Store{c, id}, nil
}
func (s *Store) Close() { s.conn.Close(context.Background()) }
func (s *Store) Schema(ctx context.Context) (int, bool, error) {
	var v int
	var d bool
	e := s.conn.QueryRow(ctx, "SELECT version, dirty FROM schema_migrations").Scan(&v, &d)
	return v, d, e
}
func scan(row pgx.Row, projection ...bool) (r Run, e error) {
	var metadata []byte
	fields := []any{&r.Repo, &r.Issue, &r.Status, &r.Runner, &r.Machine, &r.PR, &metadata, &r.RunID, &r.SourceRepository}
	if len(projection) > 0 && projection[0] {
		fields = append(fields, &r.ProjectionMode)
	}
	e = row.Scan(fields...)
	if e == nil {
		decoder := json.NewDecoder(bytes.NewReader(metadata))
		decoder.UseNumber()
		e = decoder.Decode(&r.Metadata)
	}
	return
}
func (s *Store) List(ctx context.Context, repos []string, issue *int, limit int) ([]Run, error) {
	if limit <= 0 {
		return nil, errors.New("limit must be a positive integer")
	}
	for _, repo := range repos {
		parts := strings.Split(repo, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsFunc(repo, unicode.IsSpace) {
			return nil, errors.New("repository_full_name must be owner/name with no whitespace")
		}
	}
	if len(repos) == 0 {
		return nil, nil
	}
	if issue != nil && *issue <= 0 {
		return nil, errors.New("github_issue_number must be a positive integer")
	}
	return s.queryProjectionRuns(ctx, listSQL, pgx.NamedArgs{"repository_full_names": repos, "github_issue_number": issue, "projection_key": ProjectionKey, "runner_id": s.Identity.Runner, "machine_id": s.Identity.Machine, "limit": limit})
}

func (s *Store) ProjectionRuns(ctx context.Context, issue Run) ([]Run, error) {
	return s.queryProjectionRuns(ctx, issueProjectionSQL, pgx.NamedArgs{"repository_full_name": issue.Repo, "github_issue_number": issue.Issue})
}

func (s *Store) queryProjectionRuns(ctx context.Context, query string, args pgx.NamedArgs) ([]Run, error) {
	rows, err := s.conn.Query(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Run, error) { return scan(row, true) })
}
func (s *Store) Get(ctx context.Context, r Run) (Run, error) {
	return scan(s.conn.QueryRow(ctx, getSQL, pgx.NamedArgs{"run_id": r.RunID}))
}
func (s *Store) Lock(ctx context.Context, r Run) error {
	_, e := s.conn.Exec(ctx, "SELECT pg_advisory_lock(hashtextextended($1, 0))", fmt.Sprintf("%s#%d", r.Repo, r.Issue))
	if e != nil {
		s.Close()
	}
	return e
}
func (s *Store) Unlock(ctx context.Context, r Run) error {
	_, e := s.conn.Exec(ctx, "SELECT pg_advisory_unlock(hashtextextended($1, 0))", fmt.Sprintf("%s#%d", r.Repo, r.Issue))
	if e != nil {
		s.Close()
	}
	return e
}
func Timestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000+00:00") }
func (s *Store) Reconciled(ctx context.Context, r Run) error {
	var attention []byte
	if r.ProjectionMode == ProjectionPendingAttention {
		// Only the candidate's pending attention was applied in this pass.
		// A fresher watcher observation must stay due.
		p, _ := r.Metadata[ProjectionKey].(map[string]any)
		var err error
		attention, err = json.Marshal(p["attention"])
		if err != nil {
			return err
		}
	}
	_, e := scan(s.conn.QueryRow(ctx, reconciledSQL, pgx.NamedArgs{
		"run_id": r.RunID, "projection_key": ProjectionKey, "reconciled_at": Timestamp(time.Now()),
		"expected_status": r.Status, "expected_generation": r.Metadata["orchestration_generation"],
		"projected_attention": attention,
	}))
	return e
}
func (s *Store) Attempted(ctx context.Context, r Run) error {
	p, _ := r.Metadata[ProjectionKey].(map[string]any)
	n := 0
	if v, ok := p["consecutive_failures"].(json.Number); ok && !strings.ContainsAny(string(v), ".eE-") {
		f, err := v.Float64()
		if err == nil {
			n = int(min(f, 6))
		}
	}
	n = min(n+1, 7)
	now := time.Now()
	_, e := scan(s.conn.QueryRow(ctx, attemptedSQL, pgx.NamedArgs{"run_id": r.RunID, "projection_key": ProjectionKey, "attempted_at": Timestamp(now), "consecutive_failures": n, "next_attempt_at": Timestamp(now.Add(time.Duration(min(1<<(n-1), 60)) * time.Second))}))
	return e
}

// PythonTimestamp matches datetime.isoformat() at microsecond precision.
func PythonTimestamp(t time.Time) string {
	t = t.UTC()
	if t.Nanosecond()/1000 == 0 {
		return t.Format("2006-01-02T15:04:05+00:00")
	}
	return t.Format("2006-01-02T15:04:05.000000+00:00")
}
