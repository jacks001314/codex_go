package state

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// TestRuntimeMigrationsAcceptEitherLineEndingLikeRust mirrors Rust #65029:
// SQLx hashes migration SQL byte for byte, so a state database created by a
// build with CRLF migrations must still open in a build with LF migrations.
func TestRuntimeMigrationsAcceptEitherLineEndingLikeRust(t *testing.T) {
	ctx := context.Background()
	config, err := NewSqliteConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := config.OpenReadWrite(ctx, config.StateDBPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateRuntimeDB(ctx, db, RuntimeDBState); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	migrations, err := loadRuntimeMigrations(RuntimeDBState)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	alternate := oppositeLineEndingChecksum(migrations[4].sql)
	if bytes.Equal(alternate[:], migrations[4].checksum[:]) {
		_ = db.Close()
		t.Fatal("migration 5 has no line endings to vary")
	}
	if _, err := db.ExecContext(ctx, `UPDATE _sqlx_migrations SET checksum = ? WHERE version = ?`, alternate[:], migrations[4].version); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := config.OpenReadWrite(ctx, config.StateDBPath())
	if err != nil {
		t.Fatalf("reopen with the opposite line ending: %v", err)
	}
	defer reopened.Close()
	if err := migrateRuntimeDB(ctx, reopened, RuntimeDBState); err != nil {
		t.Fatalf("migrate with the opposite line ending: %v", err)
	}
	// The stored checksum is preserved rather than rewritten.
	var stored []byte
	if err := reopened.QueryRowContext(ctx, `SELECT checksum FROM _sqlx_migrations WHERE version = ?`, migrations[4].version).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, alternate[:]) {
		t.Fatal("reopen rewrote the stored checksum")
	}

	if _, err := reopened.ExecContext(ctx, `UPDATE _sqlx_migrations SET checksum = ? WHERE version = ?`, []byte("not-a-migration"), migrations[5].version); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	corrupted, openErr := config.OpenReadWrite(ctx, config.StateDBPath())
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer corrupted.Close()
	if err := migrateRuntimeDB(ctx, corrupted, RuntimeDBState); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("unrelated checksum error = %v, want a checksum mismatch", err)
	}
}

// TestRuntimeMigrationsRepairLegacyRecencyForEitherLineEndingLikeRust covers
// the legacy record that stored the recency migration as version 38 with a
// CRLF checksum. The repair keeps that checksum and applies the real 38.
func TestRuntimeMigrationsRepairLegacyRecencyForEitherLineEndingLikeRust(t *testing.T) {
	ctx := context.Background()
	config, err := NewSqliteConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := config.OpenReadWrite(ctx, config.StateDBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `
CREATE TABLE _sqlx_migrations (
    version BIGINT PRIMARY KEY,
    description TEXT NOT NULL,
    installed_on TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    success BOOLEAN NOT NULL,
    checksum BLOB NOT NULL,
    execution_time BIGINT NOT NULL
)`); err != nil {
		t.Fatal(err)
	}
	migrations, err := loadRuntimeMigrations(RuntimeDBState)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var recency sqliteMigration
	for _, migration := range migrations {
		if migration.version <= 37 {
			if err := applyRuntimeMigration(ctx, conn, migration); err != nil {
				_ = conn.Close()
				t.Fatalf("apply migration %d: %v", migration.version, err)
			}
		}
		if migration.version == 39 {
			recency = migration
		}
	}
	legacy := recency
	legacy.version = 38
	legacy.checksum = oppositeLineEndingChecksum(recency.sql)
	if err := applyRuntimeMigration(ctx, conn, legacy); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := migrateRuntimeDB(ctx, db, RuntimeDBState); err != nil {
		t.Fatalf("migrate after a CRLF legacy recency record: %v", err)
	}
	var stored []byte
	if err := db.QueryRowContext(ctx, `SELECT checksum FROM _sqlx_migrations WHERE version = ?`, recency.version).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, legacy.checksum[:]) {
		t.Fatal("repair rewrote the legacy recency checksum")
	}
}
