// Package postgres is the bus for many organizations on one database. Each
// transaction belongs to one of them and row security keeps it there, even
// when a statement forgets to ask (docs/multiempresa.md, section 3).
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/romanpert/ainterlinked/internal/core"
)

// Config says how to reach the database: one connection string per role.
type Config struct {
	App, Admin string
	// MaxConns are the everyday connections (0 = 17). Six more are kept
	// apart: two for the canary, two for administration and two for
	// background work, so a full service can still be watched and revoked.
	MaxConns int
	// Emitted is called after a transaction that wrote events, with them.
	// It must not block.
	Emitted func(org string, events []core.Event)
}

// DB is the Postgres backend.
type DB struct {
	app, admin, work  *sql.DB
	watch, watchAdmin *sql.DB // the canary's
	emitted           func(string, []core.Event)
}

var _ core.Backend = (*DB)(nil)

// Open connects. Call Verify before serving anything.
func Open(c Config) (*DB, error) {
	if c.MaxConns <= 0 {
		c.MaxConns = 17
	}
	d := &DB{emitted: c.Emitted}
	if d.emitted == nil {
		d.emitted = func(string, []core.Event) {}
	}
	for _, p := range []struct {
		to  **sql.DB
		dsn string
		max int
	}{{&d.app, c.App, c.MaxConns}, {&d.watch, c.App, 1}, {&d.admin, c.Admin, 2}, {&d.work, c.Admin, 2}, {&d.watchAdmin, c.Admin, 1}} {
		db, err := sql.Open("pgx", p.dsn)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(p.max)
		db.SetMaxIdleConns(p.max)
		db.SetConnMaxLifetime(30 * time.Minute)
		*p.to = db
	}
	return d, nil
}

// Close closes every connection.
func (d *DB) Close() error {
	return errors.Join(d.app.Close(), d.watch.Close(), d.admin.Close(), d.work.Close(), d.watchAdmin.Close())
}

// Read implements core.Backend.
func (d *DB) Read(ctx context.Context, s core.Scope, fn func(context.Context, core.Tx) error) error {
	return d.run(ctx, d.app, s, opts{readOnly: true}, fn)
}

// Write implements core.Backend.
func (d *DB) Write(ctx context.Context, s core.Scope, fn func(context.Context, core.Tx) error) error {
	return d.run(ctx, d.app, s, opts{}, fn)
}

// Admin is the same database as the administration role: one organization at
// a time, whatever its state, and all of its spaces. It isn't reachable
// from an everyday request.
func (d *DB) Admin() core.Backend { return adminDB{d, d.admin} }

// Background is Admin for what may take long, on connections of its own.
func (d *DB) Background() core.Backend { return adminDB{d, d.work} }

type adminDB struct {
	d  *DB
	on *sql.DB
}

func (a adminDB) Read(ctx context.Context, s core.Scope, fn func(context.Context, core.Tx) error) error {
	return a.d.run(ctx, a.on, s, opts{readOnly: true, admin: true}, fn)
}

func (a adminDB) Write(ctx context.Context, s core.Scope, fn func(context.Context, core.Tx) error) error {
	return a.d.run(ctx, a.on, s, opts{admin: true}, fn)
}

type opts struct {
	readOnly bool
	admin    bool // any state, and an organization that doesn't exist yet
}

// beginSQL says on whose behalf the transaction runs, for this transaction
// only (the last argument of set_config), so a connection given back to the
// pool carries nothing over.
const beginSQL = `SELECT set_config('il.org',$1,true), set_config('il.me',$2,true), set_config('il.posts',$3,true), set_config('il.spaces',$4,true),
	set_config('il.run',$5,true), set_config('il.person',$6,true),
	set_config('search_path','bus, pg_temp',true), set_config('lock_timeout','2s',true),
	set_config('statement_timeout',$7,true), set_config('transaction_timeout',$8,true)`

