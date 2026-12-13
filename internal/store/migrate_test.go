package store

import (
	"context"
	"hash/crc32"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup"
)

func emptyMigrationDB(t *testing.T) (context.Context, func(string) string, *Store) {
	t.Helper()
	raw := ownedTestDatabase(t, "")
	get := func(key string) string {
		require.Equal(t, "SUSHISOUP_DATABASE_URL", key)
		return raw
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	db, err := openMigrationStore(ctx, get)
	require.NoError(t, err)
	t.Cleanup(db.Close)
	return ctx, get, db
}

func TestMigrateEmptyDatabase(t *testing.T) {
	ctx, get, observer := emptyMigrationDB(t)
	expected := sushisoup.ExpectedSchemaVersion()
	status, err := ReadMigrationStatus(ctx, get)
	require.NoError(t, err)
	require.Equal(t, MigrationStatus{Expected: expected}, status)
	require.NoError(t, status.Validate())

	var exists bool
	require.NoError(t, observer.conn.QueryRow(ctx, "SELECT to_regclass('schema_migrations') IS NOT NULL").Scan(&exists))
	require.False(t, exists)
	_, err = observer.conn.Exec(ctx, "CREATE TABLE schema_migrations (version bigint NOT NULL PRIMARY KEY, dirty boolean NOT NULL)")
	require.NoError(t, err)
	status, err = ReadMigrationStatus(ctx, get)
	require.NoError(t, err)
	require.Equal(t, MigrationStatus{Expected: expected}, status)
	_, err = observer.conn.Exec(ctx, "DROP TABLE schema_migrations")
	require.NoError(t, err)

	for range 2 {
		require.NoError(t, Migrate(ctx, get))
		status, err = ReadMigrationStatus(ctx, get)
		require.NoError(t, err)
		require.Equal(t, MigrationStatus{Version: expected, Expected: expected}, status)
		// The doctor uses the strict Schema method.
		version, dirty, err := observer.Schema(ctx)
		require.NoError(t, err)
		require.Equal(t, expected, version)
		require.False(t, dirty)
	}
	_, err = observer.conn.Exec(ctx, "UPDATE schema_migrations SET version = $1", expected+1)
	require.NoError(t, err)
	status, err = ReadMigrationStatus(ctx, get)
	require.NoError(t, err)
	require.Equal(t, MigrationStatus{Version: expected + 1, Expected: expected}, status)
	require.ErrorContains(t, status.Validate(), "newer than expected")
	require.ErrorContains(t, Migrate(ctx, get), "newer than expected")
}

func TestMigrateWaitsForOtherSession(t *testing.T) {
	const canonical = "canonical"
	for _, tc := range []struct {
		name, targetPath, peerPath string
		issueFormula               bool
	}{
		{name: "golang-migrate with canonical URL", targetPath: canonical, peerPath: canonical},
		{name: "golang-migrate with query-only URL", peerPath: canonical},
		{name: "golang-migrate with query overriding path", targetPath: "/ignored", peerPath: canonical},
		{name: "query-only driver against canonical URL", targetPath: canonical},
		{name: "query-only driver against query-only URL"},
		{name: "both URLs use root path", targetPath: "/", peerPath: "/"},
		{name: "both URLs use overridden path", targetPath: "/ignored", peerPath: "/ignored"},
		{name: "issue formula", targetPath: canonical, peerPath: canonical, issueFormula: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseURL, err := url.Parse(ownedTestDatabase(t, ""))
			require.NoError(t, err)
			urlFor := func(path string) url.URL {
				target := *baseURL
				if path != canonical {
					target.Path, target.RawPath = path, ""
				}
				return target
			}
			target, peer := urlFor(tc.targetPath), urlFor(tc.peerPath)
			raw, peerRaw := target.String(), peer.String()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			holder, err := openMigrationStore(ctx, func(string) string { return peerRaw })
			require.NoError(t, err)
			defer holder.Close()

			var schema, database string
			require.NoError(t, holder.conn.QueryRow(ctx, "SELECT CURRENT_SCHEMA(), CURRENT_DATABASE()").Scan(&schema, &database))
			require.Equal(t, baseURL.Query().Get("dbname"), database)
			peerDatabaseInput := peer.Path
			if peerDatabaseInput == "" {
				peerDatabaseInput = database
			}
			id := int64(crc32.ChecksumIEEE([]byte(schema+"\x00schema_migrations\x00"+peerDatabaseInput)) * uint32(1486364155))
			if tc.issueFormula {
				id = int64(crc32.ChecksumIEEE([]byte(database+"\x00"+schema+"\x00schema_migrations"))) * 1414944842
			}
			_, err = holder.conn.Exec(ctx, "SELECT pg_advisory_lock($1)", id)
			require.NoError(t, err)

			migrationCtx, cancelMigration := context.WithCancel(ctx)
			done := make(chan error, 1)
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				done <- Migrate(migrationCtx, func(string) string { return raw })
			}()
			defer func() {
				cancelMigration()
				<-finished
			}()
			require.Eventually(t, func() bool {
				var waiting bool
				err := holder.conn.QueryRow(ctx, `SELECT EXISTS (
					SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
					AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
					AND ((classid::bigint << 32) | objid::bigint) = $1
				)`, id).Scan(&waiting)
				return err == nil && waiting
			}, 5*time.Second, 20*time.Millisecond, "migrator did not wait on the advisory lock")
			var exists bool
			require.NoError(t, holder.conn.QueryRow(ctx, "SELECT to_regclass('schema_migrations') IS NOT NULL").Scan(&exists))
			require.False(t, exists, "migration began before the lock was granted")
			_, err = holder.conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", id)
			require.NoError(t, err)
			require.NoError(t, <-done)
		})
	}
}

