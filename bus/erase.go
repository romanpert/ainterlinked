package bus

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"slices"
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

// personRows says which rows of each table go with a person, in order: what
// is found through their mailboxes before the mailboxes. Receipts of what
// they sent go with the messages, by foreign key.
var personRows = []struct {
	table, where string
	args         int
}{
	{"receipts", `agent_id IN (SELECT id FROM posts WHERE person=?)`, 1},
	{"events", `person=? OR to_id<>'' AND to_id IN (SELECT id FROM posts WHERE person=?)`, 2},
	{"messages", `person=?`, 1},
	{"handovers", `person=?`, 1},
	{"subscriptions", `agent_id IN (SELECT id FROM posts WHERE person=?)`, 1},
	{"prefs", `agent_id IN (SELECT id FROM posts WHERE person=?)`, 1},
	{"presence", `person=?`, 1},
	{"posts", `person=?`, 1},
	{"retries", `person=?`, 1},
	{"usage", `person=?`, 1},
	{"audit", `person=?`, 1}, // kept, without saying whose
}

// erasePerson removes a person from an organization, in batches, and says
// how much. They must be shut out already. It can be cut and started again.
func (b *Bus) erasePerson(ctx context.Context, org, person string) (map[string]int64, error) {
	rows := map[string]int64{}
	names := map[string]bool{person: true}
	gone := false
	err := b.db.Background().Read(ctx, core.Scope{Org: org}, func(_ context.Context, tx core.Tx) error {
		s, err := stateOf(tx)
		if gone = s == ""; err != nil || gone {
			return err
		}
		return addresses(tx, person, names)
	})
	if err != nil {
		return nil, err
	}
	if gone { // and everyone in it
		return rows, b.ledger.PersonDone(org, person)
	}
	// Where someone else wrote to them, while their mailboxes still say
	// which names to look for, and once more for what was sent meanwhile.
	last, err := b.forgetNames(ctx, org, names, 0, rows)
	if err != nil {
		return nil, err
	}
	var r [6]byte
	_, _ = rand.Read(r[:])
	alias := "borrada:" + hex.EncodeToString(r[:]) // says they are one person, not which
	for _, t := range personRows {
		some := ` WHERE ctid IN (SELECT ctid FROM ` + t.table + ` WHERE ` + t.where + ` LIMIT ?)`
		args := append(slices.Repeat([]any{person}, t.args), eraseBatch)
		q := `DELETE FROM ` + t.table + some
		if t.table == "audit" {
			q, args = `UPDATE audit SET person=?, run='', sid_hash=''`+some, append([]any{alias}, args...)
		}
		if err := b.inBatches(ctx, org, t.table, rows, q, args...); err != nil {
			return nil, err
		}
	}
	if _, err := b.forgetNames(ctx, org, names, last, rows); err != nil {
		return nil, err
	}
	err = b.db.Background().Write(ctx, core.Scope{Org: org}, func(_ context.Context, tx core.Tx) error {
		return adminLog(tx, b.now(), "persona.borrada", Actor{Org: org, Issuer: "ainterlinked", Person: "ainterlinked"}, map[string]any{"filas": rows})
	})
	if err != nil {
		return nil, err
	}
	return rows, b.ledger.PersonDone(org, person)
}

// inBatches repeats a statement that takes at most eraseBatch rows, each
// time in a transaction of its own, until there are none left.
func (b *Bus) inBatches(ctx context.Context, org, what string, rows map[string]int64, query string, args ...any) error {
	for {
		var n int64
		err := b.db.Background().Write(ctx, core.Scope{Org: org}, func(_ context.Context, tx core.Tx) error {
			res, err := tx.Exec(query, args...)
			if err != nil {
				return err
			}
			n, err = res.RowsAffected()
			return err
		})
		if err != nil {
			return wrapf("erasing %s: %w", what, err)
		}
		rows[what] += n
		if n < int64(eraseBatch) {
			return nil
		}
	}
}

// addresses adds the names by which others wrote to a person: their
// mailboxes and their executions.
func addresses(tx core.Tx, person string, names map[string]bool) error {
	rows, err := tx.Query(`SELECT id FROM posts WHERE person=? UNION SELECT run_id FROM presence WHERE person=?`, person, person)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		names[id] = true
	}
	return rows.Err()
}

// forgetNames takes names out of the addresses of the messages after one,
// and returns the last it looked at. Whole addresses only: "ana" is also
// inside "mariana" and "agente:analista".
func (b *Bus) forgetNames(ctx context.Context, org string, names map[string]bool, after int64, count map[string]int64) (int64, error) {
	for {
		n := 0
		err := b.db.Background().Write(ctx, core.Scope{Org: org}, func(_ context.Context, tx core.Tx) error {
			rows, err := tx.Query(`SELECT id, target FROM messages WHERE id>? ORDER BY id LIMIT ?`, after, eraseBatch)
			if err != nil {
				return err
			}
			change := map[int64]string{}
			for rows.Next() {
				var target string
				if err := rows.Scan(&after, &target); err != nil {
					rows.Close()
					return err
				}
				n++
				if without := forgetAddress(target, names); without != target {
					change[after] = without
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			for id, target := range change {
				if _, err := tx.Exec(`UPDATE messages SET target=? WHERE id=?`, target, id); err != nil {
					return err
				}
			}
			count["addresses"] += int64(len(change))
			return nil
		})
		if err != nil {
			return 0, wrapf("addresses: %w", err)
		}
		if n < eraseBatch {
			return after, nil
		}
	}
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

var eraseBatch = 1000

// erase removes an organization for good, in batches, and checks that
// nothing is left. It can be cut and started again.
func (b *Bus) erase(ctx context.Context, org string) error {
	now := b.now()
	scope := core.Scope{Org: org}
	var state string
	err := b.db.Background().Read(ctx, scope, func(_ context.Context, tx core.Tx) (err error) { state, err = stateOf(tx); return err })
	if err != nil {
		return err
	}
	if state == "" {
		// Done already, and its receipt is the one of that day; or this is a
		// copy from before it existed, and it mustn't be created again.
		err := b.db.Background().Write(ctx, scope, func(_ context.Context, tx core.Tx) error { return tombstone(tx, now) })
		if err != nil {
			return err
		}
		return b.ledger.OrgDone(org)
	}
	if err := b.ledger.OrgErased(org, now); err != nil {
		return err
	}
	rows := map[string]int64{}
	for _, t := range orgTables {
		if err := b.inBatches(ctx, org, t, rows, `DELETE FROM `+t+` WHERE ctid IN (SELECT ctid FROM `+t+` LIMIT ?)`, eraseBatch); err != nil {
			return err
		}
	}
	err = b.db.Background().Write(ctx, scope, func(_ context.Context, tx core.Tx) error {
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
	if err != nil {
		return err
	}
	return b.ledger.OrgDone(org)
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
