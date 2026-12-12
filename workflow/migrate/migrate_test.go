package migrate_test

import (
	"context"
	"github.com/jackc/pgx/v5/pgxpool"
	"os"
	"sync"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/internal/pgtest"
	"github.com/mind-vm/thinking-core/workflow/migrate"
)

func TestUpTwiceIsIdempotent(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Empty(t)
	for range 2 {
		if err := migrate.Up(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM workflow_migrations").Scan(&n); err != nil {
		t.Fatal(err)
	}
	// One record per file: a count written into the test would fail on
	// every migration added after it.
	files, err := os.ReadDir("sql")
	if err != nil {
		t.Fatal(err)
	}
	if n != len(files) {
		t.Fatalf("recorded %d migrations, want %d (one per file)", n, len(files))
	}
	var river bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('river_job') IS NOT NULL").Scan(&river); err != nil || !river {
		t.Fatalf("river_job missing (err %v)", err)
	}
}

func TestConcurrentUpDoesNotFail(t *testing.T) {
	ctx := context.Background()
	// Fewer connections than callers: each caller waiting for the advisory
	// lock holds one, so Up must finish on the lock holder's connection
	// alone. A larger pool hid a deadlock on machines with many CPUs.
	cfg := pgtest.Empty(t).Config().Copy()
	cfg.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- migrate.Up(ctx, pool)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}
