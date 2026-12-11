package pgtest_test

import (
	"context"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/internal/pgtest"
)

func TestTestsGetSeparateDatabases(t *testing.T) {
	ctx := context.Background()
	a, b := pgtest.New(t), pgtest.New(t)

	if _, err := a.Exec(ctx, "CREATE TABLE only_in_a (id int)"); err != nil {
		t.Fatal(err)
	}
	var inB bool
	if err := b.QueryRow(ctx, "SELECT to_regclass('only_in_a') IS NOT NULL").Scan(&inB); err != nil {
		t.Fatal(err)
	}
	if inB {
		t.Fatal("a table created in one test's database is visible in another's")
	}
	// Migrated means the template was applied, not just created.
	var river bool
	if err := b.QueryRow(ctx, "SELECT to_regclass('river_job') IS NOT NULL").Scan(&river); err != nil || !river {
		t.Fatalf("New returned an unmigrated database (err %v)", err)
	}
}
