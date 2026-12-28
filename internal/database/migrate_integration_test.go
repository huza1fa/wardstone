package database

import (
	"context"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wardstone-project/wardstone/internal/domain"
	"github.com/wardstone-project/wardstone/migrations"
)

func TestMigrateIsConcurrentSafeAndRepeatable(t *testing.T) {
	databaseURL := os.Getenv("WARDSTONE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("WARDSTONE_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	control, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close(context.Background())
	schema := pgx.Identifier{"migrate_" + string(domain.NewTicketID())}.Sanitize()
	if _, err := control.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = control.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") }()
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	target := parsed.String()

	var group sync.WaitGroup
	counts := make([]int, 3)
	for i := range counts {
		group.Add(1)
		go func() {
			defer group.Done()
			applied, err := Migrate(ctx, target, migrations.Files)
			if err != nil {
				t.Errorf("migrate: %v", err)
			}
			counts[i] = len(applied)
		}()
	}
	group.Wait()
	if total := counts[0] + counts[1] + counts[2]; total != int(SchemaVersion) {
		t.Fatalf("applied %v files, want %d in total", counts, SchemaVersion)
	}
	pool, err := Open(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DELETE FROM schema_migrations WHERE version=4`); err != nil {
		t.Fatal(err)
	}
	if _, err := Migrate(ctx, target, migrations.Files); !IsSchemaMismatch(err) {
		t.Fatalf("incomplete history err = %v", err)
	}
}
