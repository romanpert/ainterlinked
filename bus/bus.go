// Package bus is ainterlinked for many organizations: the rules of one
// machine's hub, with callers known by a signed pass instead of by process.
//
// A Go program embeds it with New; everyone else talks to the service
// (package server), which is this package over HTTP. What a caller may do is
// the table in methods.go: what isn't there doesn't exist.
package bus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/romanpert/ainterlinked/internal/core"
)

// Store is the database (store/postgres).
type Store interface {
	core.Backend
	// Admin is the same database as the administration role.
	Admin() core.Backend
	// Background is Admin on other connections: long work there doesn't
	// keep anyone from being revoked.
	Background() core.Backend
	// Due lists organizations with background work waiting.
	Due(ctx context.Context, now time.Time) ([]string, error)
	// Sequences is the last event number of each organization.
	Sequences(ctx context.Context) (map[string]int64, error)
	// Identity is which database this is, and its epoch.
	Identity(ctx context.Context) (base, epoch string, err error)
	// Export writes everything of an organization as JSON lines.
	Export(ctx context.Context, org string, w io.Writer) error
}

// Options tune a Bus.
type Options struct {
	// Conns is how many requests may use the database at once (0 = 17, the
	// store's everyday connections).
	Conns int
	// Now is the clock (nil = time.Now); tests move it.
	Now func() time.Time
	// Log gets what callers aren't told (nil = nothing).
	Log *slog.Logger
	// Ledger keeps erasures outside the database (nil = nowhere: a restored
	// copy would bring back what was erased).
	Ledger Ledger
	// Copies is how long the host keeps copies of the database, to say in
	// the receipt of an erasure until when they still hold it.
	Copies time.Duration
}

// Bus serves many organizations.
type Bus struct {
	db     Store
	now    func() time.Time
	log    *slog.Logger
	epoch  string
	gate   *gate
	rates  *rates
	limits known
	seen   seen
	alarm  alarm
	flows  flows
	ledger Ledger
	copies time.Duration

	exporting sync.Mutex
	erasing   chan struct{} // one person at a time (eraseNoted)
	refusals  sync.WaitGroup
}

