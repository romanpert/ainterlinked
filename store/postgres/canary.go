package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/romanpert/ainterlinked/internal/core"
)

// The canary is an organization with one row in every table. Asking for it
// as somebody else must find nothing; asking as itself must find the row, or
// the question proves nothing.

// CanaryOrg can't be a customer's: the service refuses names with "@".
const CanaryOrg = "@canario"

const (
	canaryPost  = "canario"
	canarySpace = "canario"
)

func canaryScope() core.Scope {
	return core.Scope{Org: CanaryOrg, Me: canaryPost, Posts: []string{canaryPost}, Spaces: []string{canarySpace}, Run: "canario", Person: "canario"}
}

// plantCanary puts the rows in place, as the owner. Background work skips
// this organization.
func plantCanary(ctx context.Context, tx *sql.Tx) error {
	for _, q := range []string{
		`SELECT set_config('il.org','` + CanaryOrg + `',true), set_config('il.me','canario',true), set_config('il.run','canario',true), set_config('il.person','canario',true)`,
		`INSERT INTO bus.orgs(org_id,created_at,next_due) VALUES('` + CanaryOrg + `',0,9223372036854775807)`,
		`INSERT INTO bus.posts(id,space,iss,kind,joined_event,joined_at) VALUES('canario','canario','canario','agente',0,0)`,
		`INSERT INTO bus.presence(post,space,started_at,last_seen,online) VALUES('canario','canario',0,0,0)`,
		`INSERT INTO bus.messages(id,thread_id,sender_id,sender_name,target,body,created_at,space) VALUES(1,1,'canario','canario','canario','canario',0,'canario')`,
		`INSERT INTO bus.receipts(message_id,agent_id,space) VALUES(1,'canario','canario')`,
		`INSERT INTO bus.subscriptions(agent_id,topic,space) VALUES('canario','canario','canario')`,
		`INSERT INTO bus.prefs(agent_id) VALUES('canario')`,
		`INSERT INTO bus.handovers(id,agent_id,session_id,name,source,created_at,space) VALUES(1,'canario','canario','canario','agent',0,'canario')`,
		`INSERT INTO bus.events(id,ts,agent_id,kind,space,to_id) VALUES(1,0,'canario','canario','canario','canario')`,
		`INSERT INTO bus.retries(post,method,key,hash,ref,created_at) VALUES('canario','canario','canario','canario',1,0)`,
		`INSERT INTO bus.usage(bytes) VALUES(0)`,
		`INSERT INTO bus.audit(ts,iss,kind,person,method) VALUES(0,'canario','agente','canario','canario')`,
		`INSERT INTO bus.revocations(kind,value,before) VALUES('run','canario',0)`,
		`INSERT INTO bus.erased(person,at) VALUES('canario',0)`,
		`INSERT INTO bus.spent(jti,exp) VALUES('canario',9223372036854775807)`,
		`INSERT INTO bus.tombstones(at) VALUES(0)`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
		if q[0] == 'S' { // the settings are in place: already planted?
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM bus.orgs WHERE org_id=$1`, CanaryOrg).Scan(&n); err != nil || n > 0 {
				return err
			}
		}
	}
	return nil
}

// ErrLeak means a row was seen by someone who mustn't. The service stops.
type ErrLeak struct{ What string }

func (e ErrLeak) Error() string { return "row security is not holding: " + e.What }

// seenBy says, for each table, whether the canary's row may be seen from its
// own organization by another space, and by another post of the same space.
// Presence, topics and settings are how a space finds its people; the rest
// of "true" are rows of the organization that carry no one's text.
var seenBy = map[string]struct{ otherSpace, otherPost bool }{
	"orgs":          {true, true},
	"posts":         {false, true},
	"presence":      {false, true},
	"messages":      {false, false},
	"receipts":      {false, false},
	"subscriptions": {false, true},
	"prefs":         {false, true},
	"handovers":     {false, false},
	"events":        {false, false},
	"retries":       {true, false},
	"usage":         {true, true},
	"revocations":   {true, true},
	"erased":        {true, true},
}

// Canary asks for the canary's rows as itself and as everyone who mustn't
// see them, on connections of its own. ErrLeak means row security is gone;
// any other error means the question couldn't be asked.
func (d *DB) Canary(ctx context.Context) error {
	own := canaryScope()
	other, nobody, otherSpace, otherPost, noSpace := own, own, own, own, own
	other.Org, nobody.Org, otherSpace.Spaces, noSpace.Spaces = "@otra", "", []string{"otro"}, nil
	otherPost.Me, otherPost.Posts = "otro", []string{"otro"}

	for _, ask := range []struct {
		who   string
		scope core.Scope
		want  func(table string) int
	}{
		{"the canary", own, func(string) int { return 1 }},
		{"another organization", other, func(string) int { return 0 }},
		{"no organization", nobody, func(string) int { return 0 }},
		{"another space", otherSpace, func(t string) int { return one(seenBy[t].otherSpace) }},
		{"no space", noSpace, func(t string) int { return one(seenBy[t].otherSpace) }},
		{"another post", otherPost, func(t string) int { return one(seenBy[t].otherPost) }},
	} {
		err := probe(ctx, d.watch, ask.scope, func(tx *sql.Tx) error {
			for t := range seenBy {
				var n int
				// Asked for by name, as a statement that forgot its filter would not.
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM bus.`+t).Scan(&n); err != nil {
					return fmt.Errorf("%s as %s: %w", t, ask.who, err)
				}
				if want := ask.want(t); n > want {
					return ErrLeak{fmt.Sprintf("%s sees %d rows of %s, want %d", ask.who, n, t, want)}
				} else if n < want {
					return fmt.Errorf("the canary proves nothing: %s sees %d rows of %s, want %d", ask.who, n, t, want)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	// The tables the everyday role can't read, asked as administration.
	for org, want := range map[string]int{CanaryOrg: 1, "@otra": 0} {
		err := probe(ctx, d.watchAdmin, core.Scope{Org: org}, func(tx *sql.Tx) error {
			for _, t := range []string{"audit", "spent", "tombstones"} {
				var n int
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM bus.`+t).Scan(&n); err != nil {
					return err
				}
				if n > want {
					return ErrLeak{fmt.Sprintf("administration of %s sees %d rows of %s, want %d", org, n, t, want)}
				} else if n < want {
					return fmt.Errorf("the canary proves nothing: %d rows of %s", n, t)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	// And writing into another organization must fail, because of row security
	// and not of something else (that organization doesn't exist either).
	return probe(ctx, d.watch, own, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO bus.usage(org_id,person) VALUES('@otra','canario')`)
		var pg *pgconn.PgError
		switch {
		case errors.As(err, &pg) && pg.Code == "42501":
			return nil
		case err == nil || pg != nil && pg.Code == "23503":
			return ErrLeak{"the canary could write into another organization"}
		}
		return err
	})
}

func one(b bool) int {
	if b {
		return 1
	}
	return 0
}

// probe runs fn as scope without looking at the organization's state, and
// undoes whatever it did.
func probe(ctx context.Context, db *sql.DB, s core.Scope, fn func(*sql.Tx) error) error {
	empty := s.Org == ""
	if empty {
		s.Org = "-"
	}
	tx, err := begin(ctx, db, s, opts{})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if empty {
		if _, err := tx.ExecContext(ctx, `SELECT set_config('il.org','',true)`); err != nil {
			return err
		}
	}
	return fn(tx)
}
