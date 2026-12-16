package bus_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/romanpert/ainterlinked/bus"
	. "github.com/romanpert/ainterlinked/bus/bustest"
	"github.com/romanpert/ainterlinked/internal/core"
	"github.com/romanpert/ainterlinked/store/postgres/pgtest"
)

func TestMain(m *testing.M) {
	bus.InBatchesOf(2)            // so every erasure takes several
	bus.RefusalsWait(time.Minute) // so the tests find them on record
	code := m.Run()
	pgtest.Drop()
	os.Exit(code)
}

var ctx = context.Background()

func wantCode(t *testing.T, what string, err error, code bus.Code) {
	t.Helper()
	if err == nil || bus.CodeOf(err) != code {
		t.Errorf("%s: got %v, want %s", what, err, code)
	}
}

func same(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

func TestMessagesReachWhoTheyAreFor(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "persona", "ana", "", "asm:1").Enter("Ana")
	director := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Dirección")
	mecanica := w.Who("una", "agente", "ana", "mecanica", "asm:1").Enter("Mecánica")
	otro := w.Who("una", "agente", "luis", "director", "asm:1").Enter("El director de Luis")

	mecanica.Send("agente:director", "brazo listo")
	mecanica.Send("agente:director@luis", "para el de Luis")
	mecanica.Send("persona:ana", "para Ana")
	same(t, "ana's director", director.Inbox(), []string{"brazo listo"})
	same(t, "luis's director", otro.Inbox(), []string{"para el de Luis"})
	same(t, "ana herself", ana.Inbox(), []string{"para Ana"})
	same(t, "the sender", mecanica.Inbox(), []string{})

	mecanica.Send("*", "a todos")
	for _, c := range []*Caller{ana, director, otro} {
		if got := c.Inbox(); got[len(got)-1] != "a todos" {
			t.Errorf("a broadcast didn't arrive: %v", got)
		}
	}

	// Who wrote comes from the pass and apart from what they wrote.
	m := director.Call("buzon", nil)["mensajes"].([]any)[0].(map[string]any)
	from := m["origen"].(map[string]any)
	if from["tipo"] != "agente" || from["persona"] != "ana" || from["agente"] != "mecanica" || from["participante"] == "" {
		t.Errorf("origin: %v", from)
	}
	same(t, "the text", m["texto_ajeno"], map[string]any{"nombre": "Mecánica", "a": "agente:director", "cuerpo": "brazo listo"})
}

func TestAnAddressIsNeverGuessed(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "agente", "ana", "mecanica", "asm:1").Enter("Mecánica")
	w.Who("una", "agente", "luis", "director", "asm:1").Enter("director")
	w.Who("una", "agente", "ana", "guionista", "asm:2").Enter("Guion")
	for to, code := range map[string]bus.Code{
		"agente:director":               bus.CodeNoTarget, // luis's isn't ana's
		"agente:guionista":              bus.CodeNoTarget, // in another space
		"agente:mecanica":               bus.CodeBadInput, // oneself
		"persona:luis":                  bus.CodeNoTarget, // his agent is not him
		"director":                      bus.CodeBadInput,
		"todos:":                        bus.CodeBadInput,
		"":                              bus.CodeBadInput,
		"#nadie":                        bus.CodeNoTarget,
		"agente:director@luis, x":       bus.CodeBadInput,
		strings.Repeat("persona:l", 40): bus.CodeBadInput,
	} {
		_, err := ana.Try("enviar", Args{"a": to, "cuerpo": "hola"})
		wantCode(t, "to "+to, err, code)
	}
	same(t, "nothing was sent", len(ana.Call("hilos", nil)["hilos"].([]any)), 0)
}

// Claude Code working for Ana isn't Ana, and isn't Luis's either.
func TestAnAgentDoesntOpenThePersonsMailbox(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "persona", "ana", "", "asm:1").Enter("Ana")
	code := w.Who("una", "cliente_externo", "ana", "claude-code", "asm:1").Enter("Claude Code")
	luis := w.Who("una", "cliente_externo", "luis", "claude-code", "asm:1").Enter("Claude Code")
	dir := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	n := dir.Send("persona:ana", "sólo para ti")
	for who, c := range map[string]*Caller{"her Claude Code": code, "luis's": luis} {
		same(t, who, c.Inbox(), []string{})
		_, err := c.Try("hilo", Args{"numero": n})
		wantCode(t, who+" opens it", err, bus.CodeNotFound)
		same(t, who+" confirms it", c.Call("confirmar", Args{"numeros": []int64{n}})["confirmados"], []any{})
	}
	same(t, "ana", ana.Inbox(), []string{"sólo para ti"})
}

