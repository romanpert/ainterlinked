// Package rulestest is the set of tests every backend passes: the rules of
// internal/core/rules.go, seen from three mailboxes of one organization.
package rulestest

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/romanpert/ainterlinked/internal/core"
)

// Env is a fresh, empty database with three mailboxes: Ana, Bea and Eva.
type Env struct {
	Ana, Bea, Eva string
	// Space is where everything happens.
	Space string
	// As runs fn in a write transaction on behalf of a mailbox.
	As func(box string, fn func(core.Tx) error) error
}

// Run passes the whole set against databases made by open.
func Run(t *testing.T, open func(t *testing.T) Env) {
	for _, c := range []struct {
		name string
		fn   func(t *testing.T, e Env)
	}{
		{"a message reaches the mailboxes it was delivered to", delivers},
		{"a private reply to a broadcast stays private", privateReply},
		{"only a message of yours can be answered", onlyYours},
		{"conversations count and quote only your messages", conversations},
		{"confirming is per message and once", confirms},
		{"a mailbox listed twice gets it once, in the richer mode", twice},
		{"topics", topics},
		{"delivery settings", prefs},
		{"a handover is replaced by its own session only", handover},
		{"events are numbered without gaps", events},
		{"an error undoes everything", undone},
	} {
		t.Run(c.name, func(t *testing.T) { t.Parallel(); c.fn(t, open(t)) })
	}
}

func (e Env) as(t *testing.T, box string, fn func(tx core.Tx) error) {
	t.Helper()
	if err := e.As(box, fn); err != nil {
		t.Fatal(err)
	}
}

func full(boxes ...string) []core.Delivery {
	out := make([]core.Delivery, 0, len(boxes))
	for _, b := range boxes {
		out = append(out, core.Delivery{Box: b, Mode: core.ModeFull, Direct: true})
	}
	return out
}

func (e Env) send(t *testing.T, from string, replyTo int64, body string, to []core.Delivery) core.Message {
	t.Helper()
	var m core.Message
	e.as(t, from, func(tx core.Tx) error {
		m = core.Message{FromID: from, From: "quien", Target: "a", Subject: "de " + body, Body: body, ReplyTo: replyTo, CreatedAt: 1000}
		if replyTo > 0 {
			p, err := core.ParentOf(tx, from, replyTo, false)
			if err != nil {
				return err
			}
			m.ThreadID = p.ThreadID
		}
		var err error
		if m, err = core.PutMessage(tx, m, e.Space); err != nil {
			return err
		}
		return core.Deliver(tx, m.ID, e.Space, to)
	})
	return m
}

func (e Env) thread(box string, id int64) (string, error) {
	var out []string
	err := e.As(box, func(tx core.Tx) error {
		list, err := core.ReadThread(tx, box, id, 0, 0, false)
		for _, m := range list {
			out = append(out, m.Body)
		}
		return err
	})
	return strings.Join(out, "|"), err
}

func want(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %q, want %q", what, got, want)
	}
}

func delivers(t *testing.T, e Env) {
	m := e.send(t, e.Ana, 0, "hola", full(e.Bea))
	if m.ID != 1 || m.ThreadID != 1 {
		t.Fatalf("got #%d in thread #%d, want 1 and 1", m.ID, m.ThreadID)
	}
	for _, box := range []string{e.Ana, e.Bea} {
		got, err := e.thread(box, m.ID)
		if err != nil {
			t.Fatal(err)
		}
		want(t, "thread", got, "hola")
	}
	if got, err := e.thread(e.Eva, m.ID); !errors.Is(err, core.ErrNoMessage) {
		t.Fatalf("eva reads %q (%v)", got, err)
	}
	if _, err := e.thread(e.Eva, 999); !errors.Is(err, core.ErrNoMessage) {
		t.Fatalf("a message that doesn't exist answers %v", err)
	}
}

func privateReply(t *testing.T, e Env) {
	all := e.send(t, e.Ana, 0, "difusion", full(e.Bea, e.Eva))
	private := e.send(t, e.Bea, all.ID, "secreto", full(e.Ana))
	if private.ThreadID != all.ThreadID {
		t.Fatal("a reply must join its thread")
	}
	for box, w := range map[string]string{e.Ana: "difusion|secreto", e.Bea: "difusion|secreto", e.Eva: "difusion"} {
		got, err := e.thread(box, all.ID)
		if err != nil {
			t.Fatal(err)
		}
		want(t, "thread", got, w)
	}
	if got, err := e.thread(e.Eva, private.ID); !errors.Is(err, core.ErrNoMessage) {
		t.Fatalf("eva opens the private reply by its number: %q (%v)", got, err)
	}
}

