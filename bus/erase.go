package bus

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/romanpert/ainterlinked/internal/core"
)

// holds says what each column of an organization's tables has of a person.
// Erasing someone is right only while this is whole: a test fails when the
// database has a column that isn't here.
var holds = map[string]string{
	// The row is a person's and goes with them: the column says whose.
	"posts.person": "theirs", "presence.person": "theirs", "messages.person": "theirs", "handovers.person": "theirs",
	"events.person": "theirs", "retries.person": "theirs", "usage.person": "theirs",
	// The row is someone else's and names them: the name is replaced.
	"messages.target": "names", "audit.person": "names",
	// Why they can't come back. Kept on purpose.
	"erased.person": "tombstone", "erased.at": "tombstone", "revocations.value": "tombstone",
	// Goes with a row above, by foreign key or by the same condition.
	"posts.id": "row", "posts.space": "row", "posts.iss": "row", "posts.kind": "row", "posts.agent": "row", "posts.name": "row", "posts.joined_event": "row", "posts.joined_at": "row",
	"presence.run_id": "row", "presence.post": "row", "presence.space": "row", "presence.run": "row", "presence.sid_hash": "row", "presence.state": "row",
	"presence.activity": "row", "presence.online": "row", "presence.started_at": "row", "presence.last_seen": "row",
	"messages.id": "row", "messages.thread_id": "row", "messages.reply_to": "row", "messages.sender_id": "row", "messages.sender_name": "row", "messages.subject": "row",
	"messages.body": "row", "messages.urgent": "row", "messages.created_at": "row", "messages.space": "row", "messages.author": "row",
	"receipts.message_id": "row", "receipts.agent_id": "row", "receipts.sender_id": "row", "receipts.mode": "row", "receipts.direct": "row", "receipts.read_at": "row", "receipts.space": "row",
	"subscriptions.agent_id": "row", "subscriptions.topic": "row", "subscriptions.mode": "row", "subscriptions.space": "row",
	"prefs.agent_id": "row", "prefs.broadcasts": "row", "prefs.inject": "row", "prefs.max_messages": "row", "prefs.max_chars": "row", "prefs.inline_chars": "row",
	"handovers.id": "row", "handovers.agent_id": "row", "handovers.session_id": "row", "handovers.name": "row", "handovers.harness": "row", "handovers.source": "row",
	"handovers.gist": "row", "handovers.body": "row", "handovers.created_at": "row", "handovers.taken_by": "row", "handovers.space": "row", "handovers.shared": "row",
	"events.id": "row", "events.ts": "row", "events.agent_id": "row", "events.author": "row", "events.kind": "row", "events.space": "row", "events.to_id": "row", "events.ref": "row",
	"retries.post": "row", "retries.method": "row", "retries.key": "row", "retries.hash": "row", "retries.ref": "row", "retries.created_at": "row",
	"usage.bytes": "row",
	// The audit trail stays, without saying whose it was.
	"audit.run": "blanked", "audit.sid_hash": "blanked",
	"audit.id": "none", "audit.ts": "none", "audit.iss": "none", "audit.kind": "none", "audit.agent": "none", "audit.method": "none", "audit.space": "none", "audit.ref": "none", "audit.code": "none",
	// The organization's, about nobody.
	"orgs.state": "none", "orgs.limits": "none", "orgs.seq_messages": "none", "orgs.seq_events": "none", "orgs.seq_handovers": "none", "orgs.purged_events": "none",
	"orgs.next_due": "none", "orgs.delete_at": "none", "orgs.created_at": "none",
	"revocations.kind": "none", "revocations.before": "none", "spent.jti": "none", "spent.exp": "none", "tombstones.at": "none",
}

