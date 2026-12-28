package database

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// migrationLock serializes concurrent migrate commands on one database.
const migrationLock int64 = 0x77617264

// Migrate applies missing schema files in order and returns their versions. It
// needs the owner role; the running service should use the restricted one.
func Migrate(ctx context.Context, databaseURL string, files fs.FS) ([]int64, error) {
	pending, err := orderedMigrations(files)
	if err != nil {
		return nil, err
	}
	connection, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	// Closing the connection also releases the lock and rolls back a failed file.
	defer func() { _ = connection.Close(context.WithoutCancel(ctx)) }()
	if _, err := connection.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationLock); err != nil {
		return nil, fmt.Errorf("lock database for migration: %w", err)
	}
	var exists bool
	if err := connection.QueryRow(ctx, `SELECT to_regclass('schema_migrations') IS NOT NULL`).Scan(&exists); err != nil {
		return nil, fmt.Errorf("inspect schema: %w", err)
	}
	var current int64
	if exists {
		var count, minimum int64
		if err := connection.QueryRow(ctx, `SELECT count(*),COALESCE(min(version),0),COALESCE(max(version),0) FROM schema_migrations`).Scan(&count, &minimum, &current); err != nil {
			return nil, fmt.Errorf("read schema history: %w", err)
		}
		// Applying files over an incomplete history could corrupt it silently.
		if count != current || (count > 0 && minimum != 1) || current > SchemaVersion {
			return nil, SchemaMismatchError{Count: count, Minimum: minimum, Maximum: current}
		}
	}
	applied := []int64{}
	for index, name := range pending {
		version := int64(index + 1)
		if version <= current {
			continue
		}
		contents, err := fs.ReadFile(files, name)
		if err != nil {
			return applied, err
		}
		// Each file holds its own transaction and records its own version.
		if _, err := connection.PgConn().Exec(ctx, string(contents)).ReadAll(); err != nil {
			return applied, fmt.Errorf("apply %s: %w", name, err)
		}
		applied = append(applied, version)
	}
	return applied, nil
}

func orderedMigrations(files fs.FS) ([]string, error) {
	names, err := fs.Glob(files, "*.sql")
	if err != nil {
		return nil, err
	}
	for index, name := range names {
		if len(path.Base(name)) < 6 {
			return nil, fmt.Errorf("migration %q has no version", name)
		}
		version, err := strconv.ParseInt(name[:6], 10, 64)
		if err != nil || version != int64(index+1) {
			return nil, fmt.Errorf("migration %q is out of sequence", name)
		}
	}
	if int64(len(names)) != SchemaVersion {
		return nil, errors.New("embedded migrations do not match the supported schema version")
	}
	return names, nil
}
