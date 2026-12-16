package core

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestATransactionInsideAnotherFailsAtOnce(t *testing.T) {
	s := newStore(t)
	start := time.Now()
	err := s.Write(context.Background(), Scope{}, func(ctx context.Context, _ Tx) error {
		return s.Write(ctx, Scope{}, func(context.Context, Tx) error { return nil })
	})
	if !errors.Is(err, ErrNested) {
		t.Fatalf("got %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("it waited %v for itself", d)
	}
}

func TestReadingTransactionsCantWriteNorHoldTheWriter(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	err := s.Read(ctx, Scope{}, func(_ context.Context, tx Tx) error {
		if _, err := tx.Exec(`DELETE FROM agents`); err == nil {
			t.Error("a read transaction deleted rows")
		}
		if _, err := tx.Emit(Event{Kind: "x"}); err == nil {
			t.Error("a read transaction emitted")
		}
		return s.Write(ctx, Scope{}, func(context.Context, Tx) error { return nil }) // another caller, same moment
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A message and its receipts are one thing: if delivering fails there must be
// no message, or its sender would believe it arrived.
func TestAFailedDeliveryLeavesNoMessage(t *testing.T) {
	s, ana, _, _ := trio(t)
	ctx := context.Background()
	if _, err := s.db.Exec(`CREATE TRIGGER fall BEFORE INSERT ON receipts BEGIN SELECT RAISE(ABORT,'cut'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(ctx, SendReq{From: ana.ID, To: "bea", Body: "hola"}); err == nil {
		t.Fatal("it said the message was sent")
	}
	if got, _ := s.RecentMessages(ctx, 10); len(got) != 0 {
		t.Fatalf("half a message stayed: %+v", got)
	}
}

// Binaries of the previous version share the database while sessions last.
func TestAnOlderBinaryKeepsWorkingOnThisDatabase(t *testing.T) {
	s, ana, bea, _ := trio(t)
	ctx := context.Background()
	first := send(t, s, SendReq{From: ana.ID, To: "bea", Body: "uno"})
	for _, q := range []string{ // as 0.1.4 writes them
		`INSERT INTO messages(thread_id,reply_to,sender_id,sender_name,target,subject,body,urgent,created_at) VALUES(0,0,'` + ana.ID + `','ana','bea','','dos',0,` + "9999999999999" + `)`,
		`INSERT INTO receipts(message_id,agent_id,mode,direct) VALUES(2,'` + bea.ID + `','full',1)`,
		`INSERT INTO events(ts,agent_id,agent_name,project,kind,summary) VALUES(1,'','','','x','y')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	third := send(t, s, SendReq{From: ana.ID, To: "bea", Body: "tres"})
	if first.ID != 1 || third.ID != 3 {
		t.Fatalf("numbers %d and %d, want 1 and 3", first.ID, third.ID)
	}
	got, err := s.Inbox(ctx, InboxReq{Agent: bea.ID})
	if err != nil || bodies(got) != "uno|dos|tres" {
		t.Fatalf("got %q (%v)", bodies(got), err)
	}
}

func TestUpgradingAddsColumnsAndKeepsMail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ana := reg(t, s, RegisterReq{Harness: "codex", Project: "api", Name: "ana", AnchorPID: 1})
	bea := reg(t, s, RegisterReq{Harness: "codex", Project: "api", Name: "bea", AnchorPID: 2})
	send(t, s, SendReq{From: ana.ID, To: "bea", Body: "antes"})
	// Back to what 0.1.4 left on disk.
	for _, c := range addedColumns {
		if c.column == "space" || c.column == "to_id" || c.column == "ref" {
			if _, err := s.db.Exec(`ALTER TABLE ` + c.table + ` DROP COLUMN ` + c.column); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := s.db.Exec(`UPDATE meta SET value='9' WHERE key='schema'`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	send(t, s, SendReq{From: ana.ID, To: "bea", Body: "después"})
	got, err := s.Inbox(context.Background(), InboxReq{Agent: bea.ID})
	if err != nil || bodies(got) != "antes|después" {
		t.Fatalf("got %q (%v)", bodies(got), err)
	}
}

func TestOnlyAnAgentOpensAThread(t *testing.T) {
	s, ana, _, _ := trio(t)
	m := send(t, s, SendReq{From: ana.ID, To: "bea", Body: "secreto"})
	for _, who := range []string{"", "nadie"} {
		if got, err := s.Thread(context.Background(), who, m.ID); err == nil {
			t.Fatalf("%q reads %q", who, bodies(got))
		}
	}
}

func TestBodiesKeepNoChannelOnlyAModelReads(t *testing.T) {
	if _, err := CheckBody(strings.Repeat("\U000E0100︁​⁠", 20)); err == nil {
		t.Fatal("a body of invisible characters was accepted")
	}
	for in, want := range map[string]string{
		"a︁️b":             "a️b", // only presentation selectors
		"a️️︎":             "a️",
		"a‍‌‍ b":           "a‍ b",
		"x‮abc‬⁦y":         "xabcy",
		"❤️‍\U0001F525 va": "❤️‍\U0001F525 va", // heart on fire
		"می‌خواهم\n\tok":   "می‌خواهم\n\tok",   // Persian needs its non-joiner
	} {
		if got := cleanBody(in); got != want {
			t.Errorf("%+q became %+q, want %+q", in, got, want)
		}
	}
}
