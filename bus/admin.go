package bus

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/romanpert/ainterlinked/internal/core"
)

// Administration: an organization at a time, with a pass signed by another
// key, for one operation and one body, good for a minute and once. An
// everyday pass, stolen, can erase nothing.

// The operations. Each is its own permission.
const (
	OpCreate   = "org.alta"
	OpLimits   = "org.topes"
	OpSuspend  = "org.suspender"
	OpResume   = "org.reactivar"
	OpExport   = "org.exportar"
	OpErase    = "org.borrar"
	OpKeep     = "org.anular_borrado"
	OpForget   = "persona.borrar"
	OpReadmit  = "persona.readmitir"
	OpEject    = "espacio.sacar"
	OpRevoke   = "revocar"
	eraseAfter = 24 * time.Hour
)

var adminOps = map[string]func(ctx context.Context, c *adminCall) (any, error){
	OpCreate: createOrg, OpLimits: setLimits, OpSuspend: suspend, OpResume: resume, OpExport: nil,
	OpErase: eraseOrg, OpKeep: keepOrg, OpForget: forget, OpReadmit: readmit, OpEject: eject, OpRevoke: revoke,
}

func isAdminMethod(m string) bool { _, ok := adminOps[m]; return ok }

// AdminMethods are the names of the administration operations, sorted.
func AdminMethods() []string {
	out := make([]string, 0, len(adminOps))
	for n := range adminOps {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// adminCall is one operation, with its pass checked.
type adminCall struct {
	b    *Bus
	a    Actor
	op   string
	body []byte
}

func (c *adminCall) now() time.Time { return c.b.now() }

// spend opens the operation's transaction: its pass is used up in it, so it
// can't be used again unless nothing was done.
func (c *adminCall) spend(ctx context.Context, fn func(tx core.Tx) error) error {
	err := c.b.db.Admin().Write(ctx, core.Scope{Org: c.a.Org, Person: c.a.Person}, func(_ context.Context, tx core.Tx) error {
		var used int
		if err := tx.QueryRow(`SELECT count(*) FROM spent WHERE jti=?`, c.a.ID).Scan(&used); err != nil {
			return err
		}
		if used > 0 {
			return refuse(CodeRevoked)
		}
		if err := c.a.stillGood(tx); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO spent(jti,exp) VALUES(?,?)`, c.a.ID, c.a.Expires.UnixMilli()); err != nil {
			return err
		}
		return fn(tx)
	})
	if err != nil {
		return translate(err)
	}
	return nil
}

// log writes the operation in the service's own record, which no erasure
// touches, and in the organization's.
func (c *adminCall) log(tx core.Tx, detail any) error {
	if err := adminLog(tx, c.now(), c.op, c.a, detail); err != nil {
		return err
	}
	return audit(tx, c.now().UnixMilli(), c.a, c.op, "", 0, "")
}

func adminLog(tx core.Tx, now time.Time, op string, a Actor, detail any) error {
	_, err := tx.Exec(`INSERT INTO admin_log(ts,op,org,by_iss,by_person,detail) VALUES(?,?,?,?,?,?)`, now.UnixMilli(), op, a.Org, a.Issuer, a.Person, string(raw(detail)))
	return err
}

func (b *Bus) adminCall(a Actor, r Request) (*adminCall, error) {
	if !a.Admin || !a.may(r.Method) {
		return nil, refuse(CodeForbidden)
	}
	sum := sha256.Sum256(r.Body)
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(a.Digest)) != 1 {
		return nil, badPass("signed for another body")
	}
	return &adminCall{b: b, a: a, op: r.Method, body: r.Body}, nil
}

func (b *Bus) callAdmin(ctx context.Context, a Actor, r Request) (any, error) {
	c, err := b.adminCall(a, r)
	var out any
	if err == nil && r.Method == OpExport { // its answer is a stream: Export
		err = refuse(CodeNoMethod)
	}
	if err == nil {
		out, err = adminOps[r.Method](ctx, c)
	}
	b.adminDenied(ctx, a, r.Method, err)
	return out, err
}

// adminDenied records an operation that wasn't done, also in the service's
// log: who tries to erase an organization is worth knowing.
func (b *Bus) adminDenied(ctx context.Context, a Actor, op string, err error) {
	if err == nil {
		return
	}
	b.log.Warn("administration refused", "operacion", op, "org", a.Org, "por", a.Person, "error", err)
	b.denied(ctx, a, op, "", err)
}

// state of an organization ("" = there is none).
func stateOf(tx core.Querier) (string, error) {
	var s string
	err := tx.QueryRow(`SELECT state FROM orgs`).Scan(&s)
	if errors.Is(err, errNoRows) {
		return "", nil
	}
	return s, err
}

func requireOrg(tx core.Querier, in ...string) error {
	s, err := stateOf(tx)
	if err != nil {
		return err
	}
	if s == "" || len(in) > 0 && !slices.Contains(in, s) {
		return refuse(CodeNotFound)
	}
	return nil
}

type limitsIn struct {
	Limits json.RawMessage `json:"topes"`
}

func (p limitsIn) parse() (Limits, error) {
	if len(p.Limits) == 0 {
		return DefaultLimits(), nil
	}
	l, err := parseLimits(p.Limits)
	if err != nil {
		return l, badField("topes", err)
	}
	return l, nil
}

// createOrg registers an organization. None comes into being by being
// written to, and one that was erased doesn't come back.
func createOrg(ctx context.Context, c *adminCall) (any, error) {
	var p limitsIn
	if err := decode(c.body, &p); err != nil {
		return nil, err
	}
	l, err := p.parse()
	if err != nil {
		return nil, err
	}
	return map[string]any{"topes": l}, c.spend(ctx, func(tx core.Tx) error {
		var gone int
		if err := tx.QueryRow(`SELECT (SELECT count(*) FROM orgs)+(SELECT count(*) FROM tombstones)`).Scan(&gone); err != nil {
			return err
		}
		if gone > 0 {
			return refuse(CodeExists)
		}
		if _, err := tx.Exec(`INSERT INTO orgs(org_id,limits,created_at,next_due) VALUES(bus.org(),?::jsonb,?,?)`,
			string(limitsJSON(l)), c.now().UnixMilli(), c.now().Add(24*time.Hour).UnixMilli()); err != nil {
			return err
		}
		if err := c.log(tx, l); err != nil {
			return err
		}
		return c.b.ledger.OrgState(c.a.Org, "active", 0)
	})
}

func setLimits(ctx context.Context, c *adminCall) (any, error) {
	var p limitsIn
	if err := decode(c.body, &p); err != nil {
		return nil, err
	}
	l, err := p.parse()
	if err != nil {
		return nil, err
	}
	err = c.spend(ctx, func(tx core.Tx) error {
		if err := requireOrg(tx); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE orgs SET limits=?::jsonb`, string(limitsJSON(l))); err != nil {
			return err
		}
		return c.log(tx, l)
	})
	if err == nil {
		c.b.limits.set(c.a.Org, l)
	}
	return map[string]any{"topes": l}, err
}

func (c *adminCall) move(ctx context.Context, to string, deleteAt int64, from ...string) error {
	if err := decode(c.body, &struct{}{}); err != nil {
		return err
	}
	err := c.spend(ctx, func(tx core.Tx) error {
		if err := requireOrg(tx, from...); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE orgs SET state=?, delete_at=?, next_due=least(next_due, CASE WHEN ?::bigint>0 THEN ?::bigint ELSE next_due END)`, to, deleteAt, deleteAt, deleteAt); err != nil {
			return err
		}
		if err := c.log(tx, nil); err != nil {
			return err
		}
		return c.b.ledger.OrgState(c.a.Org, to, deleteAt)
	})
	c.b.Wake(c.a.Org) // whoever is listening finds out now
	return err
}

func suspend(ctx context.Context, c *adminCall) (any, error) {
	return map[string]any{"estado": "suspended"}, c.move(ctx, "suspended", 0, "active", "suspended")
}

func resume(ctx context.Context, c *adminCall) (any, error) {
	return map[string]any{"estado": "active"}, c.move(ctx, "active", 0, "active", "suspended")
}

// Receipt says what an erasure removed. Copies keep it until they expire.
type Receipt struct {
	ErasedAt     int64            `json:"borrada"`
	Rows         map[string]int64 `json:"filas"`
	Left         int64            `json:"quedan"`
	CopiesExpire int64            `json:"en_copias_hasta,omitempty"`
}

// eraseOrg cuts an organization at once and erases it a day later
// (background.go). Asked again afterwards, it gives the receipt.
func eraseOrg(ctx context.Context, c *adminCall) (any, error) {
	if err := decode(c.body, &struct{}{}); err != nil {
		return nil, err
	}
	var out any
	err := c.spend(ctx, func(tx core.Tx) error {
		state, err := stateOf(tx)
		if err != nil {
			return err
		}
		if state == "" {
			var detail string
			err := tx.QueryRow(`SELECT detail FROM admin_log WHERE org=bus.org() AND op='org.borrada' ORDER BY id DESC LIMIT 1`).Scan(&detail)
			if errors.Is(err, errNoRows) {
				return refuse(CodeNotFound)
			}
			out = map[string]any{"recibo": json.RawMessage(detail)}
			return err
		}
		at := c.now().Add(eraseAfter).UnixMilli()
		if state == "deleting" { // already asked for: the day doesn't start again
			if err := tx.QueryRow(`SELECT delete_at FROM orgs`).Scan(&at); err != nil {
				return err
			}
		}
		out = map[string]any{"se_borra": at}
		if _, err := tx.Exec(`UPDATE orgs SET state='deleting', delete_at=?, next_due=least(next_due,?)`, at, at); err != nil {
			return err
		}
		if err := c.log(tx, nil); err != nil {
			return err
		}
		return c.b.ledger.OrgState(c.a.Org, "deleting", at)
	})
	c.b.Wake(c.a.Org)
	return out, err
}

// keepOrg calls an erasure off. The organization is left suspended: it may
// have been so before, and letting it work again is another permission.
func keepOrg(ctx context.Context, c *adminCall) (any, error) {
	if err := decode(c.body, &struct{}{}); err != nil {
		return nil, err
	}
	err := c.spend(ctx, func(tx core.Tx) error {
		// Once the day is over it may be half erased: there is nothing to keep.
		res, err := tx.Exec(`UPDATE orgs SET state='suspended', delete_at=0 WHERE state='deleting' AND delete_at>?`, c.now().UnixMilli())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, refuse(CodeNotFound))
		}
		if err := c.log(tx, nil); err != nil {
			return err
		}
		return c.b.ledger.OrgState(c.a.Org, "suspended", 0)
	})
	return map[string]any{"estado": "suspended"}, err
}

type revokeIn struct {
	Kind  string `json:"tipo"`
	Value string `json:"valor"`
}

// revoke refuses from now on whatever was signed before now for a person, an
// execution or a session.
func revoke(ctx context.Context, c *adminCall) (any, error) {
	var p revokeIn
	if err := decode(c.body, &p); err != nil {
		return nil, err
	}
	if !slices.Contains([]string{"persona", "run", "sesion"}, p.Kind) || p.Value == "" || len(p.Value) > 500 {
		return nil, badField("tipo", nil)
	}
	if p.Kind == "sesion" {
		p.Value = SessionHash(c.a.Org, p.Value)
	}
	err := c.spend(ctx, func(tx core.Tx) error {
		if err := requireOrg(tx); err != nil {
			return err
		}
		if err := putRevocation(tx, p.Kind, p.Value, c.now()); err != nil {
			return err
		}
		return c.log(tx, map[string]string{"tipo": p.Kind})
	})
	c.b.Wake(c.a.Org) // open streams look again and are cut
	return map[string]any{}, err
}

func putRevocation(tx core.Tx, kind, value string, now time.Time) error {
	if _, err := tx.Exec(`DELETE FROM revocations WHERE kind=? AND value=?`, kind, value); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO revocations(kind,value,before) VALUES(?,?,?)`, kind, value, now.UnixMilli())
	return err
}

type personIn struct {
	Person string `json:"persona"`
}

func (c *adminCall) person() (string, error) {
	var p personIn
	if err := decode(c.body, &p); err != nil {
		return "", err
	}
	if !validRef.MatchString(p.Person) {
		return "", badField("persona", nil)
	}
	return p.Person, nil
}

// forgetWait is how long whoever asked waits for an erasure. What is left
// is finished by background work.
const forgetWait = 20 * time.Second

// forget erases a person: what they and their agents wrote, what they were
// sent, and where they are named as an address. What others wrote about
// them in a body is those others' text and stays.
func forget(ctx context.Context, c *adminCall) (any, error) {
	person, err := c.person()
	if err != nil {
		return nil, err
	}
	// Out first, and kept even if erasing fails: an execution still running
	// must not write again. The line in the trail goes before erasing, or
	// whoever erases themselves would leave their name in it.
	err = c.spend(ctx, func(tx core.Tx) error {
		if err := requireOrg(tx); err != nil {
			return err
		}
		if err := shutOut(tx, person, c.now()); err != nil {
			return err
		}
		if err := c.log(tx, nil); err != nil {
			return err
		}
		return c.b.ledger.PersonErased(c.a.Org, person, c.now()) // before anything is gone
	})
	if err != nil {
		return nil, err
	}
	c.b.Wake(c.a.Org)
	ctx, cancel := context.WithTimeout(ctx, forgetWait)
	defer cancel()
	rows, err := c.b.eraseNoted(ctx, PastPerson{Org: c.a.Org, Person: person})
	if err != nil {
		c.b.log.Error("an erasure isn't finished", "org", c.a.Org, "error", err)
		if _, none := c.b.ledger.(noLedger); none {
			return nil, translate(err) // nobody would come back to it
		}
		return map[string]any{"pendiente": true}, nil
	}
	return map[string]any{"filas": rows}, nil
}

type ejectIn struct {
	Person string `json:"persona"`
	Space  string `json:"espacio"`
}

// eject takes a person and their agents out of a space. Their mailboxes
// there go, with what was waiting in them: if they are let in again it is as
// someone new, without what happened meanwhile. What they wrote stays.
func eject(ctx context.Context, c *adminCall) (any, error) {
	var p ejectIn
	if err := decode(c.body, &p); err != nil {
		return nil, err
	}
	if !validRef.MatchString(p.Person) {
		return nil, badField("persona", nil)
	}
	if !validRef.MatchString(p.Space) {
		return nil, badField("espacio", nil)
	}
	var n int64
	err := c.spend(ctx, func(tx core.Tx) error {
		if err := requireOrg(tx); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM events WHERE to_id<>'' AND to_id IN (SELECT id FROM posts WHERE person=? AND space=?)`, p.Person, p.Space); err != nil {
			return err
		}
		res, err := tx.Exec(`DELETE FROM posts WHERE person=? AND space=?`, p.Person, p.Space)
		if err != nil {
			return err
		}
		if n, err = res.RowsAffected(); err != nil {
			return err
		}
		// A pass already signed still names the space: it would walk back in.
		if err := putRevocation(tx, "persona", p.Person, c.now()); err != nil {
			return err
		}
		return c.log(tx, map[string]string{"espacio": p.Space})
	})
	c.b.Wake(c.a.Org)
	return map[string]any{"puestos": n}, err
}

func shutOut(tx core.Tx, person string, now time.Time) error {
	if err := putRevocation(tx, "persona", person, now); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM erased WHERE person=?`, person).Scan(&n); err != nil || n > 0 {
		return err
	}
	_, err := tx.Exec(`INSERT INTO erased(person,at) VALUES(?,?)`, person, now.UnixMilli())
	return err
}

// readmit lets an erased person in again. Nothing comes back.
func readmit(ctx context.Context, c *adminCall) (any, error) {
	person, err := c.person()
	if err != nil {
		return nil, err
	}
	err = c.spend(ctx, func(tx core.Tx) error {
		// What is still being erased would take with it what they write now.
		if _, pending := c.b.pending(c.a.Org, person); pending {
			return &Error{Code: CodeBusy, Retry: time.Minute, why: "still being erased"}
		}
		res, err := tx.Exec(`DELETE FROM erased WHERE person=?`, person)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, refuse(CodeNotFound))
		}
		if err := c.log(tx, nil); err != nil {
			return err
		}
		// Last, and before committing: were it still noted as out, a
		// restored copy would shut them out again.
		return c.b.ledger.PersonReadmitted(c.a.Org, person, c.now())
	})
	return map[string]any{}, err
}

// Export writes everything an organization has as JSON lines, private
// messages included: that is why it is a permission of its own.
func (b *Bus) Export(ctx context.Context, a Actor, r Request, w io.Writer) error {
	if err := a.check(); err != nil {
		return err
	}
	r.Method = OpExport
	err := b.export(ctx, a, r, w)
	b.adminDenied(ctx, a, r.Method, err)
	return err
}

func (b *Bus) export(ctx context.Context, a Actor, r Request, w io.Writer) error {
	c, err := b.adminCall(a, r)
	if err != nil {
		return err
	}
	if err := decode(r.Body, &struct{}{}); err != nil {
		return err
	}
	// One at a time: each holds for minutes one of the two connections that
	// background work has.
	if !b.exporting.TryLock() {
		return &Error{Code: CodeBusy, Retry: time.Minute, why: "another export is running"}
	}
	defer b.exporting.Unlock()
	if err := c.spend(ctx, func(tx core.Tx) error {
		if err := requireOrg(tx); err != nil {
			return err
		}
		return c.log(tx, nil)
	}); err != nil {
		return err
	}
	if err := b.db.Export(ctx, a.Org, w); err != nil {
		return internal(err)
	}
	return nil
}
