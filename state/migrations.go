package state

import (
	"bytes"
	"context"
	"crypto/sha512"
	"database/sql"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed migrations/state/*.sql migrations/logs/*.sql migrations/goals/*.sql migrations/memories/*.sql migrations/thread_history/*.sql
var embeddedRuntimeMigrations embed.FS

type sqliteMigration struct {
	version     int64
	description string
	sql         string
	checksum    [sha512.Size384]byte
	noTx        bool
}

const legacyRemoteControlTable = "_codex_go_legacy_remote_control_enrollments"

// Rust Codex and codex-go share the state database schema, but SQLx records a
// checksum of the exact migration source text. The two implementations' SQL
// files are semantically equivalent without being byte-identical. This frozen
// first-migration fingerprint lets us recognize a Rust-owned state database
// without weakening checksum validation for databases created by codex-go.
var rustMigrationOneChecksums = map[RuntimeDBKind][]byte{
	RuntimeDBState:    mustDecodeMigrationChecksum("54bbd6f47905a4e4c674034575963d82da7b534e66e9a37a81ec2afb6a4b56ce6de9b3ecf3032796a800f650239847d4"),
	RuntimeDBLogs:     mustDecodeMigrationChecksum("f477e6056db490de009f392c16761f4719b17ba37d043ca92d907b5ff885846f6e8c821a357475d74b6d0d6f511eb279"),
	RuntimeDBGoals:    mustDecodeMigrationChecksum("9d4af4ba7688052dd22a508b567b977e6d79ba20cd49c8989e7bc828ac947cd7344be7d2559d3e901cc81a3793ea66d2"),
	RuntimeDBMemories: mustDecodeMigrationChecksum("7178a6d5072f7aa00e036aad06cc53143b834b68c84ba17285277a8ee68652a8ee1d6a9ff9965c7dafe8193293641769"),
}

func mustDecodeMigrationChecksum(value string) []byte {
	decoded, err := hex.DecodeString(value)
	if err != nil {
		panic(err)
	}
	return decoded
}

type legacyRemoteControlAdoption struct {
	pending    bool
	hasEnabled bool
}

func migrationDirectory(kind RuntimeDBKind) (string, error) {
	switch kind {
	case RuntimeDBState:
		return "migrations/state", nil
	case RuntimeDBLogs:
		return "migrations/logs", nil
	case RuntimeDBGoals:
		return "migrations/goals", nil
	case RuntimeDBMemories:
		return "migrations/memories", nil
	case RuntimeDBThreadHistory:
		return "migrations/thread_history", nil
	default:
		return "", fmt.Errorf("unknown runtime database kind %q", kind)
	}
}

func loadRuntimeMigrations(kind RuntimeDBKind) ([]sqliteMigration, error) {
	directory, err := migrationDirectory(kind)
	if err != nil {
		return nil, err
	}
	entries, err := fs.ReadDir(embeddedRuntimeMigrations, directory)
	if err != nil {
		return nil, fmt.Errorf("read %s migrations: %w", kind, err)
	}
	migrations := make([]sqliteMigration, 0, len(entries))
	seen := make(map[int64]bool, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		parts := strings.SplitN(entry.Name(), "_", 2)
		if len(parts) != 2 {
			continue
		}
		version, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse migration filename %q: %w", entry.Name(), err)
		}
		if seen[version] {
			return nil, fmt.Errorf("duplicate %s migration version %d", kind, version)
		}
		data, err := embeddedRuntimeMigrations.ReadFile(path.Join(directory, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read migration %q: %w", entry.Name(), err)
		}
		description := strings.ReplaceAll(strings.TrimSuffix(parts[1], ".sql"), "_", " ")
		migrations = append(migrations, sqliteMigration{
			version:     version,
			description: description,
			sql:         string(data),
			checksum:    sha512.Sum384(data),
			noTx:        bytes.HasPrefix(data, []byte("-- no-transaction")),
		})
		seen[version] = true
	}
	sort.Slice(migrations, func(i, j int) bool { return migrations[i].version < migrations[j].version })
	return migrations, nil
}

// migrationDB is the statement surface shared by a plain connection and the
// immediate transaction that now owns the whole schema check.
type migrationDB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func migrateRuntimeDB(ctx context.Context, db *sql.DB, kind RuntimeDBKind) error {
	if ctx == nil {
		ctx = context.Background()
	}
	migrations, err := loadRuntimeMigrations(kind)
	if err != nil {
		return err
	}
	// SQLx's SQLite migration lock is a no-op. Keep the version check and every
	// migration in one immediate transaction, and retry the whole attempt from a
	// fresh snapshot after a concurrent migration (Rust #59015,
	// state/src/sqlite.rs). A current schema therefore needs only this writer's
	// snapshot, and concurrent processes see either the old or the new schema.
	_, err = retryOnSQLiteBusy(func() (struct{}, error) {
		return struct{}{}, migrateRuntimeDBAtomic(ctx, db, kind, migrations)
	})
	return err
}

func migrateRuntimeDBAtomic(ctx context.Context, db *sql.DB, kind RuntimeDBKind, migrations []sqliteMigration) error {
	tx, err := BeginImmediateTx(ctx, db)
	if err != nil {
		return fmt.Errorf("begin %s migration transaction: %w", kind, err)
	}
	defer func() { _ = tx.Rollback() }()

	var legacyRemoteControl legacyRemoteControlAdoption
	if kind == RuntimeDBState {
		legacyRemoteControl, err = prepareLegacyRemoteControlAdoption(ctx, tx)
		if err != nil {
			return fmt.Errorf("prepare legacy Go remote control table: %w", err)
		}
		if err := repairLegacyRecencyMigrationVersion(ctx, tx, migrations); err != nil {
			return fmt.Errorf("repair legacy state migration: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS _sqlx_migrations (
    version BIGINT PRIMARY KEY,
    description TEXT NOT NULL,
    installed_on TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    success BOOLEAN NOT NULL,
    checksum BLOB NOT NULL,
    execution_time BIGINT NOT NULL
);`); err != nil {
		return fmt.Errorf("create SQLx migrations table: %w", err)
	}

	var dirtyVersion int64
	err = tx.QueryRowContext(ctx, `SELECT version FROM _sqlx_migrations WHERE success = FALSE ORDER BY version LIMIT 1`).Scan(&dirtyVersion)
	if err == nil {
		return fmt.Errorf("migration %d is partially applied", dirtyVersion)
	}
	if err != sql.ErrNoRows {
		return fmt.Errorf("read dirty migration: %w", err)
	}

	type appliedMigration struct {
		description string
		checksum    []byte
	}
	applied := map[int64]appliedMigration{}
	rows, err := tx.QueryContext(ctx, `SELECT version, description, checksum FROM _sqlx_migrations ORDER BY version`)
	if err != nil {
		return fmt.Errorf("list applied migrations: %w", err)
	}
	for rows.Next() {
		var version int64
		var description string
		var checksum []byte
		if err := rows.Scan(&version, &description, &checksum); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan applied migration: %w", err)
		}
		applied[version] = appliedMigration{description: description, checksum: append([]byte(nil), checksum...)}
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close applied migration rows: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list applied migrations: %w", err)
	}

	rustDatabase := bytes.Equal(applied[1].checksum, rustMigrationOneChecksums[kind])
	for _, migration := range migrations {
		if recorded, ok := applied[migration.version]; ok {
			if recorded.description != migration.description {
				return fmt.Errorf("%s migration %d description mismatch", kind, migration.version)
			}
			if !rustDatabase && !migrationChecksumMatches(migration, recorded.checksum) {
				return fmt.Errorf("%s migration %d checksum mismatch", kind, migration.version)
			}
			continue
		}
		if err := applyRuntimeMigration(ctx, tx, migration); err != nil {
			return fmt.Errorf("apply %s migration %d: %w", kind, migration.version, err)
		}
	}
	if legacyRemoteControl.pending {
		if err := finishLegacyRemoteControlAdoption(ctx, tx, legacyRemoteControl.hasEnabled); err != nil {
			return fmt.Errorf("finish legacy Go remote control table adoption: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit %s migrations: %w", kind, err)
	}
	return nil
}

func prepareLegacyRemoteControlAdoption(ctx context.Context, db migrationDB) (legacyRemoteControlAdoption, error) {
	legacyExists, err := sqliteTableExists(ctx, db, legacyRemoteControlTable)
	if err != nil {
		return legacyRemoteControlAdoption{}, err
	}
	if legacyExists {
		hasEnabled, err := validateLegacyRemoteControlSchema(ctx, db, legacyRemoteControlTable)
		return legacyRemoteControlAdoption{pending: true, hasEnabled: hasEnabled}, err
	}
	originalExists, err := sqliteTableExists(ctx, db, "remote_control_enrollments")
	if err != nil || !originalExists {
		return legacyRemoteControlAdoption{}, err
	}
	migrationsTableExists, err := sqliteTableExists(ctx, db, "_sqlx_migrations")
	if err != nil {
		return legacyRemoteControlAdoption{}, err
	}
	if migrationsTableExists {
		var applied int
		err := db.QueryRowContext(ctx, `SELECT 1 FROM _sqlx_migrations WHERE version = 24`).Scan(&applied)
		if err == nil {
			return legacyRemoteControlAdoption{}, nil
		}
		if err != sql.ErrNoRows {
			return legacyRemoteControlAdoption{}, err
		}
	}
	hasEnabled, err := validateLegacyRemoteControlSchema(ctx, db, "remote_control_enrollments")
	if err != nil {
		return legacyRemoteControlAdoption{}, err
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE remote_control_enrollments RENAME TO `+legacyRemoteControlTable); err != nil {
		return legacyRemoteControlAdoption{}, err
	}
	return legacyRemoteControlAdoption{pending: true, hasEnabled: hasEnabled}, nil
}

type sqliteColumn struct {
	name     string
	typeName string
	notNull  int
	pk       int
}

func validateLegacyRemoteControlSchema(ctx context.Context, db migrationDB, table string) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info("`+table+`")`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	columns := map[string]sqliteColumn{}
	for rows.Next() {
		var cid int
		var column sqliteColumn
		var defaultValue any
		if err := rows.Scan(&cid, &column.name, &column.typeName, &column.notNull, &defaultValue, &column.pk); err != nil {
			return false, err
		}
		column.typeName = strings.ToUpper(strings.TrimSpace(column.typeName))
		columns[column.name] = column
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	expected := map[string]sqliteColumn{
		"websocket_url":          {typeName: "TEXT", notNull: 1, pk: 1},
		"account_id":             {typeName: "TEXT", notNull: 1, pk: 2},
		"app_server_client_name": {typeName: "TEXT", notNull: 1, pk: 3},
		"server_id":              {typeName: "TEXT", notNull: 1},
		"environment_id":         {typeName: "TEXT", notNull: 1},
		"server_name":            {typeName: "TEXT", notNull: 1},
		"updated_at":             {typeName: "INTEGER"},
	}
	hasEnabled := false
	if _, ok := columns["remote_control_enabled"]; ok {
		hasEnabled = true
		expected["remote_control_enabled"] = sqliteColumn{typeName: "INTEGER"}
	}
	if len(columns) != len(expected) {
		return false, fmt.Errorf("legacy table %s has unexpected columns", table)
	}
	for name, want := range expected {
		got, ok := columns[name]
		if !ok || got.typeName != want.typeName || got.pk != want.pk {
			return false, fmt.Errorf("legacy table %s column %s is incompatible", table, name)
		}
		if name != "updated_at" && got.notNull != want.notNull {
			return false, fmt.Errorf("legacy table %s column %s nullability is incompatible", table, name)
		}
	}
	return hasEnabled, nil
}

func finishLegacyRemoteControlAdoption(ctx context.Context, db migrationDB, hasEnabled bool) error {
	enabledExpression := "NULL"
	if hasEnabled {
		enabledExpression = "remote_control_enabled"
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO remote_control_enrollments (
    websocket_url, account_id, app_server_client_name, server_id,
    environment_id, server_name, updated_at, remote_control_enabled
)
SELECT websocket_url, account_id, app_server_client_name, server_id,
       environment_id, server_name, COALESCE(updated_at, 0), `+enabledExpression+`
FROM `+legacyRemoteControlTable+`
WHERE TRUE
ON CONFLICT(websocket_url, account_id, app_server_client_name) DO UPDATE SET
    server_id = excluded.server_id,
    environment_id = excluded.environment_id,
    server_name = excluded.server_name,
    updated_at = excluded.updated_at,
    remote_control_enabled = excluded.remote_control_enabled`); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `DROP TABLE `+legacyRemoteControlTable)
	return err
}

func sqliteTableExists(ctx context.Context, db migrationDB, table string) (bool, error) {
	var exists int
	err := db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&exists)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

func applyRuntimeMigration(ctx context.Context, db migrationDB, migration sqliteMigration) error {
	// The caller owns one immediate transaction across the version check and
	// every migration. The noTx marker is retained for source compatibility, but
	// no shipped migration uses it; one that did would be applied here in the
	// same snapshot as the rest of the schema.
	started := time.Now()
	if _, err := db.ExecContext(ctx, migration.sql); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO _sqlx_migrations (version, description, success, checksum, execution_time)
VALUES (?, ?, TRUE, ?, -1)`, migration.version, migration.description, migration.checksum[:]); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `UPDATE _sqlx_migrations SET execution_time = ? WHERE version = ?`, time.Since(started).Nanoseconds(), migration.version)
	return err
}

func repairLegacyRecencyMigrationVersion(ctx context.Context, db migrationDB, migrations []sqliteMigration) error {
	var tableExists int
	err := db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = '_sqlx_migrations'`).Scan(&tableExists)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var recency *sqliteMigration
	for i := range migrations {
		if migrations[i].version == 39 {
			recency = &migrations[i]
			break
		}
	}
	if recency == nil {
		return nil
	}
	// SQLx hashes migration SQL byte for byte, so a database created by a build
	// with CRLF migrations records the other checksum (Rust #65029). Compare in
	// Go so either line ending is repaired, and keep the stored checksum.
	var storedChecksum []byte
	err = db.QueryRowContext(ctx, `
SELECT checksum
FROM _sqlx_migrations
WHERE version = 38
  AND NOT EXISTS (SELECT 1 FROM _sqlx_migrations WHERE version = 39)`).Scan(&storedChecksum)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if !migrationChecksumMatches(*recency, storedChecksum) {
		return nil
	}
	_, err = ExecWrite(ctx, db, `
UPDATE _sqlx_migrations
SET version = ?, description = ?
WHERE version = 38`, recency.version, recency.description)
	return err
}

// migrationChecksumMatches mirrors Rust #65029's `matches_checksum`. SQLx hashes
// the raw migration source, and Windows and Linux builds have embedded the same
// migrations with CRLF and LF respectively, so a database moved between them
// still validates.
func migrationChecksumMatches(migration sqliteMigration, stored []byte) bool {
	if bytes.Equal(stored, migration.checksum[:]) {
		return true
	}
	alternate := oppositeLineEndingChecksum(migration.sql)
	return bytes.Equal(stored, alternate[:])
}

// oppositeLineEndingChecksum hashes the migration SQL with the line ending it
// does not use, matching Rust's `with_opposite_line_endings`.
func oppositeLineEndingChecksum(sql string) [sha512.Size384]byte {
	if strings.Contains(sql, "\r\n") {
		return sha512.Sum384([]byte(strings.ReplaceAll(sql, "\r\n", "\n")))
	}
	return sha512.Sum384([]byte(strings.ReplaceAll(sql, "\n", "\r\n")))
}
