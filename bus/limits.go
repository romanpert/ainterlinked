package bus

import (
	"context"
	"encoding/json"
	"sync"
	"time"
)

// Limits are an organization's, read from its own row: there is no shared
// variable one of them could raise for all. They are counted by person, not
// by execution, or opening another one would start them over.
type Limits struct {
	OnlinePerPerson int   `json:"en_linea_persona"`
	Online          int   `json:"en_linea"`
	PerPerson       int   `json:"mensajes_minuto_persona"` // with their agents
	PerAgent        int   `json:"mensajes_minuto_agente"`
	PerThread       int   `json:"mensajes_minuto_hilo"`
	PerMinute       int   `json:"mensajes_minuto"`
	StreamsPerson   int   `json:"flujos_persona"`
	Streams         int   `json:"flujos"`
	BytesPerson     int64 `json:"texto_persona"`
	Bytes           int64 `json:"texto"`
}

// DefaultLimits are where an organization starts.
func DefaultLimits() Limits {
	return Limits{
		OnlinePerPerson: 40, Online: 200,
		PerPerson: 60, PerAgent: 30, PerThread: 30, PerMinute: 600,
		StreamsPerson: 5, Streams: 200,
		BytesPerson: 250 << 20, Bytes: 1 << 30,
	}
}

// parseLimits reads an organization's own over the defaults.
func parseLimits(raw []byte) (Limits, error) {
	l := DefaultLimits()
	if err := strictJSON(raw, &l); err != nil {
		return l, err
	}
	for _, n := range []int64{int64(l.OnlinePerPerson), int64(l.Online), int64(l.PerPerson), int64(l.PerAgent), int64(l.PerThread),
		int64(l.PerMinute), int64(l.StreamsPerson), int64(l.Streams), l.BytesPerson, l.Bytes} {
		if n < 1 {
			return l, badField("topes", nil)
		}
	}
	return l, nil
}

// known remembers each organization's limits from its last transaction, for
// what is refused before opening one.
type known struct {
	mu sync.Mutex
	m  map[string]Limits
}

func (k *known) get(org string) Limits {
	k.mu.Lock()
	defer k.mu.Unlock()
	if l, ok := k.m[org]; ok {
		return l
	}
	return DefaultLimits()
}

func (k *known) set(org string, l Limits) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.m == nil || len(k.m) > 10000 {
		k.m = map[string]Limits{}
	}
	k.m[org] = l
}

// rates are token buckets, one per thing counted, full at their per-minute
// limit. In memory: one copy of the service.
type rates struct {
	mu  sync.Mutex
	now func() time.Time
	m   map[string]bucket
}

type bucket struct {
	left float64
	per  int
	at   time.Time
}

type charge struct {
	key string // "org|what|who"
	per int    // a minute
}

// take spends one from every bucket, or from none and says when to return.
func (r *rates) take(list ...charge) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if len(r.m) > 50000 { // forget the ones that are full again
		for k, b := range r.m {
			if now.Sub(b.at) > time.Minute {
				delete(r.m, k)
			}
		}
	}
	next := make([]bucket, len(list))
	var wait time.Duration
	for i, c := range list {
		b, ok := r.m[c.key]
		if !ok {
			b = bucket{left: float64(c.per)}
		} else {
			b.left = min(float64(c.per), b.left+now.Sub(b.at).Minutes()*float64(c.per))
		}
		b.at, b.per = now, c.per
		if b.left < 1 {
			wait = max(wait, time.Duration((1-b.left)/float64(c.per)*float64(time.Minute)))
		}
		b.left--
		next[i] = b
	}
	if wait > 0 {
		return wait
	}
	if r.m == nil {
		r.m = map[string]bucket{}
	}
	for i, c := range list {
		r.m[c.key] = next[i]
	}
	return 0
}

// gate hands out the database's connections. One organization holds at most
// one writing and three reading; those waiting do so in memory, without a
// connection, and are served in turns between organizations, so a busy one
// makes itself wait and not the rest.
type gate struct {
	mu    sync.Mutex
	free  int
	orgs  map[string]*lane
	turns []string // organizations with someone waiting, next first
}

type lane struct {
	writing, reading int
	waiting          []*waiter
}

type waiter struct {
	write bool
	ready chan struct{}
	gone  bool
}

const (
	writersPerOrg = 1
	readersPerOrg = 3
	// maxWaiting bounds what one organization may keep in memory.
	maxWaiting = 200
	// maxWait is how long a request waits for its turn.
	maxWait = 5 * time.Second
)

func newGate(conns int) *gate { return &gate{free: conns, orgs: map[string]*lane{}} }

// enter waits for a turn and returns what gives it back.
func (g *gate) enter(ctx context.Context, org string, write bool) (func(), error) {
	g.mu.Lock()
	l := g.orgs[org]
	if l == nil {
		l = &lane{}
		g.orgs[org] = l
	}
	if len(l.waiting) >= maxWaiting {
		g.mu.Unlock()
		return nil, &Error{Code: CodeBusy, Retry: time.Second, why: "too many waiting"}
	}
	w := &waiter{write: write, ready: make(chan struct{})}
	if len(l.waiting) == 0 {
		g.turns = append(g.turns, org)
	}
	l.waiting = append(l.waiting, w)
	g.serve()
	g.mu.Unlock()

	leave := func() { g.leave(org, write) }
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case <-w.ready:
		return leave, nil
	case <-ctx.Done():
	case <-timer.C:
	}
	g.mu.Lock()
	select {
	case <-w.ready: // its turn came at the same moment
		g.mu.Unlock()
		leave()
	default:
		w.gone = true
		g.serve() // drop it from its line
		g.mu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, &Error{Code: CodeBusy, Retry: time.Second, why: "no turn in time"}
}

func (g *gate) leave(org string, write bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	l := g.orgs[org]
	if write {
		l.writing--
	} else {
		l.reading--
	}
	g.free++
	g.serve()
	g.drop(org)
}

// serve lets in whoever can go, one per organization and round: whoever was
// served goes to the end, and whoever wasn't keeps their place.
func (g *gate) serve() {
	for served := true; served; {
		served = false
		var first, last []string
		for _, org := range g.turns {
			l := g.orgs[org]
			in := l.next(g.free > 0)
			if in {
				g.free--
				served = true
			}
			switch {
			case len(l.waiting) == 0:
				g.drop(org)
			case in:
				last = append(last, org)
			default:
				first = append(first, org)
			}
		}
		g.turns = append(first, last...)
	}
}

// drop forgets an organization that holds nothing and waits for nothing.
func (g *gate) drop(org string) {
	if l := g.orgs[org]; l != nil && l.writing+l.reading+len(l.waiting) == 0 {
		delete(g.orgs, org)
	}
}

// next lets in the first one of the lane that fits, and drops those gone.
func (l *lane) next(free bool) bool {
	keep := l.waiting[:0]
	in := false
	for _, w := range l.waiting {
		fits := w.write && l.writing < writersPerOrg || !w.write && l.reading < readersPerOrg
		switch {
		case w.gone:
		case !in && free && fits:
			in = true
			if w.write {
				l.writing++
			} else {
				l.reading++
			}
			close(w.ready)
		default:
			keep = append(keep, w)
		}
	}
	l.waiting = keep
	return in
}

// limitsJSON is an organization's limits as stored.
func limitsJSON(l Limits) []byte {
	b, _ := json.Marshal(l)
	return b
}