func TestTheNextExecutionFindsItsMail(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	dir := w.Who("una", "agente", "ana", "director", "asm:1")
	mec := w.Who("una", "agente", "ana", "mecanica", "asm:1").Enter("Mecánica")
	first := dir.Run("r1").Enter("Director")
	first.Call("dejar_relevo", Args{"nota": "voy por la página 3"})
	first.Call("salir", nil)
	n := mec.Send("agente:director", "cuando vuelvas")

	second := dir.Run("r2").Enter("Director")
	same(t, "mail", second.Inbox(), []string{"cuando vuelvas"})
	same(t, "asked again, it is still there", second.Inbox(), []string{"cuando vuelvas"})
	same(t, "confirmed", second.Call("confirmar", Args{"numeros": []int64{n, 999}})["confirmados"], []any{float64(n)})
	same(t, "afterwards", second.Inbox(), []string{})

	list := second.Call("relevos", nil)["relevos"].([]any)
	if len(list) != 1 {
		t.Fatalf("handovers: %v", list)
	}
	id := list[0].(map[string]any)["numero"]
	got := second.Call("relevo", Args{"numero": id})["texto_ajeno"].(map[string]any)["cuerpo"]
	same(t, "the note", got, "voy por la página 3")
	_, err := mec.Try("relevo", Args{"numero": id})
	wantCode(t, "someone else's note", err, bus.CodeNotFound)
}

// Shared once isn't shared for ever: the next note of the session is private.
func TestANoteIsSharedOnlyWhenAskedEachTime(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	a := w.Who("una", "agente", "ana", "director", "asm:1").Enter("A")
	b := w.Who("una", "agente", "ana", "mecanica", "asm:1").Enter("B")
	far := w.Who("una", "agente", "ana", "lejos", "asm:2").Enter("C")
	id := a.Call("dejar_relevo", Args{"nota": "para todos", "compartir": true})["numero"]
	same(t, "shared", b.Call("relevo", Args{"numero": id})["texto_ajeno"].(map[string]any)["cuerpo"], "para todos")
	_, err := far.Try("relevo", Args{"numero": id})
	wantCode(t, "from another space", err, bus.CodeNotFound)
	same(t, "same note", a.Call("dejar_relevo", Args{"nota": "esto es privado"})["numero"], id)
	_, err = b.Try("relevo", Args{"numero": id})
	wantCode(t, "once private", err, bus.CodeNotFound)
}

func TestNothingCrossesSpaces(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "agente", "ana", "director", "asm:1", "asm:2").Enter("Director")
	bea := w.Who("una", "persona", "bea", "", "asm:1").Enter("Bea")
	far := w.Who("una", "persona", "eva", "", "asm:2").Enter("Eva")
	n := ana.Send("persona:bea", "del uno")

	_, err := ana.In("asm:3").Try("participantes", nil)
	wantCode(t, "a space out of the pass", err, bus.CodeSpace)
	_, err = ana.In("asm:2").Try("buzon", nil)
	wantCode(t, "a space not entered", err, bus.CodeNotEntered)
	ana.In("asm:2").Enter("Director")
	_, err = ana.In("asm:2").Try("hilo", Args{"numero": n}) // her own message, from the other space
	wantCode(t, "a thread of another space", err, bus.CodeNotFound)
	_, err = ana.In("asm:2").Try("enviar", Args{"a": "persona:bea", "cuerpo": "x"})
	wantCode(t, "someone of another space", err, bus.CodeNoTarget)
	who := []any{}
	for _, p := range far.Call("participantes", nil)["participantes"].([]any) {
		who = append(who, p.(map[string]any)["persona"])
	}
	slices.SortFunc(who, func(a, b any) int { return strings.Compare(a.(string), b.(string)) })
	same(t, "who is in asm:2", who, []any{"ana", "eva"})
	same(t, "bea", bea.Inbox(), []string{"del uno"})
}

func TestARequestCantSayWhoItIsFrom(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	for _, f := range []string{"from", "by", "agent", "id", "viewer", "org", "de", "persona"} {
		_, err := ana.Try("enviar", Args{"a": "*", "cuerpo": "x", f: "bea"})
		wantCode(t, f, err, bus.CodeBadInput)
	}
}

