package bus

import (
	"context"
	"math/rand/v2"
	"slices"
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

// spread is how far apart those waiting look when something concerns a
// whole space. All of them at once would make everyone else wait.
const spread = 3 * time.Second

// Poll returns what happened after a cursor ("" = from now on), waiting up
// to wait when there is nothing yet.
func (b *Bus) Poll(ctx context.Context, a Actor, since string, wait time.Duration) (Batch, error) {
	if err := b.mayListen(a); err != nil {
		b.denied(ctx, a, "eventos", "", err)
		return Batch{}, err
	}
	l, err := b.flows.open(a, b.limits.get(a.Org))
	if err != nil {
		return Batch{}, err
	}
	defer b.flows.close(l)
	return b.listen(ctx, a, l, since, min(max(wait, 0), MaxPoll), true)
}

// Stream sends every batch to fn until the context ends, fn fails or the
// pass expires; the caller comes back with a new pass and the last cursor.
// An empty batch is sent now and then as a sign of life.
func (b *Bus) Stream(ctx context.Context, a Actor, since string, fn func(Batch) error) error {
	if err := b.mayListen(a); err != nil {
		b.denied(ctx, a, "eventos", "", err)
		return err
	}
	l, err := b.flows.open(a, b.limits.get(a.Org))
	if err != nil {
		return err
	}
	defer b.flows.close(l)
	look := true
	for first := true; ; first = false {
		left := a.Expires.Sub(b.now())
		if left <= 0 {
			return nil
		}
		wait := min(left, 10*time.Second)
		if first && since == "" {
			wait = 0 // say at once where "now" is, to resume from there
		}
		batch, err := b.listen(ctx, a, l, since, wait, look)
		if err != nil {
			return err
		}
		if err := fn(batch); err != nil {
			return err
		}
		since = batch.Cursor
		// What came after that look has rung. Without news it looks anyway,
		// and so finds out that the pass was revoked.
		look = len(batch.Events) == 0 || len(batch.Events) == eventsPerBatch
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

// listen returns what there is after a cursor, or waits for it. look false
// means it was just looked at: only a ring is worth another look.
func (b *Bus) listen(ctx context.Context, a Actor, l *listener, since string, wait time.Duration, look bool) (Batch, error) {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	batch := Batch{Events: []Event{}, Cursor: since}
	for {
		if look {
			l.quiet() // before looking, so nothing falls in between
			next, err := b.eventsAfter(ctx, a, since)
			switch {
			case CodeOf(err) == CodeBusy && err != nil && wait > 0 && since != "":
				l.ring(l.soon) // the service is full, the stream isn't broken: again in a while
			case err != nil || len(next.Events) > 0 || next.Restart || wait == 0:
				return next, err
			default:
				batch, since = next, next.Cursor
			}
		}
		look = true
		select {
		case <-l.now:
		case <-l.soon:
			select {
			case <-l.now:
			case <-time.After(rand.N(spread)):
			case <-deadline.C:
				return batch, nil
			case <-ctx.Done():
				return batch, ctx.Err()
			}
		case <-deadline.C:
			return batch, nil
		case <-ctx.Done():
			return batch, ctx.Err()
		}
	}
}

func (b *Bus) eventsAfter(ctx context.Context, a Actor, since string) (Batch, error) {
	leave, err := b.gate.enter(ctx, a.Org, a.Person, looking)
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
		// Who only listens is here too: without this they'd be taken for
		// gone, and what is sent to everyone would skip them.
		for _, run := range runs {
			b.seen.touch(a.Org, run, b.now().UnixMilli())
		}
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
// wait in memory to be rung.
type flows struct {
	mu        sync.Mutex
	listeners map[string]map[*listener]bool // by organization
	count     map[string]int                // "org|persona"
	announced map[string]int64              // the last event of each that rang
}

// listener is one of them. A ring while it is busy isn't lost.
type listener struct {
	org, person   string
	posts, spaces []string
	now           chan struct{} // something for them
	soon          chan struct{} // something for their whole space
}

func (l *listener) ring(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default: // it has rung already
	}
}

func (l *listener) quiet() {
	for _, c := range []chan struct{}{l.now, l.soon} {
		select {
		case <-c:
		default:
		}
	}
}

func (f *flows) open(a Actor, lim Limits) (*listener, error) {
	l := &listener{org: a.Org, person: a.Org + "|" + a.Person, spaces: a.Spaces, now: make(chan struct{}, 1), soon: make(chan struct{}, 1)}
	for _, s := range a.Spaces {
		l.posts = append(l.posts, a.PostIn(s))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listeners == nil {
		f.listeners, f.count, f.announced = map[string]map[*listener]bool{}, map[string]int{}, map[string]int64{}
	}
	if len(f.listeners[l.org]) >= lim.Streams || f.count[l.person] >= lim.StreamsPerson {
		return nil, &Error{Code: CodeTooMany, Retry: 5 * time.Second}
	}
	if f.listeners[l.org] == nil {
		f.listeners[l.org] = map[*listener]bool{}
	}
	f.listeners[l.org][l] = true
	f.count[l.person]++
	return l, nil
}

func (f *flows) close(l *listener) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if delete(f.listeners[l.org], l); len(f.listeners[l.org]) == 0 {
		delete(f.listeners, l.org)
	}
	if f.count[l.person]--; f.count[l.person] <= 0 {
		delete(f.count, l.person)
	}
}

// Announce rings those an organization's new events are for: at once for
// what is sent to them, and spread out for what concerns a space. The store
// calls it after each transaction that emitted (postgres.Config.Emitted).
func (b *Bus) Announce(org string, events []core.Event) {
	f := &b.flows
	f.mu.Lock()
	defer f.mu.Unlock()
	for l := range f.listeners[org] {
		for _, e := range events {
			if e.To != "" && slices.Contains(l.posts, e.To) {
				l.ring(l.now)
			} else if e.To == "" && slices.Contains(l.spaces, e.Space) {
				l.ring(l.soon)
			}
		}
	}
	if f.announced != nil && len(events) > 0 {
		f.announced[org] = max(f.announced[org], events[len(events)-1].ID)
	}
}

// Wake makes everyone waiting in an organization look now: it was stopped,
// or someone was revoked.
func (b *Bus) Wake(org string) {
	b.flows.mu.Lock()
	defer b.flows.mu.Unlock()
	for l := range b.flows.listeners[org] {
		l.ring(l.now)
	}
}

// Look rings for news nobody announced: once a second, one question for
// every organization, and none when nobody is waiting.
func (b *Bus) Look(ctx context.Context) error {
	f := &b.flows
	f.mu.Lock()
	anyone := len(f.listeners) > 0
	f.mu.Unlock()
	if !anyone {
		return nil
	}
	seqs, err := b.db.Sequences(ctx)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for org, n := range seqs {
		if n <= f.announced[org] {
			continue
		}
		f.announced[org] = n
		for l := range f.listeners[org] {
			l.ring(l.soon)
		}
	}
	return nil
}
