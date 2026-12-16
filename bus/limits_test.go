package bus

import (
	"context"
	"errors"
	"io"
	"log/slog"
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
		f, err := g.enter(c, org, "ana", u)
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
	hold, err := g.enter(ctx, "x", "ana", reading)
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
			f, err := g.enter(ctx, org, "ana", reading)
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
			f, err := g.enter(ctx, string(rune('a'+i%5)), string(rune('a'+i%30)), use(i%3))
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
	a, b := charge{"a", 2, 1}, charge{"b", 1, 1}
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
	hold, err := g.enter(ctx, "una", "ana", looking)
	if err != nil {
		t.Fatal(err)
	}
	c, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for range maxWaiting + 10 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = g.enter(c, "una", "ana", looking) }()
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
	leave, err := g.enter(quick, "una", "ana", reading)
	if err != nil {
		t.Fatalf("someone asking waits behind the streams: %v", err)
	}
	leave()
	stop()
	wg.Wait()
	hold()
}

// One person's runaway agent fills its own share of the line, not all of it.
func TestOnePersonDoesntFillTheLine(t *testing.T) {
	g := newGate(17)
	ctx := context.Background()
	hold, err := g.enter(ctx, "una", "ana", writing)
	if err != nil {
		t.Fatal(err)
	}
	c, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	var refused atomic.Int64
	for range maxWaiting {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := g.enter(c, "una", "ana", writing); CodeOf(err) == CodeBusy && err != nil {
				refused.Add(1)
			}
		}()
	}
	for began := time.Now(); refused.Load() < maxWaiting-maxWaitingPerson; time.Sleep(time.Millisecond) {
		if time.Since(began) > maxWait/2 { // later they would be giving up, not refused
			t.Fatalf("only %d of ana's were refused", refused.Load())
		}
	}
	waits := make(chan error, 1)
	quick, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	go func() { _, err := g.enter(quick, "una", "bea", writing); waits <- err }()
	if err := <-waits; CodeOf(err) == CodeBusy && errors.As(err, new(*Error)) {
		t.Errorf("there is no room in the line for bea: %v", err)
	}
	stop()
	wg.Wait()
	hold()
}

func TestManyAtOnceCostAsMany(t *testing.T) {
	now := time.Now()
	r := &rates{now: func() time.Time { return now }}
	if r.take(charge{"a", 10, 8}) != 0 || r.take(charge{"a", 10, 3}) == 0 || r.take(charge{"a", 10, 2}) != 0 {
		t.Fatal("ten a minute aren't ten")
	}
	if r.take(charge{"b", 10, 500}) != 0 { // or it could never be sent
		t.Fatal("one bigger than a minute's doesn't fit in an empty one")
	}
	if r.take(charge{"b", 10, 1}) == 0 {
		t.Fatal("it cost less than it is")
	}
}

// What fails for one organization waits, longer each time, and doesn't take
// the turn of the rest.
func TestAFailingOrganizationIsLeftForLater(t *testing.T) {
	now := time.Now()
	b := &Bus{now: func() time.Time { return now }, log: slog.New(slog.NewTextHandler(io.Discard, nil)), ledger: noLedger{}}
	tries := 0
	bad := func() error { tries++; return errors.New("no") }
	for range 30 { // half an hour, a round a minute
		b.attempt("mala", bad)
		now = now.Add(time.Minute)
	}
	if tries < 3 || tries > 6 {
		t.Errorf("tried %d times in 30 rounds", tries)
	}
	ran := false
	b.attempt("buena", func() error { ran = true; return nil })
	if _, failed, last := b.Pending(); !ran || failed != 1 || last != nil {
		t.Errorf("ran %v, %d failed, %v", ran, failed, last)
	}
	now = now.Add(time.Hour)
	b.attempt("mala", func() error { return nil })
	if _, failed, _ := b.Pending(); failed != 0 {
		t.Error("it worked and still counts as failed")
	}
}
