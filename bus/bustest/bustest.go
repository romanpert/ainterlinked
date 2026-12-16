// Package bustest signs passes and runs a bus over a throwaway Postgres, for
// the tests of bus and of server.
package bustest

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/romanpert/ainterlinked/bus"
	"github.com/romanpert/ainterlinked/internal/core"
	"github.com/romanpert/ainterlinked/store/postgres/pgtest"
)

// Audience of the test passes.
const Audience = "ainterlinked:prueba"

// Clock is a clock tests move. It starts now: Postgres has its own.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// Now is the time.
func (c *Clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

// Add moves it forward.
func (c *Clock) Add(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.now = c.now.Add(d) }

// World is a bus with a host that signs passes.
type World struct {
	T     testing.TB
	DB    *pgtest.Database
	Bus   *bus.Bus
	Ring  *bus.Keyring
	Clock *Clock
	// Keys of the host: everyday and administration.
	Everyday, Admin ed25519.PrivateKey
	id              string
	n               int
	mu              sync.Mutex
}

// Key makes a key pair from a name, the same each time.
func Key(name string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte("prueba " + name))
	return ed25519.NewKeyFromSeed(seed[:])
}

// Public is the public half.
func Public(k ed25519.PrivateKey) ed25519.PublicKey { return k.Public().(ed25519.PublicKey) }

var signers atomic.Int64

// Signer is only the host: it signs passes, for a bus that is elsewhere.
func Signer(t testing.TB) *World {
	return &World{T: t, Clock: &Clock{now: time.Now()}, Everyday: Key("diaria"), Admin: Key("administracion"), id: strconv.FormatInt(signers.Add(1), 10)}
}

// New starts a world with no organizations.
func New(t testing.TB, o bus.Options) *World {
	t.Helper()
	w := Signer(t)
	w.DB = pgtest.New(t, func(org string, events []core.Event) {
		if w.Bus != nil {
			w.Bus.Announce(org, events)
		}
	})
	o.Now = w.Clock.Now
	var err error
	if w.Bus, err = bus.New(context.Background(), w.DB, o); err != nil {
		t.Fatal(err)
	}
	w.Ring, err = bus.NewKeyring(Audience, []bus.Key{
		{Issuer: "core", ID: "1", Public: Public(w.Everyday), Orgs: []string{"*"}, Caps: []string{bus.CapRead, bus.CapAct}},
		{Issuer: "core", ID: "a", Public: Public(w.Admin), Orgs: []string{"*"}, Caps: bus.AdminMethods(), Admin: true},
	}, w.Clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// Claims of a pass, by their names on the wire.
type Claims map[string]any

// Sign makes a pass as a host does.
func Sign(k ed25519.PrivateKey, header, claims Claims) string {
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	head := enc(header) + "." + enc(claims)
	return head + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(k, []byte(head)))
}

func (w *World) jti() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.n++
	return "jti-" + w.id + "-" + strconv.Itoa(w.n)
}

// Everyone's claims, to be changed by a test.
func (w *World) Claims(org, kind, person, agent string, spaces ...string) Claims {
	c := Claims{"iss": "core", "aud": Audience, "org": org, "kind": kind, "sub": person, "spaces": spaces, "caps": []string{bus.CapRead, bus.CapAct},
		"iat": w.Clock.Now().Unix(), "exp": w.Clock.Now().Add(5 * time.Minute).Unix(), "jti": w.jti()}
	if agent != "" {
		c["agent"], c["run"], c["sid"] = agent, "run-"+person+"-"+agent, "sid-"+person
	}
	return c
}

// Pass signs everyday claims.
func (w *World) Pass(c Claims) string {
	return Sign(w.Everyday, Claims{"alg": "EdDSA", "kid": "1"}, c)
}