func (d *DB) run(ctx context.Context, db *sql.DB, s core.Scope, o opts, fn func(context.Context, core.Tx) error) error {
	inner, err := core.EnterTx(ctx)
	if err != nil {
		return err
	}
	tx, err := begin(ctx, db, s, o)
	if err != nil {
		return busy(err)
	}
	defer tx.Rollback() // a no-op once committed

	// Every transaction looks at the organization's state, so suspending or
	// erasing one cuts it at once. A write also locks the row: one writer per
	// organization, which is what the rules assume and what puts events in
	// commit order.
	q := `SELECT state FROM bus.orgs WHERE org_id = bus.org()`
	if !o.readOnly {
		q += ` FOR UPDATE`
	}
	var state string
	err = tx.QueryRowContext(ctx, q).Scan(&state)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if !o.admin {
			return core.ErrNoOrg
		}
	case err != nil:
		return busy(err)
	case state != "active" && !o.admin:
		return core.ErrSuspended
	}

	t := &pgTx{ctx: ctx, tx: tx}
	if err := fn(inner, t); err != nil {
		return busy(err)
	}
	// Fails too when a rule swallowed an error: Postgres had already given up
	// on the transaction.
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(t.events) > 0 {
		d.emitted(s.Org, t.events)
	}
	return nil
}

func begin(ctx context.Context, db *sql.DB, s core.Scope, o opts) (*sql.Tx, error) {
	if s.Org == "" {
		return nil, core.ErrNoOrg
	}
	posts, err := json.Marshal(nonNil(s.Posts))
	if err != nil {
		return nil, err
	}
	spaces, err := json.Marshal(nonNil(s.Spaces))
	if err != nil {
		return nil, err
	}
	opt := &sql.TxOptions{}
	if o.readOnly {
		// One picture of the database for all its statements.
		opt = &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}
	}
	tx, err := db.BeginTx(ctx, opt)
	if err != nil {
		return nil, err
	}
	statement, whole := "5s", "10s"
	if o.admin { // erasing and exporting go in batches, but bigger ones
		statement, whole = "30s", "60s"
	}
	if _, err := tx.ExecContext(ctx, beginSQL, s.Org, s.Me, string(posts), string(spaces), s.Run, s.Person, statement, whole); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// busy marks the errors that only mean "not now": a lock, a statement or a
// transaction that took too long, a server without connections left.
func busy(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "55P03", "57014", "25P04", "25P03", "40001", "40P01", "53300":
			return fmt.Errorf("%w: %w", core.ErrBusy, err)
		}
	}
	return err
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// pgTx gives the shared rules their "?" placeholders and the numbers kept in
// the organization's row.
type pgTx struct {
	ctx    context.Context
	tx     *sql.Tx
	events []core.Event
}

func (t *pgTx) Exec(query string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(t.ctx, rebind(query), args...)
}

func (t *pgTx) Query(query string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(t.ctx, rebind(query), args...)
}

func (t *pgTx) QueryRow(query string, args ...any) *sql.Row {
	return t.tx.QueryRowContext(t.ctx, rebind(query), args...)
}

// NextID takes the next number from the organization's row, which the write
// transaction holds: a number is never skipped nor seen out of order.
func (t *pgTx) NextID(k core.Kind) (int64, error) {
	var col string
	switch k {
	case core.KindMessage, core.KindEvent, core.KindHandover:
		col = "seq_" + string(k)
	default:
		return 0, fmt.Errorf("nothing numbered %q", k)
	}
	var id int64
	err := t.QueryRow(`UPDATE orgs SET ` + col + `=` + col + `+1 WHERE org_id=bus.org() RETURNING ` + col).Scan(&id)
	return id, err
}

// Emit records what happened without anyone's text: names and summaries stay
// in the local feed.
func (t *pgTx) Emit(e core.Event) (int64, error) {
	id, err := t.NextID(core.KindEvent)
	if err != nil {
		return 0, err
	}
	_, err = t.Exec(`INSERT INTO events(id,ts,agent_id,kind,space,to_id,ref) VALUES(?,?,?,?,?,?,?)`, id, e.TS, e.AgentID, e.Kind, e.Space, e.To, e.Ref)
	if err != nil {
		return 0, err
	}
	e.ID = id
	t.events = append(t.events, e)
	return id, nil
}

// rebind turns "?" into "$1", "$2"… outside quotes.
func rebind(q string) string {
	if !strings.Contains(q, "?") {
		return q
	}
	var b strings.Builder
	b.Grow(len(q) + 16)
	n, quoted := 0, false
	for i := 0; i < len(q); i++ {
		switch c := q[i]; {
		case c == '\'':
			quoted = !quoted
			b.WriteByte(c)
		case c == '?' && !quoted:
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}
