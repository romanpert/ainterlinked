package bus_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/romanpert/ainterlinked/bus"
	. "github.com/romanpert/ainterlinked/bus/bustest"
)

func TestAdministrationIsForOneOperationOneBodyAndOnce(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	w.Org("otra")
	use := func(pass, op, body string) error {
		a, err := w.Ring.Verify(pass)
		if err != nil {
			return err
		}
		_, err = w.Bus.Call(ctx, a, bus.Request{Method: op, Body: []byte(body)})
		return err
	}
	pass := w.AdminPass("una", bus.OpSuspend, []byte(`{}`))
	wantCode(t, "for another operation", use(pass, bus.OpErase, `{}`), bus.CodeForbidden)
	wantCode(t, "for another body", use(w.AdminPass("una", bus.OpRevoke, []byte(`{"tipo":"run","valor":"a"}`)), bus.OpRevoke, `{"tipo":"run","valor":"b"}`), bus.CodeBadPass)
	wantCode(t, "for an everyday method", use(pass, "buzon", `{"espacio":"asm:1"}`), bus.CodeForbidden)
	if err := use(pass, bus.OpSuspend, `{}`); err != nil {
		t.Fatal(err)
	}
	if err := use(w.AdminPass("una", bus.OpResume, []byte(`{}`)), bus.OpResume, `{}`); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "a second time", use(pass, bus.OpSuspend, `{}`), bus.CodeRevoked)
	w.Clock.Add(2 * time.Minute)
	wantCode(t, "late", use(pass, bus.OpSuspend, `{}`), bus.CodeExpired)

	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	_, err := ana.Try(bus.OpErase, nil)
	wantCode(t, "with an everyday pass", err, bus.CodeForbidden)
	_, err = w.Do("una", bus.OpCreate, `{}`)
	wantCode(t, "creating it again", err, bus.CodeExists)
	_, err = w.Do("nadie", bus.OpSuspend, `{}`)
	wantCode(t, "one that isn't there", err, bus.CodeNotFound)
}

func TestNoOrganizationIsBornByWritingToIt(t *testing.T) {
	w := New(t, bus.Options{})
	_, err := w.Who("nueva", "persona", "ana", "", "asm:1").Try("entrar", Args{"nombre": "Ana"})
	wantCode(t, "entering", err, bus.CodeSuspended)
}

func TestSuspendingCutsAndResumingRestores(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	w.Org("otra")
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	other := w.Who("otra", "agente", "ana", "director", "asm:1").Enter("Director")
	if _, err := w.Do("una", bus.OpSuspend, `{}`); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"buzon", "estado"} {
		_, err := ana.Try(m, nil)
		wantCode(t, m, err, bus.CodeSuspended)
	}
	_, err := w.Bus.Poll(ctx, ana.Actor(), "", 0)
	wantCode(t, "events", err, bus.CodeSuspended)
	other.Call("buzon", nil)
	if _, err := w.Do("una", bus.OpResume, `{}`); err != nil {
		t.Fatal(err)
	}
	ana.Call("buzon", nil)
}

// fill gives two organizations the same names and something in every table.
func fill(w *World) {
	for _, org := range []string{"una", "otra"} {
		w.Org(org)
		ana := w.Who(org, "agente", "ana", "director", "asm:1").Enter("Director")
		self := w.Who(org, "persona", "ana", "", "asm:1").Enter("Ana")
		bea := w.Who(org, "persona", "bea", "", "asm:1").Enter("Bea")
		ana.Call("suscribir", Args{"temas": []string{"obra"}})
		ana.Call("preferencias", Args{"difusiones": "enteras"})
		n := ana.Send("persona:bea", "de ana en "+org)
		bea.Call("enviar", Args{"a": "persona:ana", "cuerpo": "de bea en " + org})
		bea.Call("enviar", Args{"responde_a": n, "cuerpo": "respuesta de bea"})
		bea.Call("enviar", Args{"a": "agente:director@ana,#obra", "cuerpo": "a su agente"})
		ana.Call("dejar_relevo", Args{"nota": "nota de ana", "compartir": true})
		self.Call("buzon", nil)
		if _, err := w.Do(org, bus.OpRevoke, `{"tipo":"run","valor":"viejo"}`); err != nil {
			w.T.Fatal(err)
		}
	}
}