// New returns a bus over a store that has been verified.
func New(ctx context.Context, db Store, o Options) (*Bus, error) {
	if o.Conns <= 0 {
		o.Conns = 17
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	_, epoch, err := db.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if o.Ledger == nil {
		o.Ledger = noLedger{}
	}
	return &Bus{db: db, seen: seen{since: o.Now().UnixMilli()}, now: o.Now, log: o.Log, epoch: epoch, gate: newGate(o.Conns), rates: &rates{now: o.Now},
		ledger: o.Ledger, copies: o.Copies, erasing: make(chan struct{}, 1)}, nil
}

// call is one request being served, inside its transaction.
type call struct {
	b      *Bus
	tx     core.Tx
	a      Actor
	method string
	space  string
	post   string // the caller's mailbox here
	run    string // this execution here
	limits Limits
}

func (c *call) ms() int64 { return c.b.now().UnixMilli() }

// Request is one call of a method.
type Request struct {
	Method string
	// Retry names this write: sent again with the same name it isn't done
	// twice. Needed by the methods that create something.
	Retry string
	// Body is the method's JSON.
	Body []byte
}

// Call runs a method for a caller and returns its answer, ready for JSON.
func (b *Bus) Call(ctx context.Context, a Actor, r Request) (any, error) {
	if err := a.check(); err != nil {
		return nil, err
	}
	if isAdminMethod(r.Method) {
		return b.callAdmin(ctx, a, r)
	}
	m, ok := methods[r.Method]
	if !ok {
		return nil, refuse(CodeNoMethod)
	}
	if a.Admin {
		return nil, refuse(CodeForbidden)
	}
	p := m.params()
	if err := decode(r.Body, p); err != nil {
		return nil, err
	}
	space := p.in()
	out, err := b.serve(ctx, a, m, r, p, space)
	if err != nil {
		b.denied(ctx, a, r.Method, space, err)
		return nil, err
	}
	return out, nil
}

// decode reads a request strictly: a field nobody reads ("from", "by") is an
// error in the caller, and silence would hide it.
func decode(body []byte, into any) error {
	if len(body) == 0 {
		body = []byte("{}")
	}
	if err := strictJSON(body, into); err != nil {
		return badField("", err)
	}
	return nil
}

func (b *Bus) serve(ctx context.Context, a Actor, m method, r Request, p params, space string) (any, error) {
	if !a.may(m.cap) {
		return nil, refuse(CodeForbidden)
	}
	if !slices.Contains(a.Spaces, space) {
		return nil, refuse(CodeSpace)
	}
	if m.write {
		l := b.limits.get(a.Org)
		// Everything written stays for days, even a change of state.
		list := []charge{{a.Org + "|escrituras|", l.Writes, 1}, {a.Org + "|escrituras|" + a.Person, l.WritesPerson, 1}}
		if m.creates {
			if !validRef.MatchString(r.Retry) || len(r.Retry) < 8 {
				return nil, badField("Idempotency-Key", nil)
			}
			list = append(list, charge{a.Org + "|org|", l.PerMinute, 1},
				charge{a.Org + "|persona|" + a.Person, l.PerPerson, 1},
				charge{a.Org + "|puesto|" + a.PostIn(space), l.PerAgent, 1})
		}
		if wait := b.rates.take(list...); wait > 0 {
			return nil, &Error{Code: CodeTooMany, Retry: wait}
		}
	}
	use := reading
	if m.write {
		use = writing
	}
	leave, err := b.gate.enter(ctx, a.Org, a.Person, use)
	if err != nil {
		return nil, err
	}
	defer leave()

	c := &call{b: b, a: a, method: r.Method, space: space, post: a.PostIn(space), run: a.RunIn(space)}
	scope := core.Scope{Org: a.Org, Me: c.post, Posts: []string{c.post}, Spaces: []string{space}, Run: c.run, Person: a.Person}
	in := b.db.Read
	if m.write {
		in = b.db.Write
	}
	var out any
	err = in(ctx, scope, func(_ context.Context, tx core.Tx) error {
		c.tx = tx
		var err error
		if c.limits, err = admit(tx, a); err != nil {
			return err
		}
		b.limits.set(a.Org, c.limits)
		b.seen.touch(a.Org, c.run, c.ms()) // any request is a sign of life
		if !m.enters {
			if err := c.hasEntered(); err != nil {
				return err
			}
		}
		var hash string
		if m.creates {
			sum := sha256.Sum256(r.Body)
			hash = hex.EncodeToString(sum[:])
			if ref, again, err := c.retried(r.Retry, hash); err != nil || again {
				out = map[string]any{"numero": ref, "repetido": true}
				return err
			}
		}
		var ref int64
		if out, ref, err = m.run(c, p); err != nil {
			return err
		}
		if m.creates {
			if err := c.keepRetry(r.Retry, hash, ref); err != nil {
				return err
			}
		}
		if m.write && !m.quiet {
			return audit(tx, c.ms(), a, r.Method, space, ref, "")
		}
		return nil
	})
	if err != nil {
		return nil, translate(err)
	}
	return out, nil
}

// admit reads the organization's limits and refuses a pass signed before its
// person, execution or session was revoked, or of a person who was erased.
func admit(tx core.Querier, a Actor) (Limits, error) {
	var raw []byte
	if err := tx.QueryRow(`SELECT limits FROM orgs`).Scan(&raw); err != nil {
		return Limits{}, err
	}
	if err := a.stillGood(tx); err != nil {
		return Limits{}, err
	}
	return parseLimits(raw)
}

// stillGood refuses a pass whose person was erased, or whose person,
// execution or session was revoked after it was signed. Every pass goes
// through here, of administration too.
func (a Actor) stillGood(tx core.Querier) error {
	var before int64
	var erased int
	err := tx.QueryRow(`SELECT
		(SELECT coalesce(max(before),-1) FROM revocations WHERE (kind='persona' AND value=?) OR (kind='run' AND value=?) OR (kind='sesion' AND value=?)),
		(SELECT count(*) FROM erased WHERE person=?)`, a.Person, a.Run, a.sessionHash(), a.Person).Scan(&before, &erased)
	if err != nil {
		return err
	}
	if erased > 0 || a.signedBy(before) {
		return refuse(CodeRevoked)
	}
	return nil
}

// signedBy says if a pass may be from before a revocation (-1 = there is
// none). The signer's clock may be ahead by what Verify allows, so one dated
// just after it counts too; a new one is good once those seconds are over.
func (a Actor) signedBy(before int64) bool {
	return before >= 0 && a.IssuedAt.UnixMilli() <= before+clockSkew.Milliseconds()
}

func (c *call) hasEntered() error {
	var n int
	if err := c.tx.QueryRow(`SELECT count(*) FROM posts WHERE id=?`, c.post).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return refuse(CodeNotEntered)
	}
	return nil
}

