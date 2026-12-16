package server

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/romanpert/ainterlinked/bus"
)

// TestLoad measures one organization at its limits: 200 agents of 40 people,
// each with its event stream open, sending between all of them the 600
// messages a minute allowed, while another organization does its own quiet
// work. AINTERLINKED_TEST_CARGA is for how many seconds. It needs a Postgres
// that writes for real (fsync on), or it measures nothing.
func TestLoad(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("AINTERLINKED_TEST_CARGA"))
	if secs == 0 {
		t.Skip("AINTERLINKED_TEST_CARGA not set: seconds of load")
	}
	r := running(t)
	http.DefaultTransport.(*http.Transport).MaxIdleConnsPerHost = 500
	var fsync string
	withSuper(t, r.db, `SHOW fsync`, &fsync)
	const people, each = 40, 5
	r.org("grande")
	r.org("tranquila")
	if a := r.admin("grande", bus.OpLimits, `{"topes":{"mensajes_minuto_persona":600,"mensajes_minuto_agente":600}}`); a.status != 200 {
		t.Fatalf("%+v", a)
	}

	var mu sync.Mutex
	took := map[string][]time.Duration{}
	codes := map[string]int{}
	var arrive []time.Duration
	sentAt := map[int64]time.Time{}
	timed := func(what string, fn func() reply) reply {
		began := time.Now()
		a := fn()
		mu.Lock()
		took[what] = append(took[what], time.Since(began))
		if a.status != 200 {
			codes[what+" "+a.code()]++
		}
		mu.Unlock()
		return a
	}
	type agent struct{ org, person, slug string }
	in := func(a agent) string { return r.pass(a.org, "agente", a.person, a.slug) }
	var all []agent
	for p := range people {
		for i := range each {
			all = append(all, agent{"grande", fmt.Sprintf("p%d", p), fmt.Sprintf("a%d", i)})
		}
	}
	for _, a := range all {
		r.enter(a.org, "agente", a.person, a.slug)
	}
	quiet := []agent{{"tranquila", "ana", "a0"}, {"tranquila", "ana", "a1"}}
	for _, a := range quiet {
		r.enter(a.org, "agente", a.person, a.slug)
	}
	broken := 0
	var cuts []func()
	for _, a := range all {
		c, cut := r.stream(t, in(a), "")
		cuts = append(cuts, cut)
		go func() {
			for b := range c {
				now := time.Now()
				mu.Lock()
				for _, e := range b.Events {
					if at, ok := sentAt[e.Ref]; ok && e.ForYou {
						arrive = append(arrive, now.Sub(at))
					}
				}
				mu.Unlock()
			}
			mu.Lock()
			broken++
			mu.Unlock()
		}()
	}

	stop := time.Now().Add(time.Duration(secs) * time.Second)
	var wg sync.WaitGroup
	loop := func(every time.Duration, fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(rand.N(every))
			for time.Now().Before(stop) {
				go fn()
				time.Sleep(every)
			}
		}()
	}
	for i, a := range all {
		to := all[(i+1+i/each%7)%len(all)]
		loop(20*time.Second, func() { // 10 a second between all: the limit
			began := time.Now()
			x := timed("enviar", func() reply {
				return r.post("enviar", in(a), fmt.Sprintf("clave-%d-%d", i, began.UnixNano()), fmt.Sprintf(`{"espacio":"asm:1","a":"agente:%s@%s","cuerpo":"hola"}`, to.slug, to.person))
			})
			if n, ok := x.body["numero"].(float64); ok {
				mu.Lock()
				sentAt[int64(n)] = began
				mu.Unlock()
			}
		})
		loop(10*time.Second, func() {
			timed("estado", func() reply {
				return r.post("estado", in(a), "", fmt.Sprintf(`{"espacio":"asm:1","estado":"working","actividad":"paso %d"}`, rand.IntN(1e6)))
			})
		})
		loop(10*time.Second, func() {
			x := timed("buzon", func() reply { return r.post("buzon", in(a), "", `{"espacio":"asm:1"}`) })
			if list, _ := x.body["mensajes"].([]any); len(list) > 0 {
				n := list[0].(map[string]any)["numero"]
				timed("confirmar", func() reply {
					return r.post("confirmar", in(a), "", fmt.Sprintf(`{"espacio":"asm:1","numeros":[%v]}`, n))
				})
			}
		})
	}
	loop(100*time.Millisecond, func() {
		timed("otra empresa: buzon", func() reply { return r.post("buzon", in(quiet[0]), "", `{"espacio":"asm:1"}`) })
	})
	loop(250*time.Millisecond, func() {
		timed("otra empresa: estado", func() reply {
			return r.post("estado", in(quiet[1]), "", fmt.Sprintf(`{"espacio":"asm:1","actividad":"paso %d"}`, rand.IntN(1e6)))
		})
	})
	wg.Wait()
	time.Sleep(2 * time.Second)
	mu.Lock()
	defer mu.Unlock()
	t.Logf("fsync=%s, %d agents, %d s, streams that broke: %d, refused: %v", fsync, len(all), secs, broken, codes)
	show := func(what string, d []time.Duration) time.Duration {
		if len(d) == 0 {
			t.Errorf("%s: never", what)
			return 0
		}
		slices.Sort(d)
		at := func(q float64) time.Duration { return d[int(q*float64(len(d)-1))].Round(100 * time.Microsecond) }
		t.Logf("%-22s n=%-6d p50=%-9v p95=%-9v p99=%-9v max=%v", what, len(d), at(.5), at(.95), at(.99), at(1))
		return at(.95)
	}
	for _, what := range []string{"enviar", "estado", "confirmar", "buzon", "otra empresa: buzon", "otra empresa: estado"} {
		if p := show(what, took[what]); p > 50*time.Millisecond {
			t.Errorf("%s waits %v at p95, want 50ms at most", what, p)
		}
	}
	show("aviso en el flujo", arrive)
	if broken > 0 || len(codes) > 0 {
		t.Errorf("%d streams broke, refused %v", broken, codes)
	}
	for _, cut := range cuts {
		cut()
	}
}
