package postgres_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/romanpert/ainterlinked/internal/core"
	"github.com/romanpert/ainterlinked/internal/core/rulestest"
	"github.com/romanpert/ainterlinked/store/postgres"
	"github.com/romanpert/ainterlinked/store/postgres/pgtest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.Drop()
	os.Exit(code)
}

var ctx = context.Background()

// The shared rules, the same set SQLite passes.
func TestSharedRules(t *testing.T) {
	rulestest.Run(t, func(t *testing.T) rulestest.Env {
		d := pgtest.New(t, nil)
		d.Org(t, "una")
		scopes := map[string]core.Scope{}
		for _, id := range []string{"ana", "bea", "eva"} {
			scopes[id] = d.Post(t, "una", "asm:1", id)
		}
		return rulestest.Env{
			Ana: "ana", Bea: "bea", Eva: "eva", Space: "asm:1",
			As: func(box string, fn func(core.Tx) error) error {
				return d.Write(ctx, scopes[box], func(_ context.Context, tx core.Tx) error { return fn(tx) })
			},
		}
	})
}

// world is two organizations with the same names, numbers and spaces.
type world struct {
	*pgtest.Database
	ana, bea, eva, far core.Scope // far is in another space of "una"
	other              core.Scope // ana's namesake in "otra"
}

func newWorld(t *testing.T) world {
	t.Helper()
	d := pgtest.New(t, nil)
	d.Org(t, "una")
	d.Org(t, "otra")
	w := world{Database: d,
		ana: d.Post(t, "una", "asm:1", "ana"), bea: d.Post(t, "una", "asm:1", "bea"), eva: d.Post(t, "una", "asm:1", "eva"),
		far: d.Post(t, "una", "asm:2", "far"), other: d.Post(t, "otra", "asm:1", "ana")}
	d.Post(t, "otra", "asm:1", "bea")
	return w
}

