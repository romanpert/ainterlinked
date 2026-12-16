package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/romanpert/ainterlinked/bus"
	"github.com/romanpert/ainterlinked/bus/bustest"
	"github.com/romanpert/ainterlinked/internal/core"
	"github.com/romanpert/ainterlinked/internal/hub"
	"github.com/romanpert/ainterlinked/store/postgres"
	"github.com/romanpert/ainterlinked/store/postgres/pgtest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.Drop()
	os.Exit(code)
}

var ctx = context.Background()

// remote is a service running on a port of its own, and a host that signs.
type remote struct {
	t    testing.TB
	db   *pgtest.Database
	cfg  Config
	url  string
	log  *bytes.Buffer
	stop func() error
	sign *bustest.World // only its clock and its signatures
}

func config(t testing.TB) Config {
	pub := func(k ed25519.PrivateKey) string { return base64.RawURLEncoding.EncodeToString(bustest.Public(k)) }
	return Config{Audience: bustest.Audience, State: filepath.Join(t.TempDir(), "estado.json"), CopiesDays: 30, Keys: []Key{
		{Issuer: "core", ID: "1", Public: pub(bustest.Key("diaria")), Orgs: []string{"*"}, Caps: []string{"leer", "actuar"}},
		{Issuer: "core", ID: "a", Public: pub(bustest.Key("administracion")), Orgs: []string{"*"}, Caps: bus.AdminMethods(), Admin: true},
	}}
}

// start runs the service over a database. Its log is kept, to look in it.
func start(t testing.TB, db *pgtest.Database, cfg Config) (*remote, error) {
	t.Helper()
	log := &bytes.Buffer{}
	s, err := New(ctx, cfg, Database{App: db.AppDSN, Admin: db.AdminDSN}, slog.New(slog.NewTextHandler(log, nil)))
	if err != nil {
		return nil, err
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- s.Run(c, l) }()
	var result error
	stopped := false
	r := &remote{t: t, db: db, cfg: cfg, url: "http://" + l.Addr().String(), log: log, sign: bustest.Signer(t)}
	r.stop = func() error {
		if !stopped {
			stopped = true
			cancel()
			result = errors.Join(<-done, s.Close())
		}
		return result
	}
	t.Cleanup(func() { _ = r.stop() })
	return r, nil
}

