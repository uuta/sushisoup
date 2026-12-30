package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uuta/sushisoup"
)

const testDBCommand = "docker run -d --rm --name sushisoup-unit-pg-<hex> --publish 127.0.0.1::5432 -e POSTGRES_DB=sushisoup_test_admin -e POSTGRES_PASSWORD=<random> postgres:17"

var testDB struct {
	config   *pgx.ConnConfig
	admin    *pgx.Conn
	template string
	reason   string
	mu       sync.Mutex // pgx connections and CREATE DATABASE FROM TEMPLATE are serialized.
	owned    map[string]bool
}

// validateTestDB is pure: validate config before connecting, then call again
// with pg_database names before creating anything.
func validateTestDB(config *pgx.ConnConfig, databases []string) error {
	local := func(host string) bool { return host == "127.0.0.1" || host == "::1" || host == "localhost" }
	if !local(config.Host) {
		return errors.New("test DB host must be loopback")
	}
	for _, fallback := range config.Fallbacks {
		if !local(fallback.Host) {
			return errors.New("test DB fallback host must be loopback")
		}
	}
	if config.Port == 54329 || slices.ContainsFunc(config.Fallbacks, func(f *pgconn.FallbackConfig) bool { return f.Port == 54329 }) {
		return errors.New("test DB port must not be 54329")
	}
	if config.Database != "sushisoup_test_admin" {
		return errors.New("test DB database must be sushisoup_test_admin")
	}
	for _, database := range []string{"sushisoup", "u_agents"} {
		if slices.Contains(databases, database) {
			return fmt.Errorf("test DB server contains %s", database)
		}
	}
	return nil
}

func TestMain(m *testing.M) {
	for _, key := range []string{
		"SUSHISOUP_DATABASE_URL", "SUSHISOUP_RUNNER_ID", "SUSHISOUP_MACHINE_ID",
		"U_AGENTS_DATABASE_URL", "U_AGENTS_RUNNER_ID", "U_AGENTS_MACHINE_ID",
	} {
		if err := os.Setenv(key, ""); err != nil {
			panic(err)
		}
	}
	testDB.owned = make(map[string]bool)
	if err := prepareTestDB(os.Getenv("SUSHISOUP_TEST_DATABASE_URL")); err != nil {
		testDB.reason = err.Error()
	}
	code := m.Run()
	for name := range testDB.owned {
		if err := dropTestDB(name); err != nil {
			fmt.Fprintf(os.Stderr, "test DB cleanup failed for %s\n", name)
			code = 1
		}
	}
	if testDB.admin != nil {
		testDB.admin.Close(context.Background())
	}
	os.Exit(code)
}

func prepareTestDB(raw string) error {
	if raw == "" {
		return errors.New("SUSHISOUP_TEST_DATABASE_URL is unset or empty")
	}
	config, err := pgx.ParseConfig(raw)
	if err != nil {
		return errors.New("SUSHISOUP_TEST_DATABASE_URL cannot be parsed")
	}
	if err = validateTestDB(config, nil); err != nil {
		return err
	}
	u, err := url.Parse(config.ConnString())
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return errors.New("SUSHISOUP_TEST_DATABASE_URL must be a postgres URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	admin, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return errors.New("cannot connect to test DB")
	}
	testDB.config, testDB.admin = config, admin
	rows, err := admin.Query(ctx, "SELECT datname FROM pg_database")
	if err != nil {
		return errors.New("cannot inspect test DB server")
	}
	databases, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return errors.New("cannot read test DB names")
	}
	if err = validateTestDB(config, databases); err != nil {
		return err
	}
	name, err := createTestDB("")
	if err != nil {
		return err
	}
	testDB.template = name
	migrationCtx, migrationCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer migrationCancel()
	databaseURL := testDatabaseURL(config, name)
	if err := Migrate(migrationCtx, func(string) string { return databaseURL }); err != nil {
		return fmt.Errorf("cannot migrate test DB template: %w", err)
	}
	return nil
}

// Keep URL options while pinning connection operands to the validated config.
func testDatabaseURL(config *pgx.ConnConfig, name string) string {
	u, _ := url.Parse(config.ConnString())
	u.Host = net.JoinHostPort(config.Host, strconv.Itoa(int(config.Port)))
	u.User = url.UserPassword(config.User, config.Password)
	u.Path, u.RawPath = "/"+name, ""
	query := u.Query()
	query.Set("host", config.Host)
	query.Set("port", strconv.Itoa(int(config.Port)))
	query.Set("user", config.User)
	query.Set("password", config.Password)
	query.Del("database") // pgx also accepts this alias; keep one query selector.
	query.Set("dbname", name)
	u.RawQuery = query.Encode()
	return u.String()
}

func createTestDB(template string) (string, error) {
	testDB.mu.Lock()
	defer testDB.mu.Unlock()
	prefix := "sushisoup_test_"
	if template == "" {
		prefix = "sushisoup_test_tpl_"
	}
	var token [12]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", errors.New("cannot generate test DB name")
	}
	name := fmt.Sprintf("%s%x", prefix, token)
	sql := "CREATE DATABASE " + pgx.Identifier{name}.Sanitize()
	if template != "" {
		if !testDB.owned[template] {
			return "", errors.New("test DB template is not owned")
		}
		sql += " TEMPLATE " + pgx.Identifier{template}.Sanitize()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := testDB.admin.Exec(ctx, sql); err != nil {
		return "", fmt.Errorf("cannot create test DB: %w", err)
	}
	testDB.owned[name] = true
	return name, nil
}

