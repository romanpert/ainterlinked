package bus

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/romanpert/ainterlinked/internal/core"
)

// Events tell that something happened, to whom and its number, with no text
// of anyone's: what it says is asked for, with permission. A cursor resumes
// and doesn't confirm: receiving an event isn't having read the message.

// Event is one thing that happened.
type Event struct {
	Cursor string `json:"cursor"`
	Kind   string `json:"tipo"`
	Space  string `json:"espacio"`
	At     int64  `json:"cuando"`
	From   Origin `json:"origen"`
	// ForYou: it was addressed to this caller, not to the whole space.
	ForYou bool  `json:"para_ti"`
	Ref    int64 `json:"numero,omitempty"`
}

// Batch is what there was after a cursor. Restart means the cursor is of
// another database or older than what is kept: something may have been
// missed, so the state has to be asked for again.
type Batch struct {
	Events  []Event `json:"eventos"`
	Cursor  string  `json:"cursor"`
	Restart bool    `json:"reinicio,omitempty"`
}

const (
	eventsPerBatch = 200
	// MaxPoll is how long Poll may wait.
	MaxPoll = 25 * time.Second
)

// cursor is a place in an organization's events: the epoch of the database
// and a number. It isn't a permission: what is seen comes from the pass.
func (b *Bus) cursor(seq int64) string { return b.epoch + "." + strconv.FormatInt(seq, 10) }

func (b *Bus) parseCursor(s string) (seq int64, ok bool) {
	epoch, n, found := strings.Cut(s, ".")
	if !found || epoch != b.epoch {
		return 0, false
	}
	seq, err := strconv.ParseInt(n, 10, 64)
	return seq, err == nil && seq >= 0
}

// Poll returns what happened after a cursor ("" = from now on), waiting up
// to wait when there is nothing yet.
func (b *Bus) Poll(ctx context.Context, a Actor, since string, wait time.Duration) (Batch, error) {
	if err := b.mayListen(a); err != nil {
		b.denied(ctx, a, "eventos", "", err)
		return Batch{}, err
	}
	done, err := b.flows.open(a, b.limits.get(a.Org))
	if err != nil {
		return Batch{}, err
	}
	defer done()
	return b.poll(ctx, a, since, min(max(wait, 0), MaxPoll))
}

// Stream sends every batch to fn until the context ends, fn fails or the
// pass expires; the caller comes back with a new pass and the last cursor.
// An empty batch is sent now and then as a sign of life.
func (b *Bus) Stream(ctx context.Context, a Actor, since string, fn func(Batch) error) error {
	if err := b.mayListen(a); err != nil {
		b.denied(ctx, a, "eventos", "", err)
		return err
	}
	done, err := b.flows.open(a, b.limits.get(a.Org))
	if err != nil {
		return err
	}
	defer done()
	for first := true; ; first = false {
		left := a.Expires.Sub(b.now())
		if left <= 0 {
			return nil
		}
		wait := min(left, 10*time.Second)
		if first && since == "" {
			wait = 0 // say at once where "now" is, to resume from there
		}
		batch, err := b.poll(ctx, a, since, wait)
		if err != nil {
			return err
		}
		if err := fn(batch); err != nil {
			return err
		}
		since = batch.Cursor
	}
}

func (b *Bus) mayListen(a Actor) error {
	if err := a.check(); err != nil {
		return err
	}
	if a.Admin || !a.may(CapRead) {
		return refuse(CodeForbidden)
	}
	return nil
}

func (b *Bus) poll(ctx context.Context, a Actor, since string, wait time.Duration) (Batch, error) {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		bell := b.flows.bell(a.Org) // before looking, so nothing falls in between
		batch, err := b.eventsAfter(ctx, a, since)
		if err != nil || len(batch.Events) > 0 || batch.Restart || wait == 0 {
			return batch, err
		}
		since = batch.Cursor
		select {
		case <-bell:
		case <-deadline.C:
			return batch, nil
		case <-ctx.Done():
			return batch, ctx.Err()
		}
	}
}

