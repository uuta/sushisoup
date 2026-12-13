package store

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"net/url"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uuta/sushisoup"
)

type MigrationStatus struct {
	Version  int
	Dirty    bool
	Expected int
}

func (s MigrationStatus) Validate() error {
	if s.Dirty {
		return fmt.Errorf("schema version %d is dirty", s.Version)
	}
	if s.Version > s.Expected {
		return fmt.Errorf("schema version %d is newer than expected version %d", s.Version, s.Expected)
	}
	return nil
}

const sqlStateUndefinedTable = "42P01"

func migrationError(operation string, err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return fmt.Errorf("%s (SQLSTATE %s)", operation, pg.Code)
	}
	return fmt.Errorf("%s (%T)", operation, err)
}

func openMigrationStore(ctx context.Context, get func(string) string) (*Store, error) {
	db, err := openOwner(ctx, get)
	var identity *IdentityError
	if err != nil && !errors.As(err, &identity) {
		err = migrationError("could not connect to database", err)
	}
	return db, err
}

const migrationTableName = "schema_migrations"

func migrationTarget(ctx context.Context, conn *pgx.Conn) (database, schema string, err error) {
	err = conn.QueryRow(ctx, "SELECT CURRENT_DATABASE(), COALESCE(CURRENT_SCHEMA(), '')").Scan(&database, &schema)
	if err != nil {
		err = migrationError("could not resolve migration database and schema", err)
	}
	return database, schema, err
}

func migrationTable(schema string) string {
	return pgx.Identifier{schema, migrationTableName}.Sanitize()
}

func readMigrationStatus(ctx context.Context, conn *pgx.Conn, table string, expected int) (MigrationStatus, error) {
	status := MigrationStatus{Expected: expected}
	err := conn.QueryRow(ctx, "SELECT version, dirty FROM "+table).Scan(&status.Version, &status.Dirty)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return status, err
}

// ReadMigrationStatus reads the version without creating a tracking table.
func ReadMigrationStatus(ctx context.Context, get func(string) string) (MigrationStatus, error) {
	db, err := openMigrationStore(ctx, get)
	if err != nil {
		return MigrationStatus{}, err
	}
	defer db.Close()
	_, schema, err := migrationTarget(ctx, db.conn)
	if err != nil {
		return MigrationStatus{}, err
	}
	expected := sushisoup.ExpectedSchemaVersion()
	if schema == "" {
		return MigrationStatus{Expected: expected}, nil
	}
	status, err := readMigrationStatus(ctx, db.conn, migrationTable(schema), expected)
	var pg *pgconn.PgError
	switch {
	case errors.As(err, &pg) && pg.Code == sqlStateUndefinedTable:
		return MigrationStatus{Expected: expected}, nil
	case err != nil:
		return MigrationStatus{}, migrationError("could not read schema status", err)
	}
	return status, nil
}

// Migrate applies bundled migrations using a dedicated PostgreSQL session.
func Migrate(ctx context.Context, get func(string) string) error {
	return migrate(ctx, get, sushisoup.Migrations(), sushisoup.ExpectedSchemaVersion())
}

func migrate(ctx context.Context, get func(string) string, migrations []sushisoup.Migration, expected int) error {
	db, err := openMigrationStore(ctx, get)
	if err != nil {
		return err
	}
	// Ending the dedicated session releases its locks even when a migration
	// leaves an aborted transaction or the command was cancelled.
	defer db.Close()
	conn := db.conn
	database, schema, err := migrationTarget(ctx, conn)
	if err != nil {
		return err
	}
	if schema == "" {
		return errors.New("could not resolve an active migration schema")
	}

	connectionURL, err := url.Parse(conn.Config().ConnString())
	if err != nil {
		return migrationError("could not resolve migration URL path", err)
	}
	// Keep the common locks first so all sushisoup invocations for this database
	// and schema agree on acquisition order. The pinned driver also honors
	// any nonempty URL path verbatim, even when dbname selects another target.
	driverLock := func(databaseInput string) int64 {
		return int64(crc32.ChecksumIEEE([]byte(schema+"\x00"+migrationTableName+"\x00"+databaseInput)) * uint32(1486364155))
	}
	contractLock := int64(crc32.ChecksumIEEE([]byte(database+"\x00"+schema+"\x00"+migrationTableName))) * 1414944842
	locks := []int64{driverLock("/" + database), driverLock(database), contractLock}
	suppliedPathLock := driverLock(connectionURL.Path)
	if connectionURL.Path != "" && !slices.Contains(locks, suppliedPathLock) {
		locks = append(locks, suppliedPathLock)
	}
	for _, id := range locks {
		if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", id); err != nil {
			return migrationError("could not acquire migration lock", err)
		}
	}

	table := migrationTable(schema)
	if _, err := conn.Exec(ctx, "CREATE TABLE IF NOT EXISTS "+table+" (version bigint NOT NULL PRIMARY KEY, dirty boolean NOT NULL)"); err != nil {
		return migrationError("could not create migration table", err)
	}
	status, err := readMigrationStatus(ctx, conn, table, expected)
	if err != nil {
		return migrationError("could not read schema status", err)
	}
	if err := status.Validate(); err != nil {
		return err
	}
	for _, migration := range migrations {
		if migration.Version <= status.Version {
			continue
		}
		if err := applyMigration(ctx, conn, table, migration); err != nil {
			return err
		}
	}
	return nil
}

func applyMigration(ctx context.Context, conn *pgx.Conn, table string, m sushisoup.Migration) error {
	err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM "+table); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "INSERT INTO "+table+" (version, dirty) VALUES ($1, true)", m.Version)
		return err
	})
	if err != nil {
		return migrationError("could not mark "+m.Name+" dirty", err)
	}
	// No arguments makes pgx send the entire file in one simple query.
	if _, err := conn.Exec(ctx, m.SQL); err != nil {
		return migrationError("could not apply "+m.Name, err)
	}
	if conn.PgConn().TxStatus() != 'I' {
		return fmt.Errorf("migration %s left a transaction open", m.Name)
	}
	if _, err := conn.Exec(ctx, "UPDATE "+table+" SET dirty = false WHERE version = $1", m.Version); err != nil {
		return migrationError("could not mark "+m.Name+" clean", err)
	}
	return nil
}
