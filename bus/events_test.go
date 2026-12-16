package bus_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/romanpert/ainterlinked/bus"
	. "github.com/romanpert/ainterlinked/bus/bustest"
)

func kinds(b bus.Batch) string {
	var out []string
	for _, e := range b.Events {
		out = append(out, fmt.Sprintf("%s:%s:%d", e.Kind, e.From.Person, e.Ref))
	}
	return strings.Join(out, ",")
}

func poll(t *testing.T, c *Caller, since string, wait time.Duration) bus.Batch {
	t.Helper()
	b, err := c.W.Bus.Poll(ctx, c.Actor(), since, wait)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestACursorResumesWithoutGapsOrOthersBusiness(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	bea := w.Who("una", "persona", "bea", "", "asm:1")
	start := bea.Call("entrar", Args{"nombre": "Bea"})["cursor"].(string)
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	eva := w.Who("una", "persona", "eva", "", "asm:1").Enter("Eva")

	first := poll(t, bea, start, 0)
	same(t, "who came in", kinds(first), "entro:ana:0,entro:eva:0")
	one := ana.Send("persona:bea", "uno")
	ana.Send("persona:eva", "no es para bea")
	bea.Send("persona:eva", "lo mío no me lo cuentan")
	two := ana.Send("persona:bea", "dos")

	got := poll(t, bea, first.Cursor, 0)
	same(t, "bea's events", kinds(got), fmt.Sprintf("mensaje:ana:%d,mensaje:ana:%d", one, two))
	// Cut after the first one: the rest comes again, nothing is lost.
	same(t, "resumed halfway", kinds(poll(t, bea, got.Events[0].Cursor, 0)), fmt.Sprintf("mensaje:ana:%d", two))
	same(t, "up to date", kinds(poll(t, bea, got.Cursor, 0)), "")
	// Another execution of hers resumes with the same cursor.
	again := w.Who("una", "persona", "bea", "", "asm:1")
	same(t, "with a new pass", kinds(poll(t, again, first.Cursor, 0)), kinds(got))
	// A cursor isn't a permission: with hers, eva sees her own.
	if k := kinds(poll(t, eva, first.Cursor, 0)); strings.Count(k, "mensaje") != 2 || strings.Contains(k, fmt.Sprint(one)+",") {
		t.Errorf("eva, with bea's cursor: %s", k)
	}
	// Receiving isn't reading.
	same(t, "still unread", bea.Inbox(), []string{"uno", "dos"})
}

func TestACursorFromElsewhereStartsOver(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	now := poll(t, ana, "", 0)
	if now.Restart || now.Cursor == "" {
		t.Fatalf("got %+v", now)
	}
	epoch, _, _ := strings.Cut(now.Cursor, ".")
	for name, cur := range map[string]string{"another database": "0123456789abcdef.1", "ahead of it": epoch + ".999", "nonsense": "hola", "negative": epoch + ".-1"} {
		if b := poll(t, ana, cur, 0); !b.Restart || len(b.Events) > 0 || b.Cursor != now.Cursor {
			t.Errorf("%s: %+v", name, b)
		}
	}
	// Older than what is kept.
	w.Clock.Add(8 * 24 * time.Hour)
	if err := w.Bus.Work(ctx); err != nil {
		t.Fatal(err)
	}
	if b := poll(t, ana, epoch+".0", 0); !b.Restart {
		t.Errorf("events were forgotten and it doesn't say so: %+v", b)
	}
}

func TestAWaitingCallerHearsAtOnce(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	w.Org("otra")
	bea := w.Who("una", "persona", "bea", "", "asm:1").Enter("Bea")
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	far := w.Who("otra", "agente", "ana", "director", "asm:1").Enter("Director")
	since := poll(t, bea, "", 0).Cursor
	type heard struct {
		b    bus.Batch
		took time.Duration
	}
	out := make(chan heard, 1)
	go func() {
		start := time.Now()
		b, _ := w.Bus.Poll(ctx, bea.Actor(), since, 20*time.Second)
		out <- heard{b, time.Since(start)}
	}()
	time.Sleep(300 * time.Millisecond)
	w.Who("otra", "persona", "bea", "", "asm:1").Enter("Bea")
	far.Send("persona:bea", "en otra empresa")
	select {
	case h := <-out:
		t.Fatalf("another organization woke it with %+v", h.b)
	case <-time.After(300 * time.Millisecond):
	}
	sent := time.Now()
	ana.Send("persona:bea", "hola")
	h := <-out
	if len(h.b.Events) != 1 || time.Since(sent) > 3*time.Second {
		t.Fatalf("got %+v after %v", h.b, time.Since(sent))
	}
}

// The store announces each commit; if an announcement were lost, the second
// look finds it.
func TestTheSecondLookFindsWhatNobodyAnnounced(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	bea := w.Who("una", "persona", "bea", "", "asm:1").Enter("Bea")
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	since := poll(t, bea, "", 0).Cursor
	if err := w.Bus.Look(ctx); err != nil {
		t.Fatal(err)
	}
	quiet := w.Bus
	w.Bus = nil // commits announce to nobody from here on
	out := make(chan bus.Batch, 1)
	actor := bea.Actor()
	go func() { b, _ := quiet.Poll(ctx, actor, since, 20*time.Second); out <- b }()
	time.Sleep(300 * time.Millisecond)
	if _, err := quiet.Call(ctx, ana.Actor(), bus.Request{Method: "enviar", Retry: "una-clave", Body: []byte(`{"espacio":"asm:1","a":"persona:bea","cuerpo":"hola"}`)}); err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-out:
		t.Fatalf("it wasn't announced and arrived: %+v", b)
	case <-time.After(400 * time.Millisecond):
	}
	if err := quiet.Look(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-out:
		if len(b.Events) != 1 {
			t.Fatalf("got %+v", b)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the second look didn't wake it")
	}
}

func TestAStreamEndsWithItsPassAndResumesWithAnother(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	bea := w.Who("una", "persona", "bea", "", "asm:1").Enter("Bea")
	ana := w.Who("una", "agente", "ana", "director", "asm:1").Enter("Director")
	var mu sync.Mutex
	last := ""
	ended := make(chan error, 1)
	go func() {
		ended <- w.Bus.Stream(ctx, bea.Actor(), "", func(b bus.Batch) error { mu.Lock(); last = b.Cursor; mu.Unlock(); return nil })
	}()
	time.Sleep(300 * time.Millisecond)
	w.Clock.Add(5 * time.Minute) // the pass is over
	ana.Send("persona:bea", "mientras no estabas")
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream outlives its pass")
	}
	mu.Lock()
	defer mu.Unlock()
	if got := kinds(poll(t, bea, last, 0)); strings.Count(got, "mensaje") > 1 {
		t.Errorf("resumed with %s", got)
	}
}

func TestStreamsAreLimitedPerPerson(t *testing.T) {
	w := New(t, bus.Options{})
	w.Org("una")
	if _, err := w.Do("una", bus.OpLimits, `{"topes":{"flujos_persona":2}}`); err != nil {
		t.Fatal(err)
	}
	bea := w.Who("una", "persona", "bea", "", "asm:1").Enter("Bea")
	eva := w.Who("una", "persona", "eva", "", "asm:1").Enter("Eva")
	c, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		a := bea.Actor()
		go func() { defer wg.Done(); _ = w.Bus.Stream(c, a, "", func(bus.Batch) error { return nil }) }()
	}
	time.Sleep(300 * time.Millisecond)
	_, err := w.Bus.Poll(ctx, bea.Actor(), "", 0)
	wantCode(t, "a third of hers", err, bus.CodeTooMany)
	poll(t, eva, "", 0)
	stop()
	wg.Wait()
	poll(t, bea, "", 0)
}