func dropTestDB(name string) error {
	testDB.mu.Lock()
	defer testDB.mu.Unlock()
	if !testDB.owned[name] {
		return errors.New("refusing to drop unowned test DB")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := testDB.admin.Exec(ctx, "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
	if err == nil {
		delete(testDB.owned, name)
	}
	return err
}

func ownedTestDatabase(t *testing.T, template string) string {
	t.Helper()
	if testDB.reason != "" {
		t.Fatalf("%s; start a throwaway DB (docs/testing.md): %s", testDB.reason, testDBCommand)
	}
	name, err := createTestDB(template)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := dropTestDB(name); err != nil {
			t.Errorf("cleanup %s: %v", name, err)
		}
	})
	return testDatabaseURL(testDB.config, name)
}

func testStore(t *testing.T) (*Store, string) {
	t.Helper()
	databaseURL := ownedTestDatabase(t, testDB.template)
	values := map[string]string{"SUSHISOUP_DATABASE_URL": databaseURL, "SUSHISOUP_RUNNER_ID": "test-runner", "SUSHISOUP_MACHINE_ID": "test-machine"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := OpenWithLookup(ctx, func(key string) string { return values[key] })
	if err != nil {
		t.Fatal("cannot open test store")
	}
	t.Cleanup(s.Close)
	return s, databaseURL
}

func TestSchemaVersion(t *testing.T) {
	s, _ := testStore(t)
	version, dirty, err := s.Schema(context.Background())
	if err != nil || dirty || version != sushisoup.ExpectedSchemaVersion() {
		t.Fatalf("Schema() = (%d, %v, %v), want (%d, false, nil)", version, dirty, err, sushisoup.ExpectedSchemaVersion())
	}
}

func TestTestDBRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		databases []string
		want      string
	}{
		{"ipv4", "postgres://postgres@127.0.0.1/sushisoup_test_admin?sslmode=disable", nil, ""},
		{"ipv6", "postgres://postgres@[::1]/sushisoup_test_admin", nil, ""},
		{"localhost", "postgres://postgres@localhost/sushisoup_test_admin", []string{"postgres", "template0", "template1"}, ""},
		{"remote", "postgres://postgres@192.0.2.1/sushisoup_test_admin", nil, "host"},
		{"socket", "postgres://postgres@/sushisoup_test_admin?host=/tmp", nil, "host"},
		{"live port", "postgres://postgres@127.0.0.1:54329/sushisoup_test_admin", nil, "port"},
		{"live fallback port", "postgres://postgres@127.0.0.1:5432,127.0.0.1:54329/sushisoup_test_admin", nil, "port"},
		{"wrong database", "postgres://postgres@127.0.0.1/postgres", nil, "database"},
		{"query overrides", "postgres://postgres@127.0.0.1/sushisoup_test_admin?host=192.0.2.1&dbname=postgres", nil, "host"},
		{"query database", "postgres://postgres@127.0.0.1/sushisoup_test_admin?dbname=postgres", nil, "database"},
		{"remote fallback", "postgres://postgres@127.0.0.1,192.0.2.1/sushisoup_test_admin?sslmode=disable", nil, "fallback"},
		{"local fallbacks", "postgres://postgres@127.0.0.1,localhost/sushisoup_test_admin", nil, ""},
		{"live server", "postgres://postgres@127.0.0.1/sushisoup_test_admin", []string{"postgres", "sushisoup"}, "sushisoup"},
		{"legacy live server", "postgres://postgres@127.0.0.1/sushisoup_test_admin", []string{"postgres", "u_agents"}, "u_agents"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, err := pgx.ParseConfig(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			err = validateTestDB(config, tc.databases)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want refusal containing %q", err, tc.want)
			}
		})
	}
}

func TestTestDatabaseURLSelection(t *testing.T) {
	for _, query := range []string{"", "database=sushisoup_test_admin", "dbname=sushisoup_test_admin", "database=sushisoup_test_admin&dbname=sushisoup_test_admin"} {
		t.Run(query, func(t *testing.T) {
			config, err := pgx.ParseConfig("postgres://postgres@127.0.0.1/sushisoup_test_admin?sslmode=disable&" + query)
			if err != nil {
				t.Fatal(err)
			}
			if err := validateTestDB(config, nil); err != nil {
				t.Fatal(err)
			}
			const clone = "sushisoup_test_0123456789abcdef"
			raw := testDatabaseURL(config, clone)
			parsed, err := url.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			if parsed.Query().Has("database") {
				t.Fatal("database alias retained alongside dbname")
			}
			selected, err := pgx.ParseConfig(raw)
			if err != nil {
				t.Fatal(err)
			}
			if selected.Database != clone {
				t.Fatalf("selected database %q, want %q", selected.Database, clone)
			}
		})
	}
}

func TestStoreUsesClonedDatabase(t *testing.T) {
	s, raw := testStore(t)
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	expected := strings.TrimPrefix(parsed.Path, "/")
	if !strings.HasPrefix(expected, "sushisoup_test_") || !testDB.owned[expected] || expected == testDB.template {
		t.Fatal("store URL does not name its owned clone")
	}
	var actual string
	if err := s.conn.QueryRow(context.Background(), "SELECT current_database()").Scan(&actual); err != nil {
		t.Fatal(err)
	}
	if actual != expected {
		t.Fatalf("connected to %q, want owned clone %q", actual, expected)
	}
}

// testRunID lets single-run fixtures keep their concise issue-based setup.
func testRunID(s *Store, repo string, issue int) string {
	if s.conn == nil {
		return "00000000-0000-0000-0000-000000000000"
	}
	var id string
	err := s.conn.QueryRow(context.Background(), "SELECT run_id::text FROM agent_runs WHERE repository_full_name=$1 AND github_issue_number=$2", repo, issue).Scan(&id)
	if err == pgx.ErrNoRows {
		return "00000000-0000-0000-0000-000000000000"
	}
	if err != nil {
		panic(err)
	}
	return id
}
