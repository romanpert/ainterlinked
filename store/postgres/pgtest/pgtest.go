// Package pgtest gives each test a database of its own on a throwaway
// Postgres. AINTERLINKED_TEST_PG is an administrator's connection string,
// e.g. postgres://postgres@127.0.0.1:54399/postgres; without it the tests
// that need one are skipped and say so.
package pgtest

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/romanpert/ainterlinked/internal/core"
	"github.com/romanpert/ainterlinked/store/postgres"
)

// Env names the administrator's connection string.
const Env = "AINTERLINKED_TEST_PG"

var (
	once     sync.Once
	server   *sql.DB
	base     *url.URL
	template string
	setupErr error
)

// Database is one test's own.
type Database struct {
	*postgres.DB
	SuperDSN, OwnerDSN, AppDSN, AdminDSN string // connection strings by role
}

func dsn(user, db string) string {
	u := *base
	if user != "" {
		u.User = url.User(user)
	}
	u.Path = "/" + db
	return u.String()
}

func setup() {
	raw := os.Getenv(Env)
	if base, setupErr = url.Parse(raw); setupErr != nil {
		return
	}
	if server, setupErr = sql.Open("pgx", raw); setupErr != nil {
		return
	}
	server.SetMaxOpenConns(4)
	ctx := context.Background()
	conn, err := server.Conn(ctx)
	if err != nil {
		setupErr = err
		return
	}
	defer conn.Close()
	// Test binaries of several packages start at once and share the roles.
	if _, setupErr = conn.ExecContext(ctx, `SELECT pg_advisory_lock(7719)`); setupErr != nil {
		return
	}
	defer conn.ExecContext(ctx, `SELECT pg_advisory_unlock(7719)`)
	for _, q := range strings.Split(postgres.RolesSQL, ";\n") {
		if !strings.HasPrefix(q, "CREATE ROLE") {
			continue
		}
		if _, err := conn.ExecContext(ctx, q); err != nil && !strings.Contains(err.Error(), "42710") { // already there
			setupErr = err
			return
		}
	}
	template = fmt.Sprintf("il_t%d", os.Getpid())
	if setupErr = create(ctx, conn, template, "template0"); setupErr != nil {
		return
	}
	setupErr = postgres.Migrate(ctx, dsn(postgres.RoleOwner, template))
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func create(ctx context.Context, c execer, name, from string) error {
	if _, err := c.ExecContext(ctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`); err != nil {
		return err
	}
	_, err := c.ExecContext(ctx, `CREATE DATABASE `+name+` TEMPLATE `+from+` OWNER `+postgres.RoleOwner)
	return err
}

// New returns a migrated, empty database, dropped when the test ends.
func New(t testing.TB, emitted func(org string, events []core.Event)) *Database {
	t.Helper()
	if os.Getenv(Env) == "" {
		t.Skipf("%s not set: needs a throwaway Postgres", Env)
	}
	once.Do(setup)
	if setupErr != nil {
		t.Fatalf("test Postgres: %v", setupErr)
	}
	ctx := context.Background()
	name := "il_" + postgres.NewToken()
	if err := create(ctx, server, name, template); err != nil {
		t.Fatal(err)
	}
	d := &Database{SuperDSN: dsn("", name), OwnerDSN: dsn(postgres.RoleOwner, name), AppDSN: dsn(postgres.RoleApp, name), AdminDSN: dsn(postgres.RoleAdmin, name)}
	var err error
	if d.DB, err = postgres.Open(postgres.Config{App: d.AppDSN, Admin: d.AdminDSN, Emitted: emitted}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		d.Close()
		if _, err := server.ExecContext(ctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`); err != nil {
			t.Error(err)
		}
	})
	return d
}

// Drop removes the template; call it from TestMain after the tests.
func Drop() {
	if server != nil && template != "" {
		_, _ = server.Exec(`DROP DATABASE IF EXISTS ` + template + ` WITH (FORCE)`)
		server.Close()
	}
}

// AsSuper runs statements past row security, to set up what a test needs or
// to break the database on purpose.
func (d *Database) AsSuper(t testing.TB, stmts ...string) {
	t.Helper()
	db, err := sql.Open("pgx", d.SuperDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// Org creates an organization.
func (d *Database) Org(t testing.TB, org string) {
	t.Helper()
	err := d.DB.Admin().Write(context.Background(), core.Scope{Org: org}, func(_ context.Context, tx core.Tx) error {
		_, err := tx.Exec(`INSERT INTO orgs(org_id,created_at) VALUES(?,?)`, org, time.Now().UnixMilli())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Post creates a mailbox and returns the scope that acts as it.
func (d *Database) Post(t testing.TB, org, space, id string) core.Scope {
	t.Helper()
	s := core.Scope{Org: org, Me: id, Posts: []string{id}, Spaces: []string{space}, Run: "run-" + id, Person: "persona-" + id}
	err := d.DB.Write(context.Background(), s, func(_ context.Context, tx core.Tx) error {
		_, err := tx.Exec(`INSERT INTO posts(id,space,iss,kind,joined_event,joined_at) SELECT ?,?,'prueba','agente',seq_events,0 FROM orgs`, id, space)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}