func running(t testing.TB) *remote {
	t.Helper()
	r, err := start(t, pgtest.New(t, nil), config(t))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

type reply struct {
	status int
	header http.Header
	body   map[string]any
}

func (r reply) code() string {
	e, _ := r.body["error"].(map[string]any)
	s, _ := e["codigo"].(string)
	return s
}

func (r *remote) post(method, pass, retry, body string) reply {
	r.t.Helper()
	req, _ := http.NewRequest("POST", r.url+"/v1/"+url.PathEscape(method), strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+pass)
	if retry != "" {
		req.Header.Set("Idempotency-Key", retry)
	}
	return r.do(req)
}

func (r *remote) do(req *http.Request) reply {
	r.t.Helper()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer res.Body.Close()
	out := reply{status: res.StatusCode, header: res.Header}
	raw, _ := io.ReadAll(res.Body)
	if err := json.Unmarshal(raw, &out.body); err != nil {
		r.t.Fatalf("%s: %q", req.URL.Path, raw)
	}
	return out
}

func (r *remote) admin(org, op, body string) reply {
	r.t.Helper()
	return r.post(op, r.sign.AdminPass(org, op, []byte(body)), "", body)
}

func (r *remote) pass(org, kind, person, agent string) string {
	return r.sign.Pass(r.sign.Claims(org, kind, person, agent, "asm:1"))
}

func (r *remote) org(org string) {
	r.t.Helper()
	if a := r.admin(org, bus.OpCreate, `{}`); a.status != 200 {
		r.t.Fatalf("%+v", a)
	}
}

func (r *remote) enter(org, kind, person, agent string) map[string]any {
	r.t.Helper()
	a := r.post("entrar", r.pass(org, kind, person, agent), "", `{"espacio":"asm:1","nombre":"`+person+`"}`)
	if a.status != 200 {
		r.t.Fatalf("%+v", a)
	}
	return a.body
}

// localOnly are the local hub's methods that the service doesn't offer.
var localOnly = []string{
	// They say who someone is, or read what isn't the caller's.
	"depart", "agent", "resolve", "messages", "note", "feed", "facts",
	// Waiting goes by events.
	"wait", "waiters",
	// Of one machine: its processes, its spending, its load.
	"trespass", "turn", "wake", "spend", "budget", "get_budget", "shared", "get_shared", "machine", "machine_sample",
	// The board and reservations: the first version doesn't have them.
	"task_create", "tasks", "task_list", "task_archive", "task_update", "task_claim", "task_want", "task_next", "boards", "stale_tasks",
	"reserve", "release", "locks", "check_file", "touch_file",
}

// Every method of the local hub is either offered under its own name here or
// left out on purpose. A new one fails until someone has thought about it.
func TestEveryMethodIsClassified(t *testing.T) {
	served := map[string]string{
		"register": "entrar", "status": "estado", "leave": "salir", "agents": "participantes",
		"send": "enviar", "inbox": "buzon", "unread": "entrar", "thread": "hilo", "threads": "hilos",
		"topics": "temas", "prefs": "preferencias", "set_prefs": "preferencias",
		"handovers": "relevos", "handover": "relevo", "handover_note": "dejar_relevo",
	}
	here := append(bus.Methods(), "eventos")
	store, err := core.Open(filepath.Join(t.TempDir(), "hub.db"), core.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var unknown []string
	for name := range hub.Methods(store) {
		to, ok := served[name]
		switch {
		case ok && !slices.Contains(here, to):
			t.Errorf("%s is said to be %s here, which doesn't exist", name, to)
		case !ok && !slices.Contains(localOnly, name):
			unknown = append(unknown, name)
		case slices.Contains(here, name) || slices.Contains(bus.AdminMethods(), name):
			t.Errorf("%s is the local hub's and is served here", name)
		}
	}
	slices.Sort(unknown)
	if len(unknown) > 0 {
		t.Errorf("nobody has said whether the service offers these: %q", unknown)
	}
}

func TestTwoOrganizationsOverHTTP(t *testing.T) {
	r := running(t)
	for _, org := range []string{"una", "otra"} {
		r.org(org)
		r.enter(org, "persona", "bea", "")
		r.enter(org, "agente", "ana", "director")
		a := r.post("enviar", r.pass(org, "agente", "ana", "director"), "misma-clave", `{"espacio":"asm:1","a":"persona:bea","cuerpo":"de `+org+`"}`)
		if a.status != 200 || a.body["numero"] != 1.0 {
			t.Fatalf("%s: %+v", org, a)
		}
	}
	for _, org := range []string{"una", "otra"} {
		a := r.post("buzon", r.pass(org, "persona", "bea", ""), "", `{"espacio":"asm:1"}`)
		if got := bustest.Bodies(a.body); len(got) != 1 || got[0] != "de "+org {
			t.Errorf("%s: %q", org, got)
		}
	}
}

func TestWhatHTTPRefuses(t *testing.T) {
	r := running(t)
	r.org("una")
	r.enter("una", "agente", "ana", "director")
	pass := func() string { return r.pass("una", "agente", "ana", "director") }
	for name, c := range map[string]struct {
		got    reply
		status int
		code   bus.Code
	}{
		"without a pass":            {r.post("buzon", "", "", `{}`), 401, bus.CodeBadPass},
		"a method that isn't":       {r.post("messages", pass(), "", `{}`), 404, bus.CodeNoMethod},
		"administration":            {r.post(bus.OpErase, pass(), "", `{}`), 403, bus.CodeForbidden},
		"a space not in the pass":   {r.post("buzon", pass(), "", `{"espacio":"asm:2"}`), 403, bus.CodeSpace},
		"nonsense":                  {r.post("buzon", pass(), "", `{"espacio":`), 400, bus.CodeBadInput},
		"two requests in one":       {r.post("buzon", pass(), "", `{"espacio":"asm:1"}{"espacio":"asm:1"}`), 400, bus.CodeBadInput},
		"a write without its name":  {r.post("enviar", pass(), "", `{"espacio":"asm:1","a":"*","cuerpo":"x"}`), 400, bus.CodeBadInput},
		"more than 64 KB":           {r.post("enviar", pass(), "clave-larga", `{"espacio":"asm:1","a":"*","cuerpo":"`+strings.Repeat("a", MaxBody)+`"}`), 413, bus.CodeBadInput},
		"an unknown organization":   {r.post("buzon", r.pass("nadie", "persona", "ana", ""), "", `{"espacio":"asm:1"}`), 403, bus.CodeSuspended},
		"a thread that isn't there": {r.post("hilo", pass(), "", `{"espacio":"asm:1","numero":9}`), 404, bus.CodeNotFound},
	} {
		if c.got.status != c.status || c.got.code() != string(c.code) {
			t.Errorf("%s: %d %s, want %d %s", name, c.got.status, c.got.code(), c.status, c.code)
		}
		if e, _ := c.got.body["error"].(map[string]any); len(e) > 2 {
			t.Errorf("%s: it says more than a code: %v", name, e)
		}
	}
	if a := r.admin("una", bus.OpLimits, `{"topes":{"mensajes_minuto_persona":1}}`); a.status != 200 {
		t.Fatalf("%+v", a)
	}
	r.enter("una", "persona", "bea", "")
	send := func(key string) reply {
		return r.post("enviar", pass(), key, `{"espacio":"asm:1","a":"persona:bea","cuerpo":"hola"}`)
	}
	send("primera-vez")
	if a := send("segunda-vez"); a.status != 429 || a.header.Get("Retry-After") == "" {
		t.Errorf("too many: %+v", a)
	}
	if strings.Contains(r.log.String(), pass()[:40]) {
		t.Error("a pass went to the log")
	}
}

// stream reads a stream's batches until it ends.
func (r *remote) stream(t testing.TB, pass, since string) (<-chan bus.Batch, func()) {
	t.Helper()
	c, cancel := context.WithCancel(ctx)
	req, _ := http.NewRequestWithContext(c, "GET", r.url+"/v1/eventos?desde="+url.QueryEscape(since), nil)
	req.Header.Set("Authorization", "Bearer "+pass)
	req.Header.Set("Accept", "text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("%d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	out := make(chan bus.Batch, 100)
	go func() {
		defer close(out)
		defer res.Body.Close()
		lines := bufio.NewScanner(res.Body)
		for lines.Scan() {
			if data, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
				var b bus.Batch
				_ = json.Unmarshal([]byte(data), &b)
				out <- b
			}
		}
	}()
	return out, cancel
}

func next(t testing.TB, c <-chan bus.Batch) bus.Batch {
	t.Helper()
	late := time.After(15 * time.Second)
	for {
		select {
		case b, ok := <-c:
			if !ok {
				t.Fatal("the stream ended")
			}
			if len(b.Events) > 0 || b.Restart {
				return b
			}
		case <-late:
			t.Fatal("nothing arrived")
		}
	}
}

func TestAStreamSurvivesARestartOfTheService(t *testing.T) {
	r := running(t)
	r.org("una")
	from := r.enter("una", "persona", "bea", "")["cursor"].(string)
	r.enter("una", "agente", "ana", "director")
	live, cut := r.stream(t, r.pass("una", "persona", "bea", ""), from)
	defer cut()
	seen := next(t, live)
	send := func(r *remote, key string) {
		t.Helper()
		if a := r.post("enviar", r.pass("una", "agente", "ana", "director"), key, `{"espacio":"asm:1","a":"persona:bea","cuerpo":"hola"}`); a.status != 200 {
			t.Fatalf("%+v", a)
		}
	}
	send(r, "antes-de-parar")
	seen = next(t, live)

	began := time.Now()
	if err := r.stop(); err != nil {
		t.Fatalf("it didn't close well: %v", err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("an open stream kept it from closing for %v", took)
	}
	for range live { // it ends by itself
	}
	again, err := start(t, r.db, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	send(again, "despues-de-volver")
	back, cut := again.stream(t, again.pass("una", "persona", "bea", ""), seen.Cursor)
	defer cut()
	got := next(t, back)
	if len(got.Events) != 1 || got.Events[0].Ref != 2 || got.Restart {
		t.Errorf("resumed with %+v", got)
	}
	// Nobody has left because the service did.
	a := again.post("participantes", again.pass("una", "persona", "bea", ""), "", `{"espacio":"asm:1"}`)
	if n := len(a.body["participantes"].([]any)); n != 2 {
		t.Errorf("%d present after the restart, want 2", n)
	}
}

func TestALongPollWaits(t *testing.T) {
	r := running(t)
	r.org("una")
	from := r.enter("una", "persona", "bea", "")["cursor"].(string)
	get := func(query string) reply {
		req, _ := http.NewRequest("GET", r.url+"/v1/eventos?"+query, nil)
		req.Header.Set("Authorization", "Bearer "+r.pass("una", "persona", "bea", ""))
		return r.do(req)
	}
	go func() { time.Sleep(400 * time.Millisecond); r.enter("una", "agente", "ana", "director") }()
	began := time.Now()
	a := get("desde=" + from + "&espera=20")
	if n := len(a.body["eventos"].([]any)); n != 1 || time.Since(began) > 10*time.Second {
		t.Errorf("%d events after %v", n, time.Since(began))
	}
	if a := get("espera=mucho"); a.status != 400 {
		t.Errorf("%+v", a)
	}
}

func TestHealthNamesNobody(t *testing.T) {
	r := running(t)
	r.org("una-empresa")
	req, _ := http.NewRequest("GET", r.url+"/salud", nil)
	a := r.do(req)
	if a.status != 200 || strings.Contains(fmt.Sprint(a.body), "una-empresa") {
		t.Errorf("%+v", a)
	}
}

func TestItDoesntServeABrokenDatabase(t *testing.T) {
	for name, q := range map[string]string{
		"a policy that opens a table": `CREATE POLICY abierta ON bus.messages USING (true)`,
		"a table without FORCE":       `ALTER TABLE bus.messages NO FORCE ROW LEVEL SECURITY`,
		"the canary is gone":          `DELETE FROM bus.usage WHERE org_id='@canario'`,
	} {
		db := pgtest.New(t, nil)
		db.AsSuper(t, q)
		if _, err := start(t, db, config(t)); err == nil {
			t.Errorf("%s: it serves", name)
		}
	}
}

// Row security goes while it serves: the canary has to notice and stop it.
func TestItStopsWhenRowSecurityGoes(t *testing.T) {
	db := pgtest.New(t, nil)
	s, err := New(ctx, config(t), Database{App: db.AppDSN, Admin: db.AdminDSN}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.watch(ctx); err != nil {
		t.Fatal(err)
	}
	db.AsSuper(t, `CREATE POLICY abierta ON bus.messages USING (true)`, `ALTER TABLE bus.messages DISABLE ROW LEVEL SECURITY`)
	var leak postgres.ErrLeak
	if err := s.watch(ctx); !errors.As(err, &leak) {
		t.Errorf("got %v, want a leak", err)
	}
	// When nobody can look, it goes on for a while and then stops too.
	db.AsSuper(t, `ALTER TABLE bus.messages RENAME TO otra`)
	if err := s.watch(ctx); err != nil {
		t.Errorf("a first failure isn't a leak: %v", err)
	}
	s.canaryAt.Store(time.Now().Add(-11 * time.Minute).UnixMilli())
	if err := s.watch(ctx); err == nil {
		t.Error("eleven minutes blind and it goes on")
	}
}

// copyOf is the database as a copy of now would restore it.
func copyOf(t testing.TB, db *pgtest.Database) (name string) {
	t.Helper()
	u, _ := url.Parse(db.SuperDSN)
	name = strings.TrimPrefix(u.Path, "/") + "_copia"
	asAdmin(t, `CREATE DATABASE `+name+` TEMPLATE `+strings.TrimPrefix(u.Path, "/")+` OWNER `+postgres.RoleOwner)
	t.Cleanup(func() { asAdmin(t, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`) })
	return name
}

func asAdmin(t testing.TB, q string) {
	t.Helper()
	db, err := sql.Open("pgx", os.Getenv(pgtest.Env))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func restored(t testing.TB, db *pgtest.Database, name string) *pgtest.Database {
	t.Helper()
	move := func(dsn string) string { u, _ := url.Parse(dsn); u.Path = "/" + name; return u.String() }
	return &pgtest.Database{SuperDSN: move(db.SuperDSN), OwnerDSN: move(db.OwnerDSN), AppDSN: move(db.AppDSN), AdminDSN: move(db.AdminDSN)}
}

// A real copy, made before erasing a person and an organization, brought
// back afterwards.
func TestARestoredCopyDoesntBringBackTheErased(t *testing.T) {
	r := running(t)
	for _, org := range []string{"una", "otra"} {
		r.org(org)
		r.enter(org, "persona", "bea", "")
		r.enter(org, "agente", "ana", "director")
		r.post("enviar", r.pass(org, "agente", "ana", "director"), "una-clave", `{"espacio":"asm:1","a":"persona:bea","cuerpo":"SECRETO de ana"}`)
	}
	cursor := r.enter("una", "persona", "bea", "")["cursor"].(string)
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	name := copyOf(t, r.db)

	after, err := start(t, r.db, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if a := after.admin("una", bus.OpForget, `{"persona":"ana"}`); a.status != 200 {
		t.Fatalf("%+v", a)
	}
	for range 3 { // life goes on, and the numbers with it
		after.enter("una", "persona", "bea", "")
		after.post("salir", after.pass("una", "persona", "bea", ""), "", `{"espacio":"asm:1"}`)
	}
	if err := after.stop(); err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(r.cfg.State)
	if err != nil {
		t.Fatal(err)
	}
	if p := state.Past(); len(p.People) != 1 || len(state.Pending().People) != 0 {
		t.Errorf("noted: %+v", p)
	}
	if err := state.OrgErased("otra", time.Now()); err != nil { // as Work does a day later
		t.Fatal(err)
	}

	back := restored(t, r.db, name)
	if _, err := start(t, back, r.cfg); !errors.Is(err, ErrRestored) {
		t.Fatalf("it serves a restored copy: %v", err)
	}
	lost := r.cfg
	lost.State = filepath.Join(t.TempDir(), "otro.json")
	if _, err := start(t, back, lost); !errors.Is(err, ErrRestored) {
		t.Fatalf("without its state file it serves a database that isn't new: %v", err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := Database{App: back.AppDSN, Admin: back.AdminDSN}
	if err := Restored(ctx, lost, d, back.OwnerDSN, false, quiet); err == nil {
		t.Error("it forgets the erasures without being told to")
	}
	if err := Restored(ctx, r.cfg, d, back.OwnerDSN, false, quiet); err != nil {
		t.Fatal(err)
	}
	again, err := start(t, back, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	super, err := sql.Open("pgx", back.SuperDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer super.Close()
	var left int
	if err := super.QueryRow(`SELECT count(*) FROM bus.messages WHERE body LIKE '%SECRETO%'`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d erased messages are back (%v)", left, err)
	}
	if a := again.post("entrar", again.pass("una", "agente", "ana", "director"), "", `{"espacio":"asm:1","nombre":"x"}`); a.code() != string(bus.CodeRevoked) {
		t.Errorf("the erased person gets in: %+v", a)
	}
	if a := again.admin("otra", bus.OpCreate, `{}`); a.code() != string(bus.CodeExists) {
		t.Errorf("the erased organization comes back: %+v", a)
	}
	// And a cursor from before is told so.
	batch, cut := again.stream(t, again.pass("una", "persona", "bea", ""), cursor)
	defer cut()
	if b := next(t, batch); !b.Restart {
		t.Errorf("a cursor of the old epoch: %+v", b)
	}
}

// The state file says an organization is gone and the service was cut
// before erasing it: starting again finishes the job.
func TestAnErasureCutHalfwayIsFinished(t *testing.T) {
	r := running(t)
	r.org("una")
	r.enter("una", "persona", "bea", "")
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(r.cfg.State)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.OrgErased("una", time.Now()); err != nil {
		t.Fatal(err)
	}
	again, err := start(t, r.db, r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	var a reply
	for range 50 { // it is done while it serves the others
		if a = again.admin("una", bus.OpSuspend, `{}`); a.code() == string(bus.CodeNotFound) {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Errorf("it is still there: %+v", a)
}

func TestTheStateFileIsWrittenWholeOrNotAtAll(t *testing.T) {
	dir := t.TempDir()
	s, err := LoadState(filepath.Join(dir, "estado.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PersonErased("una", "ana", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.Save("b", "e", map[string]int64{"una": 5}); err != nil {
		t.Fatal(err)
	}
	s.path = filepath.Join(dir, "no-esta", "estado.json") // the disk is gone
	if err := s.PersonErased("una", "bea", time.Now()); err == nil {
		t.Error("it says it wrote what it couldn't")
	}
	if people := s.Past().People; len(people) != 1 {
		t.Errorf("in memory it counts as noted: %v", people)
	}
	again, err := LoadState(filepath.Join(dir, "estado.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := again.Check("b", "e", map[string]int64{"una": 6}); err != nil {
		t.Error(err)
	}
	for name, err := range map[string]error{
		"a smaller number": again.Check("b", "e", map[string]int64{"una": 4}), "one missing": again.Check("b", "e", nil),
		"another epoch": again.Check("b", "x", map[string]int64{"una": 6}), "another database": again.Check("x", "e", map[string]int64{"una": 6}),
	} {
		if !errors.Is(err, ErrRestored) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".estado-*")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestAConfigurationThatSaysLessThanItShould(t *testing.T) {
	write := func(s string) string {
		p := filepath.Join(t.TempDir(), "c.json")
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	key := `{"iss":"core","kid":"1","publica":"AAAA","organizaciones":["*"],"permisos":["leer"]}`
	for name, s := range map[string]string{
		"without audience":     `{"estado":"e","claves":[` + key + `]}`,
		"without state":        `{"audiencia":"a","claves":[` + key + `]}`,
		"without keys":         `{"audiencia":"a","estado":"e"}`,
		"a misspelled setting": `{"audiencia":"a","estado":"e","claves":[` + key + `],"copia_dias":3}`,
	} {
		if _, err := ReadConfig(write(s)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c, err := ReadConfig(write(`{"audiencia":"a","estado":"e","claves":[` + key + `]}`))
	if err != nil || !strings.HasPrefix(c.Listen, "127.0.0.1:") {
		t.Errorf("by default it listens on %q (%v), want this machine only", c.Listen, err)
	}
	if _, err := c.keyring(time.Now); err == nil {
		t.Error("a key of three bytes: accepted")
	}
}

func withSuper(t testing.TB, db *pgtest.Database, q string, to any) {
	t.Helper()
	c, err := sql.Open("pgx", db.SuperDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.QueryRow(q).Scan(to); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}