// everything is all the rows of an organization, as text.
func everything(t *testing.T, w *World, org string) map[string]int {
	t.Helper()
	db, err := sql.Open("pgx", w.DB.SuperDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	names, err := db.Query(`SELECT table_name FROM information_schema.columns WHERE table_schema='bus' AND column_name='org_id'`)
	if err != nil {
		t.Fatal(err)
	}
	defer names.Close()
	out := map[string]int{}
	var tables []string
	for names.Next() {
		var n string
		if err := names.Scan(&n); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, n)
	}
	for _, n := range tables {
		rows, err := db.Query(`SELECT '`+n+` '||to_jsonb(t)::text FROM bus.`+n+` t WHERE org_id=$1`, org)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			out[line]++
		}
		rows.Close()
	}
	return out
}

func mentions(rows map[string]int, what string) (out []string) {
	for line := range rows {
		if strings.Contains(line, what) {
			out = append(out, line)
		}
	}
	slices.Sort(out)
	return out
}

func TestErasingAnOrganizationLeavesNothingOfItAndAllOfTheOther(t *testing.T) {
	w := New(t, bus.Options{Copies: 30 * 24 * time.Hour})
	fill(w)
	before := everything(t, w, "otra")
	if _, err := w.Do("una", bus.OpErase, `{}`); err != nil {
		t.Fatal(err)
	}
	ana := w.Who("una", "agente", "ana", "director", "asm:1")
	_, err := ana.Try("buzon", nil)
	wantCode(t, "cut at once", err, bus.CodeSuspended)
	_, err = w.Do("una", bus.OpResume, `{}`)
	wantCode(t, "resuming isn't a way around", err, bus.CodeNotFound)
	if _, err := w.Do("una", bus.OpKeep, `{}`); err != nil {
		t.Fatalf("there is a day to think it over: %v", err)
	}
	_, err = ana.Try("buzon", nil)
	wantCode(t, "kept, and still stopped", err, bus.CodeSuspended)
	if _, err := w.Do("una", bus.OpResume, `{}`); err != nil {
		t.Fatal(err)
	}
	ana.Call("buzon", nil)

	if _, err := w.Do("una", bus.OpErase, `{}`); err != nil {
		t.Fatal(err)
	}
	w.Clock.Add(25 * time.Hour)
	_, err = w.Do("una", bus.OpKeep, `{}`)
	wantCode(t, "too late", err, bus.CodeNotFound)
	if err := w.Bus.Work(ctx); err != nil {
		t.Fatal(err)
	}
	left := everything(t, w, "una")
	if len(left) != 1 || len(mentions(left, "tombstones")) != 1 {
		t.Errorf("left over: %v", mentions(left, ""))
	}
	// Presence changes with the clock; what was said doesn't.
	after := everything(t, w, "otra")
	for _, table := range []string{"messages ", "receipts ", "handovers ", "posts ", "subscriptions ", "prefs ", "usage "} {
		same(t, "the other one's "+table, fmt.Sprint(mentions(after, table)), fmt.Sprint(mentions(before, table)))
	}
	_, err = w.Do("una", bus.OpCreate, `{}`)
	wantCode(t, "coming back", err, bus.CodeExists)

	out, err := w.Do("una", bus.OpErase, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(out)
	var r struct {
		Receipt bus.Receipt `json:"recibo"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	if r.Receipt.Rows["messages"] != 4 || r.Receipt.Left != 0 || r.Receipt.CopiesExpire <= r.Receipt.ErasedAt {
		t.Errorf("receipt: %s", raw)
	}
}

func TestErasingAPersonTakesWhatWasTheirsAndTheirName(t *testing.T) {
	w := New(t, bus.Options{})
	fill(w)
	before := everything(t, w, "otra")
	ana := w.Who("una", "agente", "ana", "director", "asm:1")
	w.Who("una", "persona", "mariana", "", "asm:1").Enter("Mariana")
	w.Who("una", "agente", "bea", "analista", "asm:1").Enter("Analista")
	bea := w.Who("una", "persona", "bea", "", "asm:1")
	bea.Send("persona:mariana", "a otra que se parece")
	bea.Send("agente:analista, agente:director@ana", "a dos")
	running := ana.Actor() // an execution of hers, halfway
	if _, err := w.Do("una", bus.OpForget, `{"persona":"ana"}`); err != nil {
		t.Fatal(err)
	}
	rows := everything(t, w, "una")
	for _, line := range mentions(rows, `"ana"`) {
		if !strings.HasPrefix(line, "erased ") && !strings.HasPrefix(line, "revocations ") {
			t.Errorf("her name is still in %s", line)
		}
	}
	for _, trace := range []string{"de ana en", "nota de ana", "persona:ana", "@ana", "run-ana", ana.Actor().PostIn("asm:1"), ana.Actor().RunIn("asm:1")} {
		if got := mentions(rows, trace); len(got) > 0 {
			t.Errorf("%q is still in %v", trace, got)
		}
	}
	same(t, "addresses that only look like hers", len(mentions(rows, `"target": "persona:mariana"`)), 1)
	same(t, "one of two", len(mentions(rows, `"target": "agente:analista,agente:director@borrada"`)), 1)
	// Bea's own words stay hers.
	same(t, "bea's messages", len(mentions(rows, `"person": "bea"`)) > 0 && len(mentions(rows, "de bea en una")) == 1, true)
	same(t, "the other organization", fmt.Sprint(everything(t, w, "otra")), fmt.Sprint(before))

	_, err := w.Bus.Call(ctx, running, bus.Request{Method: "entrar", Body: []byte(`{"espacio":"asm:1","nombre":"Director"}`)})
	wantCode(t, "the execution still running", err, bus.CodeRevoked)
	w.Clock.Add(time.Minute)
	_, err = ana.Try("entrar", Args{"nombre": "Director"})
	wantCode(t, "with a new pass", err, bus.CodeRevoked)
	if got := column(w, "una", `SELECT person FROM audit WHERE person='ana'`); got != "" {
		t.Errorf("by knocking she wrote her name again: %q", got)
	}
	if _, err := w.Do("una", bus.OpReadmit, `{"persona":"ana"}`); err != nil {
		t.Fatal(err)
	}
	ana.Enter("Director")
	same(t, "let in again, empty", ana.Inbox(), []string{})
}

// A column added tomorrow has to be thought about: whose is it?
func TestEveryColumnIsClassified(t *testing.T) {
	w := New(t, bus.Options{})
	db, err := sql.Open("pgx", w.DB.SuperDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT c.table_name||'.'||c.column_name FROM information_schema.columns c WHERE c.table_schema='bus' AND c.column_name<>'org_id'
		AND EXISTS (SELECT 1 FROM information_schema.columns o WHERE o.table_schema='bus' AND o.table_name=c.table_name AND o.column_name='org_id')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		have[c] = true
		if bus.Holds[c] == "" {
			t.Errorf("%s: nobody has said what it holds of a person (bus/erase.go)", c)
		}
	}
	for c := range bus.Holds {
		if !have[c] {
			t.Errorf("%s is classified and doesn't exist", c)
		}
	}
	// And every table of an organization is emptied with it.
	for c := range have {
		table, _, _ := strings.Cut(c, ".")
		if table != "orgs" && table != "tombstones" && !slices.Contains(bus.OrgTables, table) {
			t.Errorf("table %s isn't emptied when its organization is erased", table)
		}
	}
}

func TestAnExportIsWholeAndOnlyItsOwn(t *testing.T) {
	w := New(t, bus.Options{})
	fill(w)
	sum := sha256.Sum256([]byte(`{}`))
	a, err := w.Ring.Verify(w.AdminPass("una", bus.OpExport, []byte(`{}`)))
	if err != nil || a.Digest != hex.EncodeToString(sum[:]) {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := w.Bus.Export(ctx, a, bus.Request{Body: []byte(`{}`)}, &b); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(b.String()), "\n")
	if lines[len(lines)-1] != `{"fin":true}` {
		t.Errorf("it doesn't say it is whole: %s", lines[len(lines)-1])
	}
	if strings.Contains(b.String(), "otra") {
		t.Error("it has something of the other organization")
	}
	n := 0
	for _, l := range lines {
		if !json.Valid([]byte(l)) {
			t.Errorf("not JSON: %s", l)
		}
		if strings.Contains(l, `"messages"`) {
			n++
		}
	}
	same(t, "messages", n, 4)
	wantCode(t, "with the same pass", w.Bus.Export(ctx, a, bus.Request{Body: []byte(`{}`)}, &b), bus.CodeRevoked)
	everyday := w.Who("una", "persona", "bea", "", "asm:1").Actor()
	wantCode(t, "with an everyday one", w.Bus.Export(ctx, everyday, bus.Request{Body: []byte(`{}`)}, &b), bus.CodeForbidden)
}

func TestTheTrailSaysWhoDidWhatAndWhatWasRefused(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	w.Who("una", "persona", "bea", "", "asm:1").Enter("Bea")
	ana.Send("persona:bea", "TEXTO-PRIVADO")
	_, _ = ana.In("asm:9").Try("buzon", nil)
	_, _ = ana.Try("hilo", Args{"numero": 999})
	got := column(w, "una", `SELECT method||':'||person||':'||agent||':'||code FROM audit WHERE person='ana'`)
	for _, want := range []string{"entrar:ana:director:", "enviar:ana:director:", "buzon:ana:director:espacio_fuera_del_pase", "hilo:ana:director:no_existe"} {
		if !strings.Contains(got, want) {
			t.Errorf("%s isn't in %s", want, got)
		}
	}
	if all := column(w, "una", `SELECT to_jsonb(a)::text FROM audit a`); strings.Contains(all, "TEXTO-PRIVADO") {
		t.Error("the trail has someone's text")
	}
	if log := column(w, "una", `SELECT op||':'||org||':'||by_person FROM admin_log`); log != "org.alta:una:admin" {
		t.Errorf("the service's own record: %s", log)
	}
}

func TestWhatIsPastItsTimeIsForgotten(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	bea := w.Who("una", "persona", "bea", "", "asm:1").Enter("Bea")
	read := ana.Send("persona:bea", "leído")
	ana.Send("persona:bea", "sin leer")
	bea.Call("confirmar", Args{"numeros": []int64{read}})
	work := func(d time.Duration) {
		t.Helper()
		w.Clock.Add(d)
		if err := w.Bus.Work(ctx); err != nil {
			t.Fatal(err)
		}
	}
	work(6 * 24 * time.Hour)
	same(t, "after six days", column(w, "una", `SELECT body FROM messages`), "leído,sin leer")
	work(2 * 24 * time.Hour)
	same(t, "after eight", column(w, "una", `SELECT body FROM messages`), "sin leer")
	same(t, "events", column(w, "una", `SELECT kind FROM events WHERE kind='mensaje'`), "")
	same(t, "the text counted", column(w, "una", `SELECT person||':'||bytes FROM usage WHERE bytes>0`), "ana:8")
	work(24 * 24 * time.Hour)
	same(t, "after a month", column(w, "una", `SELECT body FROM messages`), "")
	if late, last := w.Bus.Pending(); late != 0 || last != nil {
		t.Errorf("late %d, %v", late, last)
	}
}

// ledger records what was kept outside the database, in order.
type ledger struct {
	lines []string
	fail  bool
}

func (l *ledger) note(s string) error {
	if l.fail {
		return context.DeadlineExceeded
	}
	l.lines = append(l.lines, s)
	return nil
}
func (l *ledger) OrgErased(org string, _ time.Time) error { return l.note("org " + org) }
func (l *ledger) PersonErased(org, p string, _ time.Time) error {
	return l.note("person " + org + " " + p)
}
func (l *ledger) PersonReadmitted(org, p string) error { return l.note("back " + org + " " + p) }

// If what outlives a restored copy can't be written, nothing is erased:
// afterwards nobody would know.
func TestNothingIsErasedWithoutNotingItOutside(t *testing.T) {
	l := &ledger{fail: true}
	w := New(t, bus.Options{Ledger: l})
	fill(w)
	if _, err := w.Do("una", bus.OpForget, `{"persona":"ana"}`); err == nil {
		t.Error("the person was erased")
	}
	if _, err := w.Do("una", bus.OpErase, `{}`); err != nil {
		t.Fatal(err)
	}
	w.Clock.Add(25 * time.Hour)
	if err := w.Bus.Work(ctx); err == nil {
		t.Error("the organization was erased")
	}
	same(t, "still there", len(mentions(everything(t, w, "una"), "de ana en una")), 1)
	l.fail = false
	if err := w.Bus.Work(ctx); err != nil {
		t.Fatal(err)
	}
	same(t, "noted", l.lines, []string{"org una"})
	same(t, "erased", len(mentions(everything(t, w, "una"), "messages ")), 0)
}

func TestARestoredCopyIsErasedAgain(t *testing.T) {
	w := New(t, bus.Options{})
	fill(w) // as if the copy were from before the erasures
	if err := w.Bus.EraseAgain(ctx, []string{"una", "desconocida"}, map[string][]string{"otra": {"ana"}, "desconocida": {"x"}}); err != nil {
		t.Fatal(err)
	}
	same(t, "una", len(mentions(everything(t, w, "una"), "messages ")), 0)
	same(t, "ana in otra", len(mentions(everything(t, w, "otra"), "de ana en otra")), 0)
	same(t, "bea in otra", len(mentions(everything(t, w, "otra"), "de bea en otra")), 1)
	_, err := w.Who("otra", "agente", "ana", "director", "asm:1").Try("entrar", Args{"nombre": "x"})
	wantCode(t, "ana stays out", err, bus.CodeRevoked)
}