func (w world) send(t *testing.T, from core.Scope, body string, to ...string) core.Message {
	t.Helper()
	var m core.Message
	err := w.Write(ctx, from, func(_ context.Context, tx core.Tx) error {
		var err error
		m, err = core.PutMessage(tx, core.Message{FromID: from.Me, From: from.Me, Target: "x", Body: body, CreatedAt: 1}, from.Spaces[0])
		if err != nil {
			return err
		}
		var list []core.Delivery
		for _, b := range to {
			list = append(list, core.Delivery{Box: b, Mode: core.ModeFull})
			if _, err := tx.Emit(core.Event{TS: 1, AgentID: from.Me, Kind: "mensaje", Space: from.Spaces[0], To: b, Ref: m.ID}); err != nil {
				return err
			}
		}
		return core.Deliver(tx, m.ID, from.Spaces[0], list)
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// column reads one column of a statement that names no organization, space
// or mailbox: what a forgotten filter would show.
func (w world) column(t *testing.T, s core.Scope, query string) string {
	t.Helper()
	var out []string
	err := w.Read(ctx, s, func(_ context.Context, tx core.Tx) error {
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
		t.Fatal(err)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func TestAForgottenFilterShowsNothingThatIsntYours(t *testing.T) {
	w := newWorld(t)
	w.send(t, w.ana, "una-privado", "bea")
	w.send(t, w.other, "otra-privado", "bea")
	for _, c := range []struct {
		who   string
		scope core.Scope
		want  string
	}{
		{"its sender", w.ana, "una-privado"}, {"its reader", w.bea, "una-privado"},
		{"someone else in the space", w.eva, ""}, {"another space", w.far, ""}, {"the other organization", w.other, "otra-privado"},
	} {
		if got := w.column(t, c.scope, `SELECT body FROM messages`); got != c.want {
			t.Errorf("%s reads %q, want %q", c.who, got, c.want)
		}
		if got := w.column(t, c.scope, `SELECT m.body FROM receipts r JOIN messages m ON m.id=r.message_id`); got != c.want {
			t.Errorf("%s reads %q through receipts, want %q", c.who, got, c.want)
		}
		n := strings.Count(c.want, "-")
		if got := w.column(t, c.scope, `SELECT agent_id FROM receipts`); strings.Count(got, "bea") != n {
			t.Errorf("%s sees who received a message: %q", c.who, got)
		}
		if got := w.column(t, c.scope, `SELECT kind FROM events WHERE kind='mensaje'`); strings.Count(got, "mensaje") != n {
			t.Errorf("%s sees who writes to whom: %q", c.who, got)
		}
	}
	// The same reader without the space in its pass.
	noSpace := w.bea
	noSpace.Spaces = nil
	if got := w.column(t, noSpace, `SELECT body FROM messages`); got != "" {
		t.Errorf("without spaces it reads %q", got)
	}
}

func TestNobodyWritesAsSomeoneElse(t *testing.T) {
	w := newWorld(t)
	m := w.send(t, w.ana, "hola", "bea")
	insert := `INSERT INTO messages(id,thread_id,sender_id,sender_name,target,body,created_at,space%s) VALUES(77,77,'%s','x','x','x',1,'%s'%s)`
	for what, c := range map[string]struct {
		as  core.Scope
		sql string
	}{
		"a message from another mailbox":         {w.eva, fmt.Sprintf(insert, "", "ana", "asm:1", "")},
		"a message in another organization":      {w.eva, fmt.Sprintf(insert, ",org_id", "eva", "asm:1", ",'otra'")},
		"a message in a space out of its pass":   {w.eva, fmt.Sprintf(insert, "", "eva", "asm:2", "")},
		"a message for another person's account": {w.eva, fmt.Sprintf(insert, ",person", "eva", "asm:1", ",'persona-ana'")},
		"a message by another execution":         {w.eva, fmt.Sprintf(insert, ",author", "eva", "asm:1", ",'run-ana'")},
		"a receipt that opens ana's message":     {w.eva, fmt.Sprintf(`INSERT INTO receipts(message_id,agent_id,space) VALUES(%d,'eva','asm:1')`, m.ID)},
		"the same, as its sender":                {w.eva, fmt.Sprintf(`INSERT INTO receipts(message_id,agent_id,space,sender_id) VALUES(%d,'eva','asm:1','ana')`, m.ID)},
		"a mailbox with another's name":          {w.eva, `INSERT INTO posts(id,space,iss,kind,joined_event,joined_at) VALUES('ana2','asm:1','x','agente',0,0)`},
		"presence of another execution":          {w.eva, `INSERT INTO presence(run_id,post,space,started_at,last_seen) VALUES('run-ana','eva','asm:1',0,0)`},
		"an event of another's":                  {w.eva, `INSERT INTO events(id,ts,agent_id,kind,space) VALUES(99,1,'ana','left','asm:1')`},
		"another's topic":                        {w.eva, `INSERT INTO subscriptions(agent_id,topic,space) VALUES('ana','x','asm:1')`},
		"another's handover":                     {w.eva, `INSERT INTO handovers(id,agent_id,session_id,name,source,created_at,space) VALUES(9,'ana','s','x','agent',1,'asm:1')`},
		"another's quota":                        {w.eva, `INSERT INTO usage(person,bytes) VALUES('persona-ana',-1)`},
		"its own revocation":                     {w.eva, `DELETE FROM revocations`},
		"the audit trail":                        {w.eva, `SELECT count(*) FROM audit`},
		"its organization's state":               {w.eva, `UPDATE orgs SET state='active'`},
		"the sender of its own message":          {w.ana, `UPDATE messages SET sender_name='director'`},
		"when its mailbox joined":                {w.eva, `UPDATE posts SET joined_event=0`},
		"emptying a table":                       {w.ana, `TRUNCATE receipts`},
		"the audit trail in another's name":      {w.eva, `INSERT INTO audit(ts,iss,kind,person,method) VALUES(1,'x','agente','persona-ana','enviar')`},
		"having been here from the start": {func() core.Scope { s := w.eva; s.Me, s.Posts = "eva2", []string{"eva2"}; return s }(),
			`INSERT INTO posts(id,space,iss,kind,joined_event,joined_at) VALUES('eva2','asm:1','x','agente',0,0)`},
	} {
		err := w.Write(ctx, c.as, func(_ context.Context, tx core.Tx) error { _, err := tx.Exec(c.sql); return err })
		if err == nil {
			t.Errorf("it could write %s", what)
		}
	}
	// Reading for another changes nothing, without an error to learn from.
	err := w.Write(ctx, w.eva, func(_ context.Context, tx core.Tx) error {
		res, err := tx.Exec(`UPDATE receipts SET read_at=5`)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 0 {
			t.Errorf("eva marked %d of bea's messages as read", n)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGroupEventsCountFromTheDayYouJoined(t *testing.T) {
	w := newWorld(t)
	emit := func(kind string) {
		err := w.Write(ctx, w.ana, func(_ context.Context, tx core.Tx) error {
			_, err := tx.Emit(core.Event{TS: 1, AgentID: "ana", Kind: kind, Space: "asm:1"})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	emit("antes")
	late := w.Post(t, "una", "asm:1", "luz")
	emit("despues")
	if got := w.column(t, late, `SELECT kind FROM events`); got != "despues" {
		t.Fatalf("who joins late sees %q", got)
	}
	if got := w.column(t, w.far, `SELECT kind FROM events`); got != "" {
		t.Fatalf("another space sees %q", got)
	}
}

func TestAConnectionCarriesNothingToTheNextCaller(t *testing.T) {
	d := pgtest.New(t, nil)
	one, err := postgres.Open(postgres.Config{App: d.AppDSN, Admin: d.AdminDSN, MaxConns: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	d.Org(t, "una")
	d.Org(t, "otra")
	ana := d.Post(t, "una", "asm:1", "ana")
	see := func(s core.Scope) (org string) {
		if err := one.Read(ctx, s, func(_ context.Context, tx core.Tx) error {
			return tx.QueryRow(`SELECT coalesce(string_agg(org_id||':'||id, ','),'') FROM posts`).Scan(&org)
		}); err != nil {
			t.Fatal(err)
		}
		return org
	}
	if got := see(ana); got != "una:ana" {
		t.Fatalf("got %q", got)
	}
	other := ana
	other.Org = "otra"
	if got := see(other); got != "" {
		t.Fatalf("the same connection still shows %q", got)
	}
	// A transaction that failed leaves nothing either.
	_ = one.Write(ctx, ana, func(context.Context, core.Tx) error { return errors.New("cut") })
	if got := see(other); got != "" {
		t.Fatalf("after a failure it shows %q", got)
	}
}

func TestSuspendedOrUnknownOrganizationsAreCut(t *testing.T) {
	w := newWorld(t)
	nothing := func(context.Context, core.Tx) error { return nil }
	for org, want := range map[string]error{"nadie": core.ErrNoOrg, "": core.ErrNoOrg} {
		s := w.ana
		s.Org = org
		if err := w.Read(ctx, s, nothing); !errors.Is(err, want) {
			t.Errorf("%q: got %v", org, err)
		}
	}
	err := w.Admin().Write(ctx, core.Scope{Org: "una"}, func(_ context.Context, tx core.Tx) error {
		_, err := tx.Exec(`UPDATE orgs SET state='suspended'`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Read(ctx, w.ana, nothing); !errors.Is(err, core.ErrSuspended) {
		t.Errorf("reading: %v", err)
	}
	if err := w.Write(ctx, w.ana, nothing); !errors.Is(err, core.ErrSuspended) {
		t.Errorf("writing: %v", err)
	}
	if err := w.Write(ctx, w.other, nothing); err != nil {
		t.Errorf("the other organization: %v", err)
	}
}

// One writer per organization: the second starts when the first has
// finished. Stopped on purpose halfway, so it fails always and not sometimes.
func TestTwoWritesOfOneOrganizationDontOverlap(t *testing.T) {
	w := newWorld(t)
	inside, finish := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var order []string
	note := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := w.Write(ctx, w.ana, func(context.Context, core.Tx) error { close(inside); <-finish; note("first"); return nil }); err != nil {
			t.Error(err)
		}
	}()
	<-inside
	go func() {
		defer wg.Done()
		// On a machine with no time to spare the first one may outlast the wait
		// for the lock. What is checked here is the order.
		err := core.ErrBusy
		for tries := 0; errors.Is(err, core.ErrBusy) && tries < 10; tries++ {
			err = w.Write(ctx, w.bea, func(context.Context, core.Tx) error { note("second"); return nil })
		}
		if err != nil {
			t.Error(err)
		}
	}()
	// Another organization doesn't wait, nor does a read of this one.
	if err := w.Write(ctx, w.other, func(context.Context, core.Tx) error { return nil }); err != nil {
		t.Error(err)
	}
	if err := w.Read(ctx, w.eva, func(context.Context, core.Tx) error { return nil }); err != nil {
		t.Error(err)
	}
	time.Sleep(300 * time.Millisecond) // time for a second writer to slip in
	close(finish)
	wg.Wait()
	if got := strings.Join(order, ","); got != "first,second" {
		t.Fatalf("got %s", got)
	}
}

func TestATransactionInsideAnotherFailsAtOnce(t *testing.T) {
	w := newWorld(t)
	err := w.Write(ctx, w.ana, func(inner context.Context, _ core.Tx) error {
		return w.Write(inner, w.ana, func(context.Context, core.Tx) error { return nil })
	})
	if !errors.Is(err, core.ErrNested) {
		t.Fatalf("got %v", err)
	}
}

func TestAnIgnoredErrorDoesntCommit(t *testing.T) {
	w := newWorld(t)
	err := w.Write(ctx, w.ana, func(_ context.Context, tx core.Tx) error {
		_, _ = tx.Exec(`INSERT INTO messages(id) VALUES(1)`)
		return nil
	})
	if err == nil {
		t.Fatal("it said it was written")
	}
}

func TestVerifyAcceptsWhatMigrateLeaves(t *testing.T) {
	d := pgtest.New(t, nil)
	for i := 0; i < 2; i++ { // migrating again changes nothing
		if err := d.Verify(ctx); err != nil {
			t.Fatal(err)
		}
		if err := d.Canary(ctx); err != nil {
			t.Fatal(err)
		}
		if err := postgres.Migrate(ctx, d.OwnerDSN); err != nil {
			t.Fatal(err)
		}
	}
}

func TestVerifyRefusesADatabaseSomeoneOpened(t *testing.T) {
	for name, q := range map[string]string{
		"table without FORCE":           `ALTER TABLE bus.messages NO FORCE ROW LEVEL SECURITY`,
		"table without row security":    `ALTER TABLE bus.receipts DISABLE ROW LEVEL SECURITY`,
		"an extra policy":               `CREATE POLICY soporte ON bus.messages USING (true)`,
		"a policy reworded":             `ALTER POLICY org ON bus.events USING (true)`,
		"a policy missing":              `DROP POLICY mine ON bus.messages`,
		"an extra table":                `CREATE TABLE bus.copia(org_id text)`,
		"a view":                        `CREATE VIEW bus.todo AS SELECT * FROM bus.messages`,
		"a function with owner rights":  `CREATE FUNCTION bus.atajo() RETURNS bigint LANGUAGE sql SECURITY DEFINER AS 'SELECT count(*) FROM bus.messages'`,
		"a function reworded":           `CREATE OR REPLACE FUNCTION bus.org() RETURNS text LANGUAGE sql STABLE AS $$ SELECT 'una'::text $$`,
		"one grant too many":            `GRANT DELETE ON bus.messages TO ainterlinked_app`,
		"a column grant too many":       `GRANT UPDATE (person) ON bus.messages TO ainterlinked_app`,
		"the everyday role owns tables": `ALTER TABLE bus.usage OWNER TO ainterlinked_app`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := pgtest.New(t, nil)
			d.AsSuper(t, q)
			if err := d.Verify(ctx); err == nil {
				t.Fatal("the service would start")
			} else {
				t.Log(err)
			}
		})
	}
}

// Migrating again must not take what it finds for good.
func TestMigrateUndoesOrRefusesWhatSomeoneAdded(t *testing.T) {
	for name, c := range map[string]struct {
		sql     string
		refuses bool
	}{
		"a grant to a role of the host":     {`GRANT SELECT ON bus.messages TO pg_monitor`, false},
		"a column grant to everyone":        {`GRANT SELECT (body) ON bus.messages TO PUBLIC`, false},
		"a function reworded":               {`CREATE OR REPLACE FUNCTION bus.org() RETURNS text LANGUAGE sql STABLE AS $$ SELECT 'una'::text $$`, false},
		"an open policy":                    {`CREATE POLICY soporte ON bus.messages USING (true)`, false},
		"a table of someone's":              {`CREATE TABLE bus.copia(org_id text)`, true},
		"a trigger":                         {`CREATE TRIGGER t BEFORE UPDATE ON bus.messages FOR EACH ROW EXECUTE FUNCTION suppress_redundant_updates_trigger()`, true},
		"a function that runs as its owner": {`CREATE FUNCTION bus.atajo() RETURNS bigint LANGUAGE sql SECURITY DEFINER AS 'SELECT count(*) FROM bus.messages'`, true},
		"a table handed to another role":    {`ALTER TABLE bus.usage OWNER TO ainterlinked_app`, true},
		"a view":                            {`CREATE VIEW bus.todo AS SELECT * FROM bus.messages`, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := pgtest.New(t, nil)
			d.AsSuper(t, c.sql)
			err := postgres.Migrate(ctx, d.OwnerDSN)
			if c.refuses {
				if err == nil {
					t.Fatal("the migration took it for its own")
				}
				t.Log(err)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := d.Verify(ctx); err != nil {
				t.Fatal(err)
			}
			d.AsSuper(t, `DO $$ BEGIN
				IF has_table_privilege('pg_monitor','bus.messages','SELECT') OR has_any_column_privilege('pg_monitor','bus.messages','SELECT') THEN RAISE 'still granted'; END IF;
				IF EXISTS (SELECT 1 FROM pg_policies WHERE policyname='soporte') THEN RAISE 'still open'; END IF;
			END $$`)
			if err := d.Canary(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A role that can become another has rights nobody here looks at.
func TestVerifyRefusesARoleThatCanBecomeAnother(t *testing.T) {
	d := pgtest.New(t, nil)
	d.AsSuper(t, `CREATE ROLE il_prueba_miembro LOGIN NOINHERIT IN ROLE pg_read_all_data`)
	defer d.AsSuper(t, `DROP OWNED BY il_prueba_miembro`, `DROP ROLE il_prueba_miembro`)
	d.AsSuper(t, `GRANT USAGE ON SCHEMA bus TO il_prueba_miembro`)
	u, _ := url.Parse(d.AppDSN)
	u.User = url.User("il_prueba_miembro")
	if err := postgres.VerifyRole(ctx, u.String(), "il_prueba_miembro"); err == nil {
		t.Fatal("it would serve with a role that can read everything")
	} else {
		t.Log(err)
	}
}

func TestVerifyRefusesAnotherRole(t *testing.T) {
	d := pgtest.New(t, nil)
	for who, c := range map[string]postgres.Config{
		"an administrator of the server": {App: d.SuperDSN, Admin: d.AdminDSN},
		"the owner":                      {App: d.OwnerDSN, Admin: d.AdminDSN},
		"administration as everyday":     {App: d.AdminDSN, Admin: d.AdminDSN},
	} {
		db, err := postgres.Open(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Verify(ctx); err == nil {
			t.Errorf("it would serve as %s", who)
		}
		db.Close()
	}
}

func TestTheCanaryTellsALeakFromAQuestionItCouldntAsk(t *testing.T) {
	for name, c := range map[string]struct {
		sql  []string
		leak bool
	}{
		"open to other organizations": {[]string{`ALTER POLICY org ON bus.messages USING (true)`, `DROP POLICY mine ON bus.messages`, `DROP POLICY space ON bus.messages`}, true},
		"open to other spaces":        {[]string{`DROP POLICY space ON bus.posts`}, true},
		"open to other mailboxes":     {[]string{`DROP POLICY mine ON bus.receipts`}, true},
		"writing is open":             {[]string{`ALTER POLICY org ON bus.usage WITH CHECK (true)`}, true},
		"administration is open":      {[]string{`ALTER POLICY org ON bus.audit USING (true)`, `SELECT set_config('il.org','una',false)`}, true},
		"its row is gone":             {[]string{`DELETE FROM bus.events WHERE org_id='@canario'`}, false},
		"a right is missing":          {[]string{`REVOKE SELECT ON bus.usage FROM ainterlinked_app`}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := pgtest.New(t, nil)
			d.AsSuper(t, c.sql...)
			err := d.Canary(ctx)
			var leak postgres.ErrLeak
			if err == nil || errors.As(err, &leak) != c.leak {
				t.Fatalf("leak=%v, got %v", c.leak, err)
			}
			t.Log(err)
		})
	}
}

// Background work needs the list of organizations, which FORCE hides even
// from the owner.
func TestBackgroundWorkSeesEveryOrganizationAndOnlyTheirNames(t *testing.T) {
	w := newWorld(t)
	w.send(t, w.ana, "x", "bea")
	due, err := w.Due(ctx, time.Now())
	if err != nil || len(due) != 2 {
		t.Fatalf("got %v (%v), want both organizations", due, err)
	}
	seqs, err := w.Sequences(ctx)
	if err != nil || len(seqs) != 2 || seqs["una"] != 1 || seqs["otra"] != 0 {
		t.Fatalf("got %v (%v)", seqs, err)
	}
	app, err := sql.Open("pgx", w.AppDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if _, err := app.Exec(`SELECT * FROM bus.due(0)`); err == nil {
		t.Fatal("the everyday role can list organizations")
	}
}