func TestPermissionsAreEachMethodsOwn(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	reader := w.Who("una", "agente", "ana", "director", "asm:1")
	base := reader.Claims
	reader.Claims = func() Claims { c := base(); c["caps"] = []string{"leer"}; return c }
	reader.Call("buzon", nil)
	for _, m := range []string{"entrar", "enviar", "confirmar", "suscribir", "dejar_relevo", "salir", "estado", "preferencias"} {
		_, err := reader.Try(m, nil)
		wantCode(t, m, err, bus.CodeForbidden)
	}
	for _, m := range []string{"messages", "note", "feed", "human", "", "ENVIAR", bus.OpErase} {
		_, err := reader.Try(m, nil)
		if c := bus.CodeOf(err); err == nil || c != bus.CodeNoMethod && c != bus.CodeForbidden {
			t.Errorf("%q: got %v", m, err)
		}
	}
}

func TestRevokingCutsWhatWasSignedBefore(t *testing.T) {
	for name, body := range map[string]string{
		"the person": `{"tipo":"persona","valor":"ana"}`, "the execution": `{"tipo":"run","valor":"run-ana-director"}`, "the session": `{"tipo":"sesion","valor":"sid-ana"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := New(t, bus.Options{})
			w.Org("una")
			w.Org("otra")
			ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
			bea := w.Who("una", "agente", "bea", "director", "asm:1").Enter("Director")
			twin := w.Who("otra", "agente", "ana", "director", "asm:1").Enter("Director")
			stolen := ana.Actor()
			listening := make(chan error, 1)
			go func() { listening <- w.Bus.Stream(ctx, stolen, "", func(bus.Batch) error { return nil }) }()
			time.Sleep(200 * time.Millisecond)
			if _, err := w.Do("una", bus.OpRevoke, body); err != nil {
				t.Fatal(err)
			}
			_, err := w.Bus.Call(ctx, stolen, bus.Request{Method: "buzon", Body: []byte(`{"espacio":"asm:1"}`)})
			wantCode(t, "reading", err, bus.CodeRevoked)
			_, err = w.Bus.Call(ctx, stolen, bus.Request{Method: "estado", Body: []byte(`{"espacio":"asm:1"}`)})
			wantCode(t, "writing", err, bus.CodeRevoked)
			select {
			case err := <-listening:
				wantCode(t, "a stream already open", err, bus.CodeRevoked)
			case <-time.After(5 * time.Second):
				t.Error("the open stream goes on")
			}
			bea.Call("buzon", nil)
			twin.Call("buzon", nil) // same names, another organization
			ahead := ana.Claims()
			ahead["iat"], ahead["exp"] = w.Clock.Now().Add(3*time.Second).Unix(), w.Clock.Now().Add(time.Minute).Unix()
			late, err := w.Ring.Verify(w.Pass(ahead))
			if err != nil {
				t.Fatal(err)
			}
			_, err = w.Bus.Call(ctx, late, bus.Request{Method: "buzon", Body: []byte(`{"espacio":"asm:1"}`)})
			wantCode(t, "signed before by a clock that is ahead", err, bus.CodeRevoked)
			w.Clock.Add(7 * time.Second)
			ana.Call("buzon", nil) // signed afterwards, by a host that knows
		})
	}
}

func TestARetryIsTheSameWrite(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	w.Org("otra")
	for _, org := range []string{"una", "otra"} {
		ana := w.Who(org, "agente", "ana", "director", "asm:1").Enter("Director")
		bea := w.Who(org, "persona", "bea", "", "asm:1").Enter("Bea")
		args := Args{"a": "persona:bea", "cuerpo": "una vez en " + org, "clave": "la-misma-clave"}
		first, again := ana.Call("enviar", args), ana.Call("enviar", args)
		if first["numero"] != again["numero"] || again["repetido"] != true {
			t.Errorf("%s: %v and %v", org, first, again)
		}
		same(t, org, bea.Inbox(), []string{"una vez en " + org}) // in the other one, the same name isn't a retry
		args["cuerpo"] = "otra cosa"
		_, err := ana.Try("enviar", args)
		wantCode(t, "the same name for something else", err, bus.CodeOtherRetry)
		_, err = ana.Try("enviar", Args{"a": "persona:bea", "cuerpo": "x", "clave": ""})
		wantCode(t, "without a name", err, bus.CodeBadInput)
	}
}

func TestLimitsAreByPersonAndOrganization(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	w.Org("otra")
	if _, err := w.Do("una", bus.OpLimits, `{"topes":{"mensajes_minuto_persona":3,"texto_persona":100}}`); err != nil {
		t.Fatal(err)
	}
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	again := w.Who("una", "agente", "ana", "mecanica", "asm:1").Enter("Mecánica") // another agent of hers
	bea := w.Who("una", "persona", "bea", "", "asm:1").Enter("Bea")
	for i := 0; i < 3; i++ {
		ana.Send("persona:bea", "hola")
	}
	_, err := again.Try("enviar", Args{"a": "persona:bea", "cuerpo": "hola"})
	wantCode(t, "the fourth, from another agent of hers", err, bus.CodeTooMany)
	bea.Send("agente:director@ana", "yo sí puedo")
	w.Who("otra", "agente", "ana", "director", "asm:1").Enter("Director")
	w.Who("otra", "persona", "bea", "", "asm:1").Enter("Bea").Send("agente:director@ana", "y yo")

	w.Clock.Add(time.Minute)
	_, err = ana.Try("enviar", Args{"a": "persona:bea", "cuerpo": strings.Repeat("a", 95)})
	wantCode(t, "text past her share", err, bus.CodeFull)
	ana.Send("persona:bea", strings.Repeat("a", 80))
	for _, bad := range []string{`{"topes":{"mensajes_minuto":0}}`, `{"topes":{"inventado":3}}`, `{"topes":3}`} {
		_, err := w.Do("una", bus.OpLimits, bad)
		wantCode(t, bad, err, bus.CodeBadInput)
	}
}

// Everything that writes has a limit, and a message to many costs as many.
func TestWritingHasALimitWhateverItIs(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	if _, err := w.Do("una", bus.OpLimits, `{"topes":{"escrituras_minuto_persona":5,"entregas_minuto_persona":3}}`); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"bea", "eva"} {
		w.Who("una", "persona", p, "", "asm:1").Enter(p)
	}
	ana := w.Who("una", "agente", "ana", "a", "asm:1").Enter("A")
	ana.Send("*", "a las dos")
	_, err := ana.Try("enviar", Args{"a": "*", "cuerpo": "otra vez a las dos"})
	wantCode(t, "four deliveries of three", err, bus.CodeTooMany)
	ana.Send("persona:bea", "una cabe")
	ana.Call("estado", Args{"estado": "working"})
	_, err = ana.Try("estado", Args{"estado": "idle"})
	wantCode(t, "a sixth write", err, bus.CodeTooMany)
	ana.Call("buzon", nil) // reading isn't writing
	w.Clock.Add(time.Minute)
	ana.Call("estado", Args{"estado": "idle"})
}

func TestALongThreadComesByPages(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "agente", "ana", "a", "asm:1").Enter("A")
	w.Who("una", "persona", "bea", "", "asm:1").Enter("Bea")
	n := ana.Send("persona:bea", "0")
	for i := 1; i < 5; i++ {
		ana.Call("enviar", Args{"responde_a": n, "a": "persona:bea", "cuerpo": fmt.Sprint(i)})
	}
	var got []string
	after, pages := 0.0, 0
	for more := true; more; pages++ {
		m := ana.Call("hilo", Args{"numero": n, "despues_de": after, "limite": 2})
		got = append(got, Bodies(m)...)
		list := m["mensajes"].([]any)
		after, more = list[len(list)-1].(map[string]any)["numero"].(float64), m["hay_mas"].(bool)
	}
	same(t, "all of it, in order", got, []string{"0", "1", "2", "3", "4"})
	same(t, "pages", pages, 3)
}

func TestAThreadCantRunAway(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	if _, err := w.Do("una", bus.OpLimits, `{"topes":{"mensajes_minuto_hilo":4}}`); err != nil {
		t.Fatal(err)
	}
	a := w.Who("una", "agente", "ana", "a", "asm:1").Enter("A")
	b := w.Who("una", "agente", "ana", "b", "asm:1").Enter("B")
	n := a.Send("agente:b", "ping")
	var err error
	sent := 0
	for i := 0; i < 10 && err == nil; i++ {
		_, err = []*Caller{b, a}[i%2].Try("enviar", Args{"responde_a": n, "a": []string{"agente:a", "agente:b"}[i%2], "cuerpo": "ping"})
		if err == nil {
			sent++
		}
	}
	wantCode(t, "two agents answering each other", err, bus.CodeTooMany)
	same(t, "replies let through", sent, 4)
}

func TestPresenceComesFromSignsOfLife(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	bea := w.Who("una", "persona", "bea", "", "asm:1").Enter("Bea")
	here := func() (out []any) {
		for _, p := range bea.Call("participantes", nil)["participantes"].([]any) {
			out = append(out, p.(map[string]any)["persona"])
		}
		slices.SortFunc(out, func(a, b any) int { return strings.Compare(a.(string), b.(string)) })
		return out
	}
	w.Clock.Add(2 * time.Minute)
	ana.Call("buzon", nil) // a read counts, and writes nothing by itself
	w.Clock.Add(2 * time.Minute)
	same(t, "both", here(), []any{"ana", "bea"})
	if err := w.Bus.Work(ctx); err != nil {
		t.Fatal(err)
	}
	same(t, "after saving", here(), []any{"ana", "bea"})
	w.Clock.Add(4 * time.Minute)
	bea.Call("estado", nil)
	same(t, "ana went quiet", here(), []any{"bea"})
	if err := w.Bus.Work(ctx); err != nil {
		t.Fatal(err)
	}
	if got := column(w, "una", `SELECT kind||':'||person FROM events WHERE kind='salio'`); got != "salio:ana" {
		t.Errorf("events: %q", got)
	}
	_, err := ana.Try("estado", Args{"estado": "working"})
	wantCode(t, "a state without being in", err, bus.CodeNotEntered)
	ana.Enter("Director")
	same(t, "back", len(here()), 2)
}

// column reads as administration.
func column(w *World, org, query string) string {
	w.T.Helper()
	var out []string
	err := w.DB.Admin().Read(ctx, core.Scope{Org: org}, func(_ context.Context, tx core.Tx) error {
		rows, err := tx.Query(query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				return err
			}
			out = append(out, v)
		}
		return rows.Err()
	})
	if err != nil {
		w.T.Fatal(err)
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// Everything someone wrote freely comes in a field ending in
// "_ajeno" and nowhere else, in every answer.
func TestPeerTextIsAlwaysMarked(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "agente", "ana", "director", "asm:1")
	ana.Call("entrar", Args{"nombre": "MARCA-nombre", "actividad": "MARCA-actividad"})
	bea := w.Who("una", "persona", "bea", "", "asm:1").Enter("Bea")
	ana.Call("suscribir", Args{"temas": []string{"MARCA-tema"}})
	n := ana.Call("enviar", Args{"a": "persona:bea", "asunto": "MARCA-asunto", "cuerpo": "MARCA-cuerpo"})["numero"]
	id := ana.Call("dejar_relevo", Args{"nota": "MARCA-nota", "compartir": true})["numero"]
	found := map[string]bool{}
	var walk func(where string, marked bool, v any)
	walk = func(where string, marked bool, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, y := range x {
				if strings.Contains(k, "MARCA") {
					t.Errorf("%s: peer text as a key", where)
				}
				walk(where+"."+k, marked || strings.HasSuffix(k, "_ajeno"), y)
			}
		case []any:
			for _, y := range x {
				walk(where, marked, y)
			}
		case string:
			for _, m := range regexp.MustCompile(`(?i)MARCA-[a-z]+`).FindAllString(x, -1) {
				found[m] = true
				if !marked {
					t.Errorf("%s isn't marked as someone else's: %q", where, x)
				}
			}
		}
	}
	for method, args := range map[string]Args{"buzon": nil, "hilo": {"numero": n}, "hilos": nil, "participantes": nil, "relevos": nil, "relevo": {"numero": id}, "temas": nil} {
		walk(method, false, bea.Call(method, args))
	}
	batch, err := w.Bus.Poll(ctx, bea.Actor(), strings.Split(bea.Call("entrar", Args{"nombre": "Bea"})["cursor"].(string), ".")[0]+".0", 0)
	if err != nil || len(batch.Events) == 0 {
		t.Fatalf("events: %+v %v", batch, err)
	}
	raw, _ := json.Marshal(batch)
	if strings.Contains(string(raw), "MARCA") {
		t.Errorf("an event carries someone's text: %s", raw)
	}
	if len(found) != 6 {
		t.Errorf("only looked at %v", found)
	}
}

func TestErrorsCarryNobodysText(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	n := ana.Run("otra")
	n.Enter("MARCA")
	_, missing := ana.Try("hilo", Args{"numero": 999})
	bea := w.Who("una", "persona", "bea", "", "asm:1").Enter("Bea")
	id := ana.Send("persona:bea", "MARCA")
	eva := w.Who("una", "persona", "eva", "", "asm:1").Enter("Eva")
	_, notHers := eva.Try("hilo", Args{"numero": id})
	same(t, "what doesn't exist and what isn't yours", fmt.Sprint(missing), fmt.Sprint(notHers))
	_ = bea
}

// Following the events is being there: who only listens isn't thrown out, and
// still gets what is sent to everyone.
func TestListeningIsASignOfLife(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	bea := w.Who("una", "persona", "bea", "", "asm:1")
	cursor := bea.Call("entrar", Args{"nombre": "Bea"})["cursor"].(string)
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	for range 5 { // ten minutes
		w.Clock.Add(2 * time.Minute)
		cursor = poll(t, bea, cursor, 0).Cursor
		ana.Call("estado", nil)
		if err := w.Bus.Work(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := column(w, "una", `SELECT person FROM events WHERE kind='salio'`); got != "" {
		t.Errorf("taken for gone: %q", got)
	}
	ana.Send("*", "para todos")
	same(t, "bea's mail", bea.Inbox(), []string{"para todos"})
}

// Whoever is told no hears it at once, even if the organization is busy
// writing, and it is on record in the end.
func TestARefusalDoesntWaitForItsRecord(t *testing.T) {
	defer bus.RefusalsWait(50 * time.Millisecond)()
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	leave, err := w.Bus.HoldWriter(ctx, "una")
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	_, err = ana.Try("hilo", Args{"numero": 999}) // a read: it needs no turn to write
	wantCode(t, "the refusal", err, bus.CodeNotFound)
	if d := time.Since(began); d > 2*time.Second {
		t.Errorf("it took %s", d)
	}
	leave()
	w.Bus.Settle()
	same(t, "on record", column(w, "una", `SELECT code FROM audit WHERE method='hilo'`), "no_existe")
}

// A note written again takes the place of the one before, also in what the
// person has left to write.
func TestANoteWrittenAgainCountsOnce(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	for _, n := range []int{900, 1000, 400} {
		ana.Call("dejar_relevo", Args{"nota": strings.Repeat("a", n)})
		same(t, "bytes", column(w, "una", `SELECT bytes::text FROM usage WHERE person='ana'`), fmt.Sprint(n))
	}
	ana.Run("otra").Enter("Director").Call("dejar_relevo", Args{"nota": strings.Repeat("b", 100)})
	same(t, "bytes of two executions", column(w, "una", `SELECT bytes::text FROM usage WHERE person='ana'`), "500")
}

// What is past its time goes in one round, however many batches it takes.
func TestOldThingsGoInOneRound(t *testing.T) {
	defer bus.ForgetInBatchesOf(2)()
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	w.Who("una", "persona", "bea", "", "asm:1").Enter("Bea")
	for i := range 9 {
		ana.Send("persona:bea", fmt.Sprint(i))
	}
	w.Clock.Add(40 * 24 * time.Hour)
	if err := w.Bus.Work(ctx); err != nil {
		t.Fatal(err)
	}
	same(t, "left", column(w, "una", `SELECT count(*)::text FROM messages`), "0")
	same(t, "bytes", column(w, "una", `SELECT bytes::text FROM usage WHERE person='ana'`), "0")
}

// Nobody could be heard while the service was down: coming back late isn't
// everyone having left.
func TestALongStopDoesntThrowAnyoneOut(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	w.Clock.Add(20 * time.Minute)
	var err error
	if w.Bus, err = bus.New(ctx, w.DB, bus.Options{Now: w.Clock.Now}); err != nil {
		t.Fatal(err)
	}
	if err := w.Bus.Work(ctx); err != nil {
		t.Fatal(err)
	}
	if got := column(w, "una", `SELECT kind FROM events WHERE kind='salio'`); got != "" {
		t.Errorf("events: %q", got)
	}
	ana.Call("estado", Args{"estado": "working"})
	w.Clock.Add(4 * time.Minute) // and now she is quiet
	if err := w.Bus.Work(ctx); err != nil {
		t.Fatal(err)
	}
	if got := column(w, "una", `SELECT kind FROM events WHERE kind='salio'`); got != "salio" {
		t.Errorf("events: %q", got)
	}
}