func (b *Bus) eventsAfter(ctx context.Context, a Actor, since string) (Batch, error) {
	leave, err := b.gate.enter(ctx, a.Org, false)
	if err != nil {
		return Batch{}, err
	}
	defer leave()
	scope := core.Scope{Org: a.Org, Spaces: a.Spaces, Person: a.Person}
	runs := make([]string, 0, len(a.Spaces))
	for _, s := range a.Spaces {
		scope.Posts = append(scope.Posts, a.PostIn(s))
		runs = append(runs, a.RunIn(s))
	}
	out := Batch{Events: []Event{}}
	err = b.db.Read(ctx, scope, func(_ context.Context, tx core.Tx) error {
		l, err := admit(tx, a)
		if err != nil {
			return err
		}
		b.limits.set(a.Org, l)
		var top, purged int64
		if err := tx.QueryRow(`SELECT seq_events, purged_events FROM orgs`).Scan(&top, &purged); err != nil {
			return err
		}
		out.Cursor = b.cursor(top)
		if since == "" {
			return nil
		}
		from, ok := b.parseCursor(since)
		if !ok || from > top || from < purged {
			out.Restart = true
			return nil
		}
		if from == top {
			return nil
		}
		// Row security already leaves out what isn't for this caller; this
		// drops its own doings and what it sent to others.
		holes := strings.TrimSuffix(strings.Repeat("?,", len(scope.Posts)), ",")
		args := []any{from}
		for _, r := range runs {
			args = append(args, r)
		}
		for _, p := range scope.Posts {
			args = append(args, p)
		}
		rows, err := tx.Query(`SELECT e.id, e.kind, e.space, e.ts, e.to_id<>'', e.ref, e.agent_id, e.author, coalesce(p.kind,''), coalesce(p.person,''), coalesce(p.agent,'')
			FROM events e LEFT JOIN posts p ON p.id=e.agent_id
			WHERE e.id>? AND e.author NOT IN (`+holes+`) AND e.to_id IN ('',`+holes+`) ORDER BY e.id LIMIT ?`, append(args, eventsPerBatch)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e Event
			var id int64
			if err := rows.Scan(&id, &e.Kind, &e.Space, &e.At, &e.ForYou, &e.Ref, &e.From.Post, &e.From.Run, &e.From.Kind, &e.From.Person, &e.From.Agent); err != nil {
				return err
			}
			e.Cursor = b.cursor(id)
			out.Events = append(out.Events, e)
		}
		if len(out.Events) == eventsPerBatch { // there may be more
			out.Cursor = out.Events[eventsPerBatch-1].Cursor
		}
		return rows.Err()
	})
	if err != nil {
		return Batch{}, translate(err)
	}
	return out, nil
}

// flows are the callers waiting for events. They hold no connection: they
// wait in memory for their organization's bell.
type flows struct {
	mu    sync.Mutex
	bells map[string]chan struct{}
	count map[string]int // "org" and "org|persona"
	last  map[string]int64
}

func (f *flows) open(a Actor, l Limits) (func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.count == nil {
		f.count = map[string]int{}
	}
	org, person := a.Org, a.Org+"|"+a.Person
	if f.count[org] >= l.Streams || f.count[person] >= l.StreamsPerson {
		return nil, &Error{Code: CodeTooMany, Retry: 5 * time.Second}
	}
	f.count[org]++
	f.count[person]++
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, k := range []string{org, person} {
			if f.count[k]--; f.count[k] <= 0 {
				delete(f.count, k)
			}
		}
	}, nil
}

// bell is closed when something happens in an organization.
func (f *flows) bell(org string) <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.bells == nil {
		f.bells = map[string]chan struct{}{}
	}
	if f.bells[org] == nil {
		f.bells[org] = make(chan struct{})
	}
	return f.bells[org]
}

func (f *flows) ring(org string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.bells[org]; c != nil {
		close(c)
		delete(f.bells, org)
	}
}

func (f *flows) anyone() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bells) > 0
}

// Wake tells those waiting that an organization has news. The store calls it
// after each transaction that emitted (postgres.Config.Emitted).
func (b *Bus) Wake(org string) { b.flows.ring(org) }

// Look wakes whoever has news that Wake didn't announce: once a second, one
// question for every organization, and none when nobody is waiting.
func (b *Bus) Look(ctx context.Context) error {
	if !b.flows.anyone() {
		return nil
	}
	seqs, err := b.db.Sequences(ctx)
	if err != nil {
		return err
	}
	b.flows.mu.Lock()
	var news []string
	for org, n := range seqs {
		if b.flows.last[org] != n {
			news = append(news, org)
		}
	}
	b.flows.last = seqs
	b.flows.mu.Unlock()
	for _, org := range news {
		b.flows.ring(org)
	}
	return nil
}
