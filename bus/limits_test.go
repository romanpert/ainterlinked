package bus

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestABusyOrganizationMakesOnlyItselfWait(t *testing.T) {
	g := newGate(6)
	ctx := context.Background()
	var leave []func()
	enter := func(org string, u use) (func(), bool) {
		c, stop := context.WithTimeout(ctx, 100*time.Millisecond)
		defer stop()
		f, err := g.enter(c, org, u)
		return f, err == nil
	}
	for range readersPerOrg {
		f, ok := enter("grande", reading)
		if !ok {
			t.Fatal("it can't even read")
		}
		leave = append(leave, f)
	}
	if _, ok := enter("grande", reading); ok {
		t.Fatal("one organization took more readers than its share")
	}
	f, ok := enter("grande", writing)
	if !ok {
		t.Fatal("its reads keep it from writing")
	}
	leave = append(leave, f)
	if _, ok := enter("grande", writing); ok {
		t.Fatal("two writers at once in one organization")
	}
	f, ok = enter("chica", reading)
	if !ok {
		t.Fatal("the other organization waits for the busy one")
	}
	leave = append(leave, f)
	for _, f := range leave {
		f()
	}
	if g.free != 6 || len(g.orgs) != 0 || len(g.turns) != 0 {
		t.Fatalf("left behind: %d free, %d organizations, %d turns", g.free, len(g.orgs), len(g.turns))
	}
}

// With every connection taken, whoever comes next goes by turns between
// organizations and not by who asked first or most.
func TestTurnsGoRoundOrganizations(t *testing.T) {
	g := newGate(1)
	ctx := context.Background()
	hold, err := g.enter(ctx, "x", reading)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var order []string
	var wg sync.WaitGroup
	ask := func(org string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, err := g.enter(ctx, org, reading)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			order = append(order, org)
			mu.Unlock()
			f()
		}()
		time.Sleep(20 * time.Millisecond)
	}
	for range 5 {
		ask("grande")
	}
	ask("chica")
	hold()
	wg.Wait()
	if len(order) != 6 || order[0] != "chica" && order[1] != "chica" {
		t.Fatalf("the small one waited for the big one's line: %v", order)
	}
}

func TestTheGateHoldsUnderLoad(t *testing.T) {
	g := newGate(4)
	var now, top atomic.Int64
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, stop := context.WithCancel(context.Background())
			if i%7 == 0 { // some give up while waiting
				go func() { time.Sleep(time.Millisecond); stop() }()
			}
			defer stop()
			f, err := g.enter(ctx, string(rune('a'+i%5)), use(i%3))
			if err != nil {
				return
			}
			if n := now.Add(1); n > top.Load() {
				top.Store(n)
			}
			time.Sleep(time.Millisecond)
			now.Add(-1)
			f()
		}()
	}
	wg.Wait()
	if top.Load() > 4 {
		t.Errorf("%d at once, of 4", top.Load())
	}
	if g.free != 4 || len(g.orgs) != 0 {
		t.Errorf("left behind: %d free of 4, %d organizations", g.free, len(g.orgs))
	}
}

func TestBucketsRefillAndChargeAllOrNone(t *testing.T) {
	now := time.Now()
	r := &rates{now: func() time.Time { return now }}
	a, b := charge{"a", 2}, charge{"b", 1}
	if r.take(a, b) != 0 {
		t.Fatal("the first one doesn't fit")
	}
	if r.take(a, b) == 0 {
		t.Fatal("b had nothing left")
	}
	if r.take(a) != 0 {
		t.Fatal("a paid for what b refused")
	}
	wait := r.take(a)
	if wait <= 0 || wait > 30*time.Second {
		t.Fatalf("come back in %v, want within 30 s", wait)
	}
	now = now.Add(wait)
	if r.take(a) != 0 {
		t.Fatal("it came back when told and it doesn't fit")
	}
}

// Two hundred streams look at once and someone asks for their mailbox.
func TestAskingGoesBeforeStreams(t *testing.T) {
	g := newGate(17)
	ctx := context.Background()
	hold, err := g.enter(ctx, "una", looking)
	if err != nil {
		t.Fatal(err)
	}
	c, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for range maxWaiting + 10 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = g.enter(c, "una", looking) }()
	}
	for {
		g.mu.Lock()
		n := len(g.orgs["una"].waiting)
		g.mu.Unlock()
		if n == maxWaiting+10 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	quick, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	leave, err := g.enter(quick, "una", reading)
	if err != nil {
		t.Fatalf("someone asking waits behind the streams: %v", err)
	}
	leave()
	stop()
	wg.Wait()
	hold()
}
