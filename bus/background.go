package bus

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/romanpert/ainterlinked/internal/core"
)

// How long things are kept.
const (
	keepRead    = 7 * 24 * time.Hour // read messages and events, as on one machine
	keepUnread  = 30 * 24 * time.Hour
	keepNotes   = 30 * 24 * time.Hour
	keepRetries = 24 * time.Hour
	keepAudit   = 365 * 24 * time.Hour
	// Past the life of any pass, a revocation refuses nothing.
	keepRevoked = 24 * time.Hour
)

// alarm is what Health reports about background work, and which
// organizations have to wait after failing.
type alarm struct {
	mu      sync.Mutex
	late    int
	lastErr error
	failed  map[string]backoff
}

type backoff struct {
	next time.Time
	wait time.Duration
}

// attempt does something for one organization. One that fails is left for
// later, each time longer, so it doesn't take the time of the rest.
func (b *Bus) attempt(org string, fn func() error) {
	b.alarm.mu.Lock()
	f, failed := b.alarm.failed[org]
	b.alarm.mu.Unlock()
	if failed && b.now().Before(f.next) {
		return
	}
	err := fn()
	b.alarm.mu.Lock()
	defer b.alarm.mu.Unlock()
	if err == nil {
		delete(b.alarm.failed, org)
		return
	}
	if b.alarm.failed == nil {
		b.alarm.failed = map[string]backoff{}
	}
	wait := min(max(2*f.wait, time.Minute), time.Hour)
	b.alarm.failed[org] = backoff{b.now().Add(wait), wait}
	b.log.Error("background work failed", "org", org, "reintento", wait.String(), "error", err)
}

// Work does what is due: saves signs of life, says who left, forgets what is
// past its time and finishes erasures, one organization at a time. Call it
// every minute. It fails only when it couldn't know what there is to do: what
// fails for one organization is that organization's (Pending).
func (b *Bus) Work(ctx context.Context) error {
	for _, org := range b.seen.orgs() {
		if err := b.saveSeen(ctx, org); err != nil {
			b.log.Error("signs of life weren't saved", "org", org, "error", err)
		}
	}
	b.finish(ctx)
	due, err := b.db.Due(ctx, b.now())
	for _, org := range due {
		b.attempt(org, func() error { return b.tend(ctx, org) })
	}
	late, err2 := b.db.Due(ctx, b.now().Add(-time.Hour))
	err = errors.Join(err, err2)
	b.alarm.mu.Lock()
	b.alarm.late, b.alarm.lastErr = len(late), err
	b.alarm.mu.Unlock()
	if len(late) > 0 {
		b.log.Error("background work is an hour late", "organizaciones", len(late))
	}
	return err
}

// Pending reports how many organizations have their background work an hour
// late, how many failed the last time, and whether it can be done at all.
func (b *Bus) Pending() (late, failed int, last error) {
	b.alarm.mu.Lock()
	defer b.alarm.mu.Unlock()
	return b.alarm.late, len(b.alarm.failed), b.alarm.lastErr
}