func onlyYours(t *testing.T, e Env) {
	m := e.send(t, e.Ana, 0, "secreto", full(e.Bea))
	for box, ok := range map[string]bool{e.Ana: true, e.Bea: true, e.Eva: false} {
		err := e.As(box, func(tx core.Tx) error { _, err := core.ParentOf(tx, box, m.ID, false); return err })
		if ok && err != nil || !ok && !errors.Is(err, core.ErrNoMessage) {
			t.Fatalf("allowed=%v, got %v", ok, err)
		}
	}
}

func conversations(t *testing.T, e Env) {
	first := e.send(t, e.Ana, 0, "nomina", full(e.Bea))
	e.send(t, e.Bea, first.ID, "os junto", full(e.Ana, e.Eva))
	e.send(t, e.Ana, 0, "otro tema", []core.Delivery{{Box: e.Eva, Mode: core.ModeBrief}}) // a brief is no conversation
	for box, w := range map[string]string{
		e.Ana: "#3 de otro tema 1 otro tema; #1 de nomina 2 os junto",
		e.Bea: "#1 de nomina 2 os junto",
		e.Eva: "#1 de os junto 1 os junto",
	} {
		e.as(t, box, func(tx core.Tx) error {
			list, err := core.ListThreads(tx, box, 10)
			if err != nil {
				return err
			}
			got := make([]string, 0, len(list))
			for _, s := range list {
				got = append(got, fmt.Sprintf("#%d %s %d %s", s.ThreadID, s.Subject, s.Count, s.Last.Body))
			}
			want(t, "conversations", strings.Join(got, "; "), w)
			// Each one listed opens by its number, with what was counted.
			for _, s := range list {
				msgs, err := core.ReadThread(tx, box, s.ThreadID, 0, 0, false)
				if err != nil {
					return fmt.Errorf("opening #%d: %w", s.ThreadID, err)
				}
				if len(msgs) != s.Count {
					t.Errorf("#%d opens with %d messages, the list says %d", s.ThreadID, len(msgs), s.Count)
				}
			}
			return nil
		})
	}
}

func confirms(t *testing.T, e Env) {
	a := e.send(t, e.Ana, 0, "uno", full(e.Bea, e.Eva))
	b := e.send(t, e.Ana, 0, "dos", full(e.Bea))
	confirm := func(box string, ids ...int64) (out []int64) {
		e.as(t, box, func(tx core.Tx) error { var err error; out, err = core.Confirm(tx, box, ids, 2000); return err })
		return out
	}
	if got := confirm(e.Eva, b.ID, 999); len(got) != 0 {
		t.Fatalf("eva confirmed someone else's mail: %v", got)
	}
	if got := confirm(e.Bea, b.ID); !slices.Equal(got, []int64{b.ID}) {
		t.Fatalf("got %v", got)
	}
	if got := confirm(e.Bea, a.ID, b.ID); !slices.Equal(got, []int64{a.ID}) {
		t.Fatalf("the second time got %v, want only #%d", got, a.ID)
	}
	if got := confirm(e.Eva, a.ID); !slices.Equal(got, []int64{a.ID}) {
		t.Fatalf("bea's confirmation counted for eva: %v", got)
	}
}

func twice(t *testing.T, e Env) {
	m := e.send(t, e.Ana, 0, "hola", []core.Delivery{{Box: e.Bea, Mode: core.ModeBrief}, {Box: e.Bea, Mode: core.ModeFull, Direct: true}})
	e.as(t, e.Bea, func(tx core.Tx) error {
		var n, direct int
		var mode string
		if err := tx.QueryRow(`SELECT count(*), max(mode), max(direct) FROM receipts WHERE message_id=? AND agent_id=?`, m.ID, e.Bea).Scan(&n, &mode, &direct); err != nil {
			return err
		}
		if n != 1 || mode != core.ModeFull || direct != 1 {
			t.Fatalf("got %d receipts, mode %s, direct %d", n, mode, direct)
		}
		return nil
	})
}

