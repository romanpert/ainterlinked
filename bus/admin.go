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
	OpRevoke   = "revocar"
	eraseAfter = 24 * time.Hour
)

var adminOps = map[string]func(ctx context.Context, c *adminCall) (any, error){
	OpCreate: createOrg, OpLimits: setLimits, OpSuspend: suspend, OpResume: resume, OpExport: nil,
	OpErase: eraseOrg, OpKeep: keepOrg, OpForget: forget, OpReadmit: readmit, OpRevoke: revoke,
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

// Ledger keeps what must outlive a restored copy of the database, outside
// it (server.StateFile). It is written before anything is erased.
type Ledger interface {
	OrgErased(org string, at time.Time) error
	PersonErased(org, person string, at time.Time) error
	PersonReadmitted(org, person string) error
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
	if err != nil {
		return nil, err
	}
	if r.Method == OpExport { // its answer is a stream: Export
		return nil, refuse(CodeNoMethod)
	}
	out, err := adminOps[r.Method](ctx, c)
	if CodeOf(err) == CodeInternal && err != nil {
		b.log.Error("administration failed", "operacion", r.Method, "org", a.Org, "error", err)
	}
	return out, err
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
		return c.log(tx, l)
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
		return c.log(tx, nil)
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
		return c.log(tx, nil)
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
		return c.log(tx, nil)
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

// forget erases a person: what they and their agents wrote, what they were
// sent, and where they are named as an address. What others wrote about
// them in a body is those others' text and stays.
func forget(ctx context.Context, c *adminCall) (any, error) {
	person, err := c.person()
	if err != nil {
		return nil, err
	}
	// Out first, and kept even if erasing fails: an execution still running
	// must not write again.
	err = c.spend(ctx, func(tx core.Tx) error {
		if err := requireOrg(tx); err != nil {
			return err
		}
		if c.b.ledger != nil { // before anything is gone, and once the pass is known to be good
			if err := c.b.ledger.PersonErased(c.a.Org, person, c.now()); err != nil {
				return err
			}
		}
		return shutOut(tx, person, c.now())
	})
	if err != nil {
		return nil, err
	}
	c.b.Wake(c.a.Org)
	var rows map[string]int64
	err = c.b.db.Admin().Write(ctx, core.Scope{Org: c.a.Org, Person: c.a.Person}, func(_ context.Context, tx core.Tx) error {
		var err error
		if rows, err = erasePerson(tx, person); err != nil {
			return err
		}
		return c.log(tx, map[string]any{"filas": rows})
	})
	if err != nil {
		return nil, translate(err)
	}
	return map[string]any{"filas": rows}, nil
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
		res, err := tx.Exec(`DELETE FROM erased WHERE person=?`, person)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, refuse(CodeNotFound))
		}
		if err := c.log(tx, nil); err != nil || c.b.ledger == nil {
			return err
		}
		// Last, and before committing: were it still noted as erased, the
		// next start would erase what they write from now on.
		return c.b.ledger.PersonReadmitted(c.a.Org, person)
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
	c, err := b.adminCall(a, r)
	if err != nil {
		return err
	}
	if err := decode(r.Body, &struct{}{}); err != nil {
		return err
	}
	// One at a time: each holds a connection for minutes, and there are two
	// for administering and for watching row security.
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
		b.log.Error("an export was cut", "org", a.Org, "error", err)
		return internal(err)
	}
	return nil
}
