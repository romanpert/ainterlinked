package bus

import (
	"context"
	"errors"
	"time"

	"github.com/romanpert/ainterlinked/internal/core"
)

// Ledger keeps what must outlive a restored copy of the database, outside
// it (server.State): what was erased, and what was decided about each
// organization. It is written before the database is.
type Ledger interface {
	// OrgState is what an organization was last told to be.
	OrgState(org, state string, deleteAt int64) error
	OrgErased(org string, at time.Time) error
	OrgDone(org string) error
	PersonErased(org, person string, at time.Time) error
	PersonDone(org, person string) error
	PersonReadmitted(org, person string, at time.Time) error
	// Pending are the erasures noted and not known to be done.
	Pending() Past
}

// Past is what a ledger remembers.
type Past struct {
	Orgs   []string
	People []PastPerson
	States map[string]PastState
}

// PastPerson was erased At, and let in again at Back (0 = not yet).
type PastPerson struct {
	Org, Person string
	At, Back    int64
}

// PastState is what an organization was told to be.
type PastState struct {
	State    string
	DeleteAt int64
}

// noLedger remembers nothing.
type noLedger struct{}

func (noLedger) OrgState(string, string, int64) error             { return nil }
func (noLedger) OrgErased(string, time.Time) error                { return nil }
func (noLedger) OrgDone(string) error                             { return nil }
func (noLedger) PersonErased(string, string, time.Time) error     { return nil }
func (noLedger) PersonDone(string, string) error                  { return nil }
func (noLedger) PersonReadmitted(string, string, time.Time) error { return nil }
func (noLedger) Pending() Past                                    { return Past{} }

// finish ends the erasures that were cut halfway.
func (b *Bus) finish(ctx context.Context) {
	p := b.ledger.Pending()
	for _, org := range p.Orgs {
		b.attempt(org, func() error { return b.erase(ctx, org) })
	}
	for _, x := range p.People {
		b.attempt(x.Org, func() error { _, err := b.eraseNoted(ctx, x); return err })
	}
}

// pending finds the erasure of a person that isn't done.
func (b *Bus) pending(org, person string) (PastPerson, bool) {
	for _, x := range b.ledger.Pending().People {
		if x.Org == org && x.Person == person {
			return x, true
		}
	}
	return PastPerson{}, false
}

// eraseNoted does an erasure that is in the ledger, if nobody else has done
// it meanwhile: once done the person may have been let in again, and what
// they write then is theirs to keep. One at a time, so nobody is halfway
// through when another says it is done.
func (b *Bus) eraseNoted(ctx context.Context, x PastPerson) (map[string]int64, error) {
	select {
	case b.erasing <- struct{}{}:
		defer func() { <-b.erasing }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if _, none := b.ledger.(noLedger); !none {
		if _, pending := b.pending(x.Org, x.Person); !pending {
			return map[string]int64{}, nil
		}
	}
	return b.eraseAgain(ctx, x)
}

// eraseAgain shuts a person out and erases them.
func (b *Bus) eraseAgain(ctx context.Context, x PastPerson) (map[string]int64, error) {
	err := b.db.Background().Write(ctx, core.Scope{Org: x.Org}, func(_ context.Context, tx core.Tx) error {
		if s, err := stateOf(tx); err != nil || s == "" {
			return err
		}
		return shutOut(tx, x.Person, b.now())
	})
	if err != nil {
		return nil, err
	}
	return b.erasePerson(ctx, x.Org, x.Person)
}

// Restore takes a database that came out of a copy to where the ledger says
// things were: it erases again what was erased after the copy, and gives
// each organization the state it was last told to have. One the copy has
// waiting to be erased, without the ledger knowing, is stopped instead, and
// returned for someone to look at.
func (b *Bus) Restore(ctx context.Context, p Past) (stopped []string, err error) {
	for _, org := range p.Orgs {
		if err := b.erase(ctx, org); err != nil {
			return nil, wrapf("%s: %w", org, err)
		}
	}
	for _, x := range p.People {
		err := error(nil)
		if x.Back == 0 {
			_, err = b.eraseAgain(ctx, x)
		} else {
			err = b.eraseOld(ctx, x)
		}
		if err != nil {
			return nil, wrapf("%s: %w", x.Org, err)
		}
	}
	seqs, err := b.db.Sequences(ctx)
	if err != nil {
		return nil, err
	}
	for org := range seqs {
		err := b.db.Background().Write(ctx, core.Scope{Org: org}, func(_ context.Context, tx core.Tx) error {
			was, err := stateOf(tx)
			if err != nil {
				return err
			}
			want, known := p.States[org]
			if !known && was == "deleting" {
				want, known = PastState{State: "suspended"}, true
				stopped = append(stopped, org)
			}
			if !known {
				return nil
			}
			_, err = tx.Exec(`UPDATE orgs SET state=?, delete_at=?, next_due=0`, want.State, want.DeleteAt)
			return err
		})
		if err != nil {
			return nil, wrapf("%s: %w", org, err)
		}
	}
	return stopped, nil
}

// eraseOld is for someone erased and let in again: a copy from before the
// erasure brings back what was theirs then, and one from after it has only
// what is theirs now.
func (b *Bus) eraseOld(ctx context.Context, x PastPerson) error {
	var old int
	err := b.db.Background().Write(ctx, core.Scope{Org: x.Org}, func(_ context.Context, tx core.Tx) error {
		_, err := tx.Exec(`DELETE FROM erased WHERE person=?`, x.Person)
		// In any table: someone taken out of a space left what they wrote
		// and no mailbox.
		return errors.Join(err, tx.QueryRow(`SELECT (SELECT count(*) FROM posts WHERE person=? AND joined_at<=?) + (SELECT count(*) FROM messages WHERE person=? AND created_at<=?)
			+ (SELECT count(*) FROM handovers WHERE person=? AND created_at<=?) + (SELECT count(*) FROM events WHERE person=? AND ts<=?)
			+ (SELECT count(*) FROM retries WHERE person=? AND created_at<=?) + (SELECT count(*) FROM audit WHERE person=? AND ts<=?)`,
			x.Person, x.At, x.Person, x.At, x.Person, x.At, x.Person, x.At, x.Person, x.At, x.Person, x.At).Scan(&old))
	})
	if err != nil || old == 0 {
		return err
	}
	_, err = b.erasePerson(ctx, x.Org, x.Person)
	return err
}