func topics(t *testing.T, e Env) {
	e.as(t, e.Ana, func(tx core.Tx) error {
		for _, raw := range []string{"#Reload", "api:brief", "reload:brief"} {
			if err := core.Follow(tx, e.Ana, raw, e.Space); err != nil {
				return err
			}
		}
		return core.Unfollow(tx, e.Ana, "#api")
	})
	e.as(t, e.Ana, func(tx core.Tx) error {
		got, err := core.Followed(tx, e.Ana)
		want(t, "topics", fmt.Sprint(got), "map[reload:brief]")
		return err
	})
	for _, raw := range []string{"", "#", "x:loud"} {
		if err := e.As(e.Ana, func(tx core.Tx) error { return core.Follow(tx, e.Ana, raw, e.Space) }); !errors.Is(err, core.ErrBadTopic) {
			t.Fatalf("%q: got %v", raw, err)
		}
	}
	err := e.As(e.Bea, func(tx core.Tx) error {
		for i := 0; i < 51; i++ {
			if err := core.Follow(tx, e.Bea, fmt.Sprintf("t%d", i), e.Space); err != nil {
				return err
			}
		}
		return nil
	})
	if !errors.Is(err, core.ErrTooManyTopics) {
		t.Fatalf("got %v", err)
	}
}

func prefs(t *testing.T, e Env) {
	set := func(r core.PrefsReq) {
		t.Helper()
		e.as(t, e.Ana, func(tx core.Tx) error { return core.PutPrefs(tx, e.Ana, r) })
	}
	get := func() (p core.Prefs) {
		e.as(t, e.Ana, func(tx core.Tx) error { var err error; p, err = core.ReadPrefs(tx, e.Ana); return err })
		return p
	}
	mode := func() (m string) {
		e.as(t, e.Ana, func(tx core.Tx) error { var err error; m, err = core.BroadcastMode(tx, e.Ana); return err })
		return m
	}
	want(t, "default", mode(), core.DefaultBroadcasts)
	set(core.PrefsReq{Broadcasts: core.ModeOff, MaxChars: 900})
	set(core.PrefsReq{MaxMessages: 7})
	want(t, "kept", fmt.Sprint(get()), fmt.Sprint(core.Prefs{Broadcasts: core.ModeOff, MaxChars: 900, MaxMessages: 7}))
	want(t, "chosen", mode(), core.ModeOff)
	set(core.PrefsReq{Reset: true, MaxMessages: 3})
	want(t, "reset", fmt.Sprint(get()), fmt.Sprint(core.Prefs{MaxMessages: 3}))
}

func handover(t *testing.T, e Env) {
	put := func(session, source, body string) (id int64) {
		e.as(t, e.Ana, func(tx core.Tx) error {
			var err error
			id, err = core.PutHandover(tx, core.Handover{AgentID: e.Ana, Name: "ana", Harness: "codex", Source: source, Gist: body, Body: body, CreatedAt: 1}, session, e.Space)
			return err
		})
		return id
	}
	first := put("s1", core.SourceAuto, "resumen")
	if again := put("s1", core.SourceAgent, "nota"); again != first {
		t.Fatalf("a session has one handover: #%d and #%d", first, again)
	}
	if id := put("s1", core.SourceAuto, "resumen nuevo"); id != 0 {
		t.Fatal("an automatic handover replaced the agent's own")
	}
	if other := put("s2", core.SourceAgent, "otra"); other == first {
		t.Fatal("another session replaced it")
	}
	e.as(t, e.Ana, func(tx core.Tx) error {
		var body string
		err := tx.QueryRow(`SELECT body FROM handovers WHERE id=?`, first).Scan(&body)
		want(t, "body", body, "nota")
		return err
	})
}

func events(t *testing.T, e Env) {
	var got []int64
	emit := func(box string, fail bool) {
		err := e.As(box, func(tx core.Tx) error {
			id, err := tx.Emit(core.Event{TS: 1, AgentID: box, Kind: "status", Space: e.Space})
			if err != nil {
				return err
			}
			if fail {
				return errors.New("undo")
			}
			got = append(got, id)
			return nil
		})
		if err != nil && !fail {
			t.Fatal(err)
		}
	}
	emit(e.Ana, false)
	emit(e.Bea, true) // its number must not be lost
	emit(e.Eva, false)
	if len(got) != 2 || got[1] != got[0]+1 {
		t.Fatalf("got %v, want two in a row", got)
	}
}

func undone(t *testing.T, e Env) {
	cut := errors.New("cut")
	err := e.As(e.Ana, func(tx core.Tx) error {
		if _, err := core.PutMessage(tx, core.Message{FromID: e.Ana, From: "ana", Target: "bea", Body: "x", CreatedAt: 1}, e.Space); err != nil {
			return err
		}
		return cut
	})
	if !errors.Is(err, cut) {
		t.Fatalf("got %v", err)
	}
	if m := e.send(t, e.Ana, 0, "y", full(e.Bea)); m.ID != 1 {
		t.Fatalf("the undone message kept its number: next is #%d", m.ID)
	}
}
