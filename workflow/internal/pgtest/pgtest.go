// Package pgtest hands each test its own migrated Postgres database.
package pgtest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"runtime/debug"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mind-vm/thinking-core/workflow/migrate"
)

// EnvURL names the variable holding an admin connection URL. CI only builds,
// so tests skip rather than fail when it is unset.
const EnvURL = "WORKFLOW_TEST_DATABASE_URL"

const hint = EnvURL + " is not set; start Postgres with\n" +
	"  docker run -d --name thinking-core-workflow-pg -e POSTGRES_PASSWORD=postgres -p 55432:5432 postgres:17\n" +
	"and export " + EnvURL + "='postgres://postgres:postgres@localhost:55432/postgres?sslmode=disable'"

// templateLock serialises template creation across test binaries: go test
// runs one process per package, all against the same server.
const templateLock = 7461002

var (
	once    sync.Once
	tmpl    string
	tmplErr error
)

// New returns a pool on a fresh database that is already migrated. Creating
// it from a template costs milliseconds, where migrating per test would
// cost the River migrations every time.
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	admin := adminURL(t)
	once.Do(func() { tmpl, tmplErr = ensureTemplate(context.Background(), admin) })
	if tmplErr != nil {
		t.Fatalf("pgtest: template: %v", tmplErr)
	}
	return create(t, admin, tmpl)
}

// Empty returns a pool on a fresh database with nothing applied, for tests
// of the migrations themselves.
func Empty(t testing.TB) *pgxpool.Pool {
	t.Helper()
	return create(t, adminURL(t), "template0")
}

func adminURL(t testing.TB) string {
	t.Helper()
	u := os.Getenv(EnvURL)
	if u == "" {
		t.Skip(hint)
	}
	return u
}

func create(t testing.TB, admin, template string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	name := "wf_" + randHex(8)
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatalf("pgtest: connect: %v", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s", name, template)); err != nil {
		t.Fatalf("pgtest: create database: %v", err)
	}
	cfg, err := pgxpool.ParseConfig(admin)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("pgtest: pool: %v", err)
	}
	t.Cleanup(func() {
		// The pool goes first: DROP DATABASE refuses while it is connected,
		// and FORCE only covers sessions this test forgot about.
		pool.Close()
		c, err := pgx.Connect(ctx, admin)
		if err != nil {
			t.Errorf("pgtest: cleanup connect: %v", err)
			return
		}
		defer c.Close(ctx)
		if _, err := c.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name)); err != nil {
			t.Errorf("pgtest: drop database: %v", err)
		}
	})
	return pool
}

// ensureTemplate builds the migrated template once per fingerprint. It is
// built under a temporary name and renamed into place, so a process that
// dies half-way leaves no template another run would trust.
func ensureTemplate(ctx context.Context, admin string) (string, error) {
	sum := sha256.Sum256([]byte(migrate.Fingerprint() + riverVersion()))
	name := "wf_tmpl_" + hex.EncodeToString(sum[:])[:12]

	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		return "", err
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", templateLock); err != nil {
		return "", err
	}
	defer conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", templateLock) //nolint:errcheck // closing the conn releases it anyway

	var exists bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil {
		return "", err
	}
	if exists {
		return name, nil
	}
	building := name + "_building"
	if _, err := conn.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", building)); err != nil {
		return "", err
	}
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+building); err != nil {
		return "", err
	}
	cfg, err := pgxpool.ParseConfig(admin)
	if err != nil {
		return "", err
	}
	cfg.ConnConfig.Database = building
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return "", err
	}
	err = migrate.Up(ctx, pool)
	// Closed before the rename: Postgres will not rename, nor use as a
	// template, a database that still has sessions.
	pool.Close()
	if err != nil {
		return "", err
	}
	// Pool shutdown is asynchronous on the server side; retry briefly.
	for i := 0; ; i++ {
		_, err = conn.Exec(ctx, fmt.Sprintf("ALTER DATABASE %s RENAME TO %s", building, name))
		if err == nil || i >= 20 {
			return name, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// riverVersion folds the River release into the template name: its
// migrations live in the module cache, not in this repository's SQL.
func riverVersion() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, d := range bi.Deps {
		if d.Path == "github.com/riverqueue/river" {
			return d.Version
		}
	}
	return ""
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