// AdminPass signs an operation for one body.
func (w *World) AdminPass(org, op string, body []byte) string {
	sum := sha256.Sum256(body)
	return Sign(w.Admin, Claims{"alg": "EdDSA", "kid": "a"}, Claims{"iss": "core", "aud": Audience, "org": org, "kind": "persona", "sub": "admin",
		"caps": []string{op}, "iat": w.Clock.Now().Unix(), "exp": w.Clock.Now().Add(time.Minute).Unix(), "jti": w.jti(), "digest": hex.EncodeToString(sum[:])})
}

// Do runs an administration operation.
func (w *World) Do(org, op, body string) (any, error) {
	a, err := w.Ring.Verify(w.AdminPass(org, op, []byte(body)))
	if err != nil {
		return nil, err
	}
	return w.Bus.Call(context.Background(), a, bus.Request{Method: op, Body: []byte(body)})
}

// Org registers an organization.
func (w *World) Org(org string) {
	w.T.Helper()
	if _, err := w.Do(org, bus.OpCreate, `{}`); err != nil {
		w.T.Fatal(err)
	}
}

// Caller is someone who signs in again for each call, as the client does.
type Caller struct {
	W      *World
	Space  string
	Claims func() Claims
}

// Who returns a caller in the first of its spaces.
func (w *World) Who(org, kind, person, agent string, spaces ...string) *Caller {
	return &Caller{W: w, Space: spaces[0], Claims: func() Claims { return w.Claims(org, kind, person, agent, spaces...) }}
}

// Run is the same agent in another execution.
func (c *Caller) Run(run string) *Caller {
	return &Caller{W: c.W, Space: c.Space, Claims: func() Claims {
		x := c.Claims()
		x["run"], x["sid"] = run, "sid-"+run
		return x
	}}
}

// In is the same caller in another of its spaces.
func (c *Caller) In(space string) *Caller { return &Caller{W: c.W, Space: space, Claims: c.Claims} }

// Actor verifies a fresh pass.
func (c *Caller) Actor() bus.Actor {
	c.W.T.Helper()
	a, err := c.W.Ring.Verify(c.W.Pass(c.Claims()))
	if err != nil {
		c.W.T.Fatal(err)
	}
	return a
}

// Args are a request's fields.
type Args map[string]any

// Try calls a method and gives back its answer as plain JSON values.
func (c *Caller) Try(method string, args Args) (map[string]any, error) {
	c.W.T.Helper()
	body := map[string]any{"espacio": c.Space}
	retry := "reintento-" + c.W.jti()
	for k, v := range args {
		if k == "clave" {
			retry = v.(string)
			continue
		}
		body[k] = v
	}
	raw, err := json.Marshal(body)
	if err != nil {
		c.W.T.Fatal(err)
	}
	out, err := c.W.Bus.Call(context.Background(), c.Actor(), bus.Request{Method: method, Retry: retry, Body: raw})
	if err != nil {
		return nil, err
	}
	raw, _ = json.Marshal(out)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		c.W.T.Fatal(err)
	}
	return m, nil
}

// Call is Try that must work.
func (c *Caller) Call(method string, args Args) map[string]any {
	c.W.T.Helper()
	m, err := c.Try(method, args)
	if err != nil {
		c.W.T.Fatalf("%s: %v", method, err)
	}
	return m
}

// Enter enters the space.
func (c *Caller) Enter(name string) *Caller {
	c.W.T.Helper()
	c.Call("entrar", Args{"nombre": name})
	return c
}

// Send sends and returns the message's number.
func (c *Caller) Send(to, body string) int64 {
	c.W.T.Helper()
	return int64(c.Call("enviar", Args{"a": to, "cuerpo": body})["numero"].(float64))
}

// Inbox are the bodies of the unread mail.
func (c *Caller) Inbox() []string {
	c.W.T.Helper()
	return Bodies(c.Call("buzon", nil))
}

// Bodies of an answer with messages.
func Bodies(m map[string]any) []string {
	out := []string{}
	for _, x := range m["mensajes"].([]any) {
		out = append(out, x.(map[string]any)["texto_ajeno"].(map[string]any)["cuerpo"].(string))
	}
	return out
}