// erasePerson removes a person from an organization and says how much.
func erasePerson(tx core.Tx, person string) (map[string]int64, error) {
	ids, err := addresses(tx, person)
	if err != nil {
		return nil, err
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	alias := "borrada:" + hex.EncodeToString(b[:]) // says they are one person, not which
	rows := map[string]int64{}
	do := func(what, query string, args ...any) error {
		res, err := tx.Exec(query, args...)
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		n, err := res.RowsAffected()
		rows[what] += n
		return err
	}
	for _, q := range []struct {
		what, sql string
		args      []any
	}{
		{"receipts", `DELETE FROM receipts WHERE agent_id IN (SELECT id FROM posts WHERE person=?) OR sender_id IN (SELECT id FROM posts WHERE person=?)`, []any{person, person}},
		{"events", `DELETE FROM events WHERE person=? OR agent_id IN (SELECT id FROM posts WHERE person=?) OR to_id IN (SELECT id FROM posts WHERE person=?)`, []any{person, person, person}},
		{"messages", `DELETE FROM messages WHERE person=?`, []any{person}},
		{"handovers", `DELETE FROM handovers WHERE person=?`, []any{person}},
		{"subscriptions", `DELETE FROM subscriptions WHERE agent_id IN (SELECT id FROM posts WHERE person=?)`, []any{person}},
		{"prefs", `DELETE FROM prefs WHERE agent_id IN (SELECT id FROM posts WHERE person=?)`, []any{person}},
		{"presence", `DELETE FROM presence WHERE person=?`, []any{person}},
		{"posts", `DELETE FROM posts WHERE person=?`, []any{person}},
		{"retries", `DELETE FROM retries WHERE person=?`, []any{person}},
		{"usage", `DELETE FROM usage WHERE person=?`, []any{person}},
		{"audit", `UPDATE audit SET person=?, run='', sid_hash='' WHERE person=?`, []any{alias, person}},
	} {
		if err := do(q.what, q.sql, q.args...); err != nil {
			return nil, err
		}
	}
	// Where someone else wrote to them. Whole addresses only: "ana" is also
	// inside "mariana" and "agente:analista".
	list, err := targets(tx)
	if err != nil {
		return nil, err
	}
	for _, target := range list {
		if without := forgetAddress(target, ids); without != target {
			if err := do("addresses", `UPDATE messages SET target=? WHERE target=?`, without, target); err != nil {
				return nil, err
			}
		}
	}
	return rows, nil
}

// addresses are the names by which others wrote to a person: their own
// identifier, their mailboxes and their executions.
func addresses(tx core.Tx, person string) (map[string]bool, error) {
	list, err := column(tx, `SELECT id FROM posts WHERE person=? UNION SELECT run_id FROM presence WHERE person=?`, person, person)
	out := map[string]bool{person: true}
	for _, id := range list {
		out[id] = true
	}
	return out, err
}

func targets(tx core.Tx) ([]string, error) {
	return column(tx, `SELECT DISTINCT target FROM messages WHERE target<>'*'`)
}

func column(tx core.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// forgetAddress takes the erased names out of a message's address (see
// recipients for what one looks like).
func forgetAddress(target string, names map[string]bool) string {
	parts := strings.Split(target, ",")
	changed := false
	for i, part := range parts {
		kind, value, _ := strings.Cut(strings.TrimSpace(part), ":")
		if slug, person, other := strings.Cut(value, "@"); kind == "agente" && other && names[person] {
			parts[i], changed = kind+":"+slug+"@borrada", true
		} else if kind != "agente" && names[value] {
			parts[i], changed = kind+":borrada", true
		}
	}
	if !changed {
		return target
	}
	return strings.Join(parts, ",")
}

// orgTables are emptied in this order when an organization is erased: what
// points at something goes before it.
var orgTables = []string{"receipts", "events", "messages", "handovers", "subscriptions", "prefs", "presence", "posts", "retries", "usage",
	"revocations", "erased", "spent", "audit"}

const eraseBatch = 5000

// erase removes an organization for good, in batches, and checks that
// nothing is left. It can be cut and started again.
func (b *Bus) erase(ctx context.Context, org string) error {
	now := b.now()
	if b.ledger != nil {
		if err := b.ledger.OrgErased(org, now); err != nil {
			return err
		}
	}
	scope := core.Scope{Org: org}
	rows := map[string]int64{}
	for _, t := range orgTables {
		for {
			var n int64
			err := b.db.Admin().Write(ctx, scope, func(_ context.Context, tx core.Tx) error {
				res, err := tx.Exec(`DELETE FROM `+t+` WHERE ctid IN (SELECT ctid FROM `+t+` LIMIT ?)`, eraseBatch)
				if err != nil {
					return err
				}
				n, err = res.RowsAffected()
				return err
			})
			if err != nil {
				return wrapf("erasing %s: %w", t, err)
			}
			rows[t] += n
			if n < eraseBatch {
				break
			}
		}
	}
	return b.db.Admin().Write(ctx, scope, func(_ context.Context, tx core.Tx) error {
		left, err := count(tx, orgTables)
		if err != nil {
			return err
		}
		if left > 0 {
			return wrapf("%d rows left of an organization being erased", left)
		}
		r := Receipt{ErasedAt: now.UnixMilli(), Rows: rows}
		if b.copies > 0 {
			r.CopiesExpire = now.Add(b.copies).UnixMilli()
		}
		if _, err := tx.Exec(`DELETE FROM orgs`); err != nil {
			return err
		}
		if err := tombstone(tx, now); err != nil {
			return err
		}
		return adminLog(tx, now, "org.borrada", Actor{Org: org, Issuer: "ainterlinked", Person: "ainterlinked"}, r)
	})
}

func tombstone(tx core.Tx, now time.Time) error {
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM tombstones`).Scan(&n); err != nil || n > 0 {
		return err
	}
	_, err := tx.Exec(`INSERT INTO tombstones(at) VALUES(?)`, now.UnixMilli())
	return err
}

func count(tx core.Querier, tables []string) (n int64, err error) {
	parts := make([]string, len(tables))
	for i, t := range tables {
		parts[i] = `(SELECT count(*) FROM ` + t + `)`
	}
	err = tx.QueryRow(`SELECT ` + strings.Join(parts, "+")).Scan(&n)
	return n, err
}

// EraseAgain repeats on a restored copy what was erased after it was made.
// An organization or person that isn't there is already erased.
func (b *Bus) EraseAgain(ctx context.Context, orgs []string, people map[string][]string) error {
	for _, org := range orgs {
		if err := b.erase(ctx, org); err != nil {
			return wrapf("%s: %w", org, err)
		}
	}
	for org, list := range people {
		err := b.db.Admin().Write(ctx, core.Scope{Org: org}, func(_ context.Context, tx core.Tx) error {
			if s, err := stateOf(tx); err != nil || s == "" {
				return err
			}
			for _, person := range list {
				if err := shutOut(tx, person, b.now()); err != nil {
					return err
				}
				if _, err := erasePerson(tx, person); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return wrapf("%s: %w", org, err)
		}
	}
	return nil
}
