package core

import (
	"context"
	"database/sql"
	"errors"
)

// The rules of the bus are written once, over Tx, and run on two databases:
// SQLite for one machine (this package) and Postgres for many organizations
// (store/postgres). A backend supplies what differs between them: how a
// transaction is opened, who may see a row, how numbers are given out.
// docs/multiempresa.md, section 3, has the reasons.

// Backend opens transactions of ONE organization: there is no way to query
// without saying which.
type Backend interface {
	// Read runs fn in a transaction that can't write.
	Read(ctx context.Context, s Scope, fn func(ctx context.Context, tx Tx) error) error
	// Write runs fn in a transaction that no other write of the same
	// organization overlaps.
	Write(ctx context.Context, s Scope, fn func(ctx context.Context, tx Tx) error) error
}

// Scope is on whose behalf a transaction runs. In a service every field
// comes from a verified pass, never from a request. The local store has one
// organization and one user, and ignores it.
type Scope struct {
	Org string
	// Me is the post that acts: the mailbox a message leaves from. Empty in
	// a transaction that only reads.
	Me string
	// Posts are the mailboxes it may read.
	Posts []string
	// Spaces are those of the pass. None sees nothing: never "all of them".
	Spaces []string
	// Run and Person are recorded on what it writes: which execution wrote
	// it, and for whom.
	Run, Person string
}

// Tx is an open transaction. Placeholders are "?" on every backend.
type Tx interface {
	Querier
	Exec(query string, args ...any) (sql.Result, error)
	// NextID gives out the next number of a kind. Numbers of events are in
	// commit order and without gaps, so "everything after n" misses nothing.
	NextID(k Kind) (int64, error)
	// Emit appends an event and returns its number.
	Emit(e Event) (int64, error)
}

// Querier is the reading half of a Tx.
type Querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// Kind is something numbered. Its value is the table that holds it.
type Kind string

// The kinds of things with a number.
const (
	KindMessage  Kind = "messages"
	KindEvent    Kind = "events"
	KindHandover Kind = "handovers"
)

// ErrNested means a transaction was opened inside another one: on SQLite it
// would wait for itself, on Postgres for its own lock.
var ErrNested = errors.New("a transaction is already open here; pass it along instead of opening another")

// What a backend with many organizations can refuse a transaction for.
var (
	ErrNoOrg     = errors.New("no such organization")
	ErrSuspended = errors.New("the organization is suspended")
	// ErrBusy means the database didn't answer in time: worth trying again.
	ErrBusy = errors.New("the database is busy")
)

type inTx struct{}

// EnterTx marks ctx as inside a transaction, for backends to hand to fn. It
// fails with ErrNested when it already is.
func EnterTx(ctx context.Context) (context.Context, error) {
	if ctx.Value(inTx{}) != nil {
		return nil, ErrNested
	}
	return context.WithValue(ctx, inTx{}, true), nil
}

// The local store is a Backend.
var _ Backend = (*Store)(nil)

// Read implements Backend. Local transactions aren't scoped.
func (s *Store) Read(ctx context.Context, _ Scope, fn func(context.Context, Tx) error) error {
	return s.run(ctx, &sql.TxOptions{ReadOnly: true}, fn)
}

// Write implements Backend: SQLite has a single writer.
func (s *Store) Write(ctx context.Context, _ Scope, fn func(context.Context, Tx) error) error {
	return s.run(ctx, nil, fn)
}

func (s *Store) run(ctx context.Context, opt *sql.TxOptions, fn func(context.Context, Tx) error) error {
	inner, err := EnterTx(ctx)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, opt)
	if err != nil {
		return err
	}
	defer tx.Rollback() // a no-op once committed
	t := &sqliteTx{Tx: tx, readOnly: opt != nil && opt.ReadOnly, now: s.ms}
	if err := fn(inner, t); err != nil {
		return err
	}
	return tx.Commit()
}

// tx runs fn in a write transaction of the local store.
func (s *Store) tx(ctx context.Context, fn func(Tx) error) error {
	return s.Write(ctx, Scope{}, func(_ context.Context, tx Tx) error { return fn(tx) })
}

// reading adapts the local database to Querier for reads outside a
// transaction, keeping the caller's cancellation.
func (s *Store) reading(ctx context.Context) Querier { return dbQuerier{ctx, s.db} }

type dbQuerier struct {
	ctx context.Context
	db  *sql.DB
}

func (q dbQuerier) Query(query string, args ...any) (*sql.Rows, error) {
	return q.db.QueryContext(q.ctx, query, args...)
}

func (q dbQuerier) QueryRow(query string, args ...any) *sql.Row {
	return q.db.QueryRowContext(q.ctx, query, args...)
}

type sqliteTx struct {
	*sql.Tx
	readOnly bool
	now      func() int64
}

var errReadOnly = errors.New("a read transaction can't write")

// Exec refuses to write in a read transaction: SQLite itself would let it.
func (t *sqliteTx) Exec(query string, args ...any) (sql.Result, error) {
	if t.readOnly {
		return nil, errReadOnly
	}
	return t.Tx.Exec(query, args...)
}

// NextID follows AUTOINCREMENT's own counter, so an older binary that
// inserts without a number on the same database never gets one given here.
func (t *sqliteTx) NextID(k Kind) (int64, error) {
	if t.readOnly {
		return 0, errReadOnly
	}
	var id int64
	err := t.QueryRow(`SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name=?),0)+1`, string(k)).Scan(&id)
	return id, err
}

// Emit appends to the local feed, which people read: it keeps a name and a
// line of text.
func (t *sqliteTx) Emit(e Event) (int64, error) {
	id, err := t.NextID(KindEvent)
	if err != nil {
		return 0, err
	}
	if e.TS == 0 {
		e.TS = t.now()
	}
	_, err = t.Exec(`INSERT INTO events(id,ts,agent_id,agent_name,project,kind,summary,space,to_id,ref) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		id, e.TS, e.AgentID, e.Agent, oneLine(e.Project, 120), oneLine(e.Kind, 20), oneLine(e.Summary, 300), e.Space, e.To, e.Ref)
	return id, err
}