// retried finds what an earlier request with the same name created. The
// answer isn't kept, only its number.
func (c *call) retried(key, hash string) (ref int64, again bool, err error) {
	var had string
	err = c.tx.QueryRow(`SELECT hash, ref FROM retries WHERE method=? AND key=?`, c.method, key).Scan(&had, &ref)
	switch {
	case errors.Is(err, errNoRows):
		return 0, false, nil
	case err != nil:
		return 0, false, err
	case had != hash:
		return 0, false, refuse(CodeOtherRetry)
	}
	return ref, true, nil
}

func (c *call) keepRetry(key, hash string, ref int64) error {
	_, err := c.tx.Exec(`INSERT INTO retries(post,method,key,hash,ref,created_at) VALUES(?,?,?,?,?,?)`, c.post, c.method, key, hash, ref, c.ms())
	return err
}

// translate turns the errors of the rules and of the store into codes. One
// that isn't expected stays internal: its text is for the log.
func translate(err error) error {
	var e *Error
	switch {
	case errors.As(err, &e):
		return err
	case errors.Is(err, core.ErrNoMessage):
		return refuse(CodeNotFound)
	case errors.Is(err, core.ErrBadTopic), errors.Is(err, core.ErrTooManyTopics):
		return badField("temas", err)
	case errors.Is(err, core.ErrNoOrg), errors.Is(err, core.ErrSuspended):
		return refuse(CodeSuspended)
	case errors.Is(err, core.ErrBusy):
		return &Error{Code: CodeBusy, Retry: time.Second, err: err}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	return internal(err)
}

// audit records who did what, without any text. code is why it was refused.
func audit(tx core.Tx, now int64, a Actor, method, space string, ref int64, code Code) error {
	_, err := tx.Exec(`INSERT INTO audit(ts,iss,kind,person,agent,run,sid_hash,method,space,ref,code) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		now, a.Issuer, a.Kind, a.Person, a.Agent, a.Run, a.sessionHash(), method, space, ref, string(code))
	return err
}

// refusalWait is how long a refusal waits to be on record before it is
// answered. An organization busy writing would otherwise make whoever asked
// give up without knowing they were told no.
var refusalWait = 300 * time.Millisecond

// Settle waits until the refusals answered are on record: before closing the
// database.
func (b *Bus) Settle() { b.refusals.Wait() }

// denied records a refusal in a transaction of its own, since the request's
// was undone. Only those a valid pass can explain: one that doesn't verify
// proves nothing about the organization it names.
func (b *Bus) denied(ctx context.Context, a Actor, method, space string, why error) {
	code := CodeOf(why)
	switch code {
	case CodeForbidden, CodeSpace, CodeRevoked, CodeNotFound, CodeNoTarget, CodeAmbiguous, CodeFull, CodeBadPass:
	case CodeInternal:
		b.log.Error("request failed", "metodo", method, "org", a.Org, "error", why)
		return
	default:
		return
	}
	// Refusals are cheap to cause: past a rate they go to the log only.
	if b.rates.take(charge{a.Org + "|negadas|" + a.Person, 60, 1}) > 0 {
		return
	}
	if !validRef.MatchString(space) {
		space = ""
	}
	done := make(chan struct{})
	b.refusals.Add(1)
	go func() {
		defer b.refusals.Done()
		defer close(done)
		b.recordDenied(context.WithoutCancel(ctx), a, method, space, code)
	}()
	select {
	case <-done:
	case <-time.After(refusalWait):
	}
}

func (b *Bus) recordDenied(ctx context.Context, a Actor, method, space string, code Code) {
	ctx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()
	leave, err := b.gate.enter(ctx, a.Org, a.Person, writing)
	if err != nil {
		b.log.Warn("a refusal wasn't recorded", "metodo", method, "org", a.Org, "codigo", string(code), "error", err)
		return
	}
	defer leave()
	err = b.db.Write(ctx, core.Scope{Org: a.Org, Run: a.Run, Person: a.Person}, func(_ context.Context, tx core.Tx) error {
		// Someone erased who still knocks mustn't get their name back here.
		var erased int
		if err := tx.QueryRow(`SELECT count(*) FROM erased WHERE person=?`, a.Person).Scan(&erased); err != nil || erased > 0 {
			return err
		}
		return audit(tx, b.now().UnixMilli(), a, method, space, 0, code)
	})
	if err != nil && !errors.Is(err, core.ErrSuspended) && !errors.Is(err, core.ErrNoOrg) {
		b.log.Error("a refusal wasn't recorded", "metodo", method, "org", a.Org, "error", err)
	}
}

// raw is an answer kept as JSON.
func raw(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