func TestMigrationFailurePersistsDirtyVersion(t *testing.T) {
	ctx, get, observer := emptyMigrationDB(t)
	migrations := []sushisoup.Migration{
		{Version: 1, Name: "001_ok.up.sql", SQL: "CREATE TABLE first_migration (value int)"},
		{Version: 2, Name: "002_fail.up.sql", SQL: "BEGIN; CREATE TABLE rolled_back (value int); SELECT 1/0; COMMIT;"},
		{Version: 3, Name: "003_unreached.up.sql", SQL: "CREATE TABLE unreached (value int)"},
	}
	require.ErrorContains(t, migrate(ctx, get, migrations, 3), "002_fail.up.sql (SQLSTATE 22012)")
	var first, rolledBack, unreached bool
	require.NoError(t, observer.conn.QueryRow(ctx, `SELECT to_regclass('first_migration') IS NOT NULL,
		to_regclass('rolled_back') IS NOT NULL, to_regclass('unreached') IS NOT NULL`).Scan(&first, &rolledBack, &unreached))
	require.True(t, first)
	require.False(t, rolledBack)
	require.False(t, unreached)
	status, err := ReadMigrationStatus(ctx, get)
	require.NoError(t, err)
	require.Equal(t, MigrationStatus{Version: 2, Dirty: true, Expected: sushisoup.ExpectedSchemaVersion()}, status)
	require.ErrorContains(t, status.Validate(), "schema version 2 is dirty")
	require.ErrorContains(t, Migrate(ctx, get), "schema version 2 is dirty")
}

func TestMigrationStatusUsesCurrentSchema(t *testing.T) {
	ctx, get, observer := emptyMigrationDB(t)
	expected := sushisoup.ExpectedSchemaVersion()
	_, err := observer.conn.Exec(ctx, `CREATE SCHEMA staging;
		CREATE TABLE public.schema_migrations (version bigint NOT NULL PRIMARY KEY, dirty boolean NOT NULL)`)
	require.NoError(t, err)
	_, err = observer.conn.Exec(ctx, "INSERT INTO public.schema_migrations VALUES ($1, false)", expected)
	require.NoError(t, err)
	target, err := url.Parse(get("SUSHISOUP_DATABASE_URL"))
	require.NoError(t, err)
	query := target.Query()
	query.Set("search_path", "staging,public")
	target.RawQuery = query.Encode()
	getStaging := func(string) string { return target.String() }

	status, err := ReadMigrationStatus(ctx, getStaging)
	require.NoError(t, err)
	require.Equal(t, MigrationStatus{Expected: expected}, status)
	var exists bool
	require.NoError(t, observer.conn.QueryRow(ctx, "SELECT to_regclass('staging.schema_migrations') IS NOT NULL").Scan(&exists))
	require.False(t, exists)
	// Doctor retains the legacy search-path lookup.
	doctor, err := openMigrationStore(ctx, getStaging)
	require.NoError(t, err)
	t.Cleanup(doctor.Close)
	version, dirty, err := doctor.Schema(ctx)
	require.NoError(t, err)
	require.Equal(t, expected, version)
	require.False(t, dirty)

	require.NoError(t, migrate(ctx, getStaging, []sushisoup.Migration{
		{Version: 1, Name: "001_staging.up.sql", SQL: "CREATE TABLE fixture (value int)"},
	}, 1))
	status, err = ReadMigrationStatus(ctx, getStaging)
	require.NoError(t, err)
	require.Equal(t, MigrationStatus{Version: 1, Expected: expected}, status)
	status, err = ReadMigrationStatus(ctx, get)
	require.NoError(t, err)
	require.Equal(t, MigrationStatus{Version: expected, Expected: expected}, status)
}
