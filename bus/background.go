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

// alarm is what Health reports about background work.
type alarm struct {
	mu      sync.Mutex
	late    int
	lastErr error
	at      time.Time
}

// Work does what is due: saves signs of life, says who left, forgets what is
// past its time and finishes erasures, one organization at a time. Call it
// every few seconds.
func (b *Bus) Work(ctx context.Context) error {
	var errs []error
	for _, org := range b.seen.orgs() {
		if err := b.saveSeen(ctx, org); err != nil {
			errs = append(errs, wrapf("%s: %w", org, err))
		}
	}
	due, err := b.db.Due(ctx, b.now())
	if err != nil {
		errs = append(errs, err)
	}
	for _, org := range due {
		if err := b.tend(ctx, org); err != nil {
			errs = append(errs, wrapf("%s: %w", org, err))
		}
	}
	late, err := b.db.Due(ctx, b.now().Add(-time.Hour))
	errs = append(errs, err)
	err = errors.Join(errs...)
	b.alarm.mu.Lock()
	b.alarm.late, b.alarm.lastErr, b.alarm.at = len(late), err, b.now()
	b.alarm.mu.Unlock()
	if len(late) > 0 {
		b.log.Error("background work is an hour late", "organizaciones", len(late))
	}
	return err
}

// Pending reports organizations whose background work is an hour late, and
// the last thing that went wrong with it.
func (b *Bus) Pending() (late int, last error) {
	b.alarm.mu.Lock()
	defer b.alarm.mu.Unlock()
	return b.alarm.late, b.alarm.lastErr
}

func (b *Bus) saveSeen(ctx context.Context, org string) error {
	list := b.seen.drain(org)
	err := b.db.Admin().Write(ctx, core.Scope{Org: org}, func(_ context.Context, tx core.Tx) error {
		for run, at := range list {
			if _, err := tx.Exec(`UPDATE presence SET last_seen=greatest(last_seen,?) WHERE run_id=?`, at, run); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil { // put them back: losing them would throw people out
		for run, at := range list {
			if at > b.seen.at(org, run) {
				b.seen.touch(org, run, at)
			}
		}
	}
	return err
}

// tend does an organization's share and sets when to look again.
func (b *Bus) tend(ctx context.Context, org string) error {
	now := b.now()
	var erase bool
	err := b.db.Admin().Write(ctx, core.Scope{Org: org}, func(_ context.Context, tx core.Tx) error {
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
		if err := forgetOld(tx, now); err != nil {
			return err
		}
		if state == "deleting" {
			next = min(next, deleteAt)
		}
		_, err = tx.Exec(`UPDATE orgs SET next_due=?`, next)
		return err
	})
	if err != nil || !erase {
		return err
	}
	return b.erase(ctx, org)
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

// forgetOld drops what is past its time and counts the text that is left.
func forgetOld(tx core.Tx, now time.Time) error {
	ago := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE orgs SET purged_events=greatest(purged_events, (SELECT coalesce(max(id),0) FROM events WHERE ts<?))`, []any{ago(keepRead)}},
		{`DELETE FROM events WHERE ts<?`, []any{ago(keepRead)}},
		{`DELETE FROM receipts WHERE read_at>0 AND read_at<?`, []any{ago(keepRead)}},
		{`DELETE FROM receipts r USING messages m WHERE m.id=r.message_id AND r.read_at=0 AND m.created_at<?`, []any{ago(keepUnread)}},
		{`DELETE FROM messages m WHERE m.created_at<? AND NOT EXISTS (SELECT 1 FROM receipts r WHERE r.message_id=m.id)`, []any{ago(keepRead)}},
		{`DELETE FROM handovers WHERE created_at<?`, []any{ago(keepNotes)}},
		{`DELETE FROM presence WHERE online=0 AND last_seen<?`, []any{ago(keepRead)}},
		{`DELETE FROM retries WHERE created_at<?`, []any{ago(keepRetries)}},
		{`DELETE FROM audit WHERE ts<?`, []any{ago(keepAudit)}},
		{`DELETE FROM revocations WHERE before<?`, []any{ago(keepRevoked)}},
		{`DELETE FROM spent WHERE exp<?`, []any{ago(time.Hour)}},
		{`UPDATE usage u SET bytes = (SELECT coalesce(sum(octet_length(body)+octet_length(subject)),0) FROM messages m WHERE m.person=u.person)
			+ (SELECT coalesce(sum(octet_length(body)),0) FROM handovers h WHERE h.person=u.person)`, nil},
	} {
		if _, err := tx.Exec(q.sql, q.args...); err != nil {
			return err
		}
	}
	return nil
}