func (b *Bus) saveSeen(ctx context.Context, org string) error {
	list := b.seen.drain(org)
	err := b.db.Background().Write(ctx, core.Scope{Org: org}, func(_ context.Context, tx core.Tx) error {
		for run, at := range list {
			if _, err := tx.Exec(`UPDATE presence SET last_seen=greatest(last_seen,?) WHERE run_id=?`, at, run); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil { // put them back: losing them would throw people out
		b.seen.restore(org, list)
	}
	return err
}

// tend does an organization's share and sets when to look again.
func (b *Bus) tend(ctx context.Context, org string) error {
	now := b.now()
	var erase, more bool
	err := b.db.Background().Write(ctx, core.Scope{Org: org}, func(_ context.Context, tx core.Tx) error {
		var state string
		var deleteAt int64
		err := tx.QueryRow(`SELECT state, delete_at FROM orgs`).Scan(&state, &deleteAt)
		if errors.Is(err, errNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if erase = state == "deleting" && deleteAt <= now.UnixMilli(); erase {
			return nil
		}
		next, err := b.sayWhoLeft(tx, org, now)
		if err != nil {
			return err
		}
		if more, err = forgetOld(tx, now); err != nil {
			return err
		}
		if more {
			next = now.UnixMilli()
		}
		if state == "deleting" {
			next = min(next, deleteAt)
		}
		_, err = tx.Exec(`UPDATE orgs SET next_due=?`, next)
		return err
	})
	if err != nil {
		return err
	}
	if erase {
		return b.erase(ctx, org)
	}
	// Faster than the limits let anyone write, and each batch on its own so
	// nobody waits long for a turn. What is left is for the next round.
	for n := 1; more && n < oldBatches; n++ {
		err := b.db.Background().Write(ctx, core.Scope{Org: org}, func(_ context.Context, tx core.Tx) (err error) {
			more, err = forgetOld(tx, now)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// sayWhoLeft takes offline the executions that stopped calling and returns
// when the next one could.
func (b *Bus) sayWhoLeft(tx core.Tx, org string, now time.Time) (next int64, err error) {
	type gone struct{ run, post, space, person string }
	rows, err := tx.Query(`SELECT run_id, post, space, person, last_seen FROM presence WHERE online=1`)
	if err != nil {
		return 0, err
	}
	var left []gone
	next = now.Add(24 * time.Hour).UnixMilli()
	for rows.Next() {
		var g gone
		var at int64
		if err := rows.Scan(&g.run, &g.post, &g.space, &g.person, &at); err != nil {
			rows.Close()
			return 0, err
		}
		if out := max(at, b.seen.at(org, g.run)) + OnlineFor.Milliseconds(); out <= now.UnixMilli() {
			left = append(left, g)
		} else {
			next = min(next, out)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, g := range left {
		if _, err := tx.Exec(`UPDATE presence SET online=0 WHERE run_id=?`, g.run); err != nil {
			return 0, err
		}
		id, err := tx.Emit(core.Event{TS: now.UnixMilli(), AgentID: g.post, Kind: "salio", Space: g.space})
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`UPDATE events SET author=?, person=? WHERE id=?`, g.run, g.person, id); err != nil {
			return 0, err
		}
	}
	return next, nil
}

// oldRows are what is past its time, by table. No more than oldBatch of each
// at once: after a long stop the rest waits for the next round.
var oldRows = []struct {
	table, where string
	keep         time.Duration
}{
	{"events", `ts<?`, keepRead},
	{"receipts", `read_at>0 AND read_at<?`, keepRead},
	{"receipts", `read_at=0 AND message_id IN (SELECT id FROM messages WHERE created_at<?)`, keepUnread},
	{"messages", `created_at<? AND NOT EXISTS (SELECT 1 FROM receipts r WHERE r.message_id=messages.id)`, keepRead},
	{"handovers", `created_at<?`, keepNotes},
	{"presence", `online=0 AND last_seen<?`, keepRead},
	{"retries", `created_at<?`, keepRetries},
	{"audit", `ts<?`, keepAudit},
	{"revocations", `before<?`, keepRevoked},
	{"spent", `exp<?`, time.Hour},
}

var oldBatch = 5000

// oldBatches are the most of them in a round, which is a minute.
const oldBatches = 20

// forgetOld drops what is past its time and counts the text that is left.
// more says there was too much for one go.
func forgetOld(tx core.Tx, now time.Time) (more bool, err error) {
	if _, err := tx.Exec(`UPDATE orgs SET purged_events=greatest(purged_events, (SELECT coalesce(max(id),0) FROM events WHERE ts<?))`, now.Add(-keepRead).UnixMilli()); err != nil {
		return false, err
	}
	var text int64
	for _, o := range oldRows {
		res, err := tx.Exec(`DELETE FROM `+o.table+` WHERE ctid IN (SELECT ctid FROM `+o.table+` WHERE `+o.where+` LIMIT ?)`, now.Add(-o.keep).UnixMilli(), oldBatch)
		if err != nil {
			return false, wrapf("%s: %w", o.table, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		more = more || n == int64(oldBatch)
		if o.table == "messages" || o.table == "handovers" {
			text += n
		}
	}
	if text > 0 {
		_, err = tx.Exec(`UPDATE usage u SET bytes = (SELECT coalesce(sum(octet_length(body)+octet_length(subject)),0) FROM messages m WHERE m.person=u.person)
			+ (SELECT coalesce(sum(octet_length(body)),0) FROM handovers h WHERE h.person=u.person)`)
	}
	return more, err
}
